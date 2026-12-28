# Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License"). You may not use this file except in compliance
# with the License. A copy of the License is located at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# or in the 'license' file accompanying this file. This file is distributed on an 'AS IS' BASIS, WITHOUT WARRANTIES
# OR CONDITIONS OF ANY KIND, either express or implied. See the License for the specific language governing permissions
# and limitations under the License.
"""Shared execution adapter for role-based ACK workflows."""

from __future__ import annotations

import asyncio
import json
import logging
import os
from dataclasses import dataclass
from pathlib import Path

from roles import orchestrator
from roles.config import Config
from roles.workflow import WorkflowDefinition
from workflows import result
from workflows.validation import validate_inputs

logger = logging.getLogger(__name__)


@dataclass
class WorkflowRequest:
    """Normalized request from a public workflow adapter."""

    definition: WorkflowDefinition
    service: str
    resource: str
    field: str | None = None
    aws_sdk_version: str | None = None
    model_id: str | None = None


@dataclass
class WorkflowRunOutput:
    """Normalized result mapped into each public adapter's output type."""

    success: bool
    service: str
    resource: str
    field: str | None = None
    build_logs: str = ""
    error_message: str = ""
    config_changes: str = ""
    report: str = ""


def result_fields(run_result: orchestrator.RunResult, run_e2e: bool) -> dict:
    """The harness's part of agent-result.json.

    A run that will produce a change leaves outcome to prow-job.sh, which
    knows whether a PR was opened. A run that failed records why, and
    prow-job.sh then exits without touching it.
    """
    e2e = run_result.e2e
    fields: dict = {
        "tokens": dict(run_result.tokens),
        "iterations": {"impl": run_result.impl_iterations, "replan": run_result.replan_attempts},
        "e2e": {
            "status": e2e.status if e2e is not None else "NOT_RUN",
            "attempts": len(e2e.attempts_detail) if e2e is not None else 0,
        },
    }
    if run_result.plan_stop_reason:
        # A gated workflow (fix-bug) that decided not to implement: the plan
        # says why, and a person decides what happens next.
        fields.update(outcome="needs_human", reason="PLAN_STOPPED")
    elif not run_result.impl_reviewer_ran:
        fields.update(outcome="failed", reason="REVIEWER_NO_VERDICT")
    elif not run_result.approved:
        fields.update(outcome="failed", reason="REVIEW_NOT_APPROVED")
    elif run_e2e and not (e2e is not None and e2e.ok):
        fields.update(outcome="failed", reason="E2E_" + (e2e.status if e2e is not None else "NOT_RUN"))
    return fields


# Exceptions that mean the model service throttled or was unavailable, by
# class name so this module does not import strands or botocore, and Bedrock
# error codes of a botocore ClientError.
_MODEL_UNAVAILABLE_TYPES = frozenset({
    "ModelThrottledException",
    "EndpointConnectionError",
    "ConnectTimeoutError",
    "ReadTimeoutError",
})
_MODEL_UNAVAILABLE_CODES = frozenset({
    "ThrottlingException",
    "ServiceUnavailableException",
    "ModelNotReadyException",
    "ModelTimeoutException",
    "InternalServerException",
})


def failure_reason(exc: BaseException) -> str:
    """MODEL_UNAVAILABLE if exc, or an exception it was raised from, is the
    model service throttling or unavailable; else HARNESS_ERROR. Both are
    infrastructure failures (result.INFRA_REASONS); the distinction is for the
    people reading the ledger."""
    seen: set[int] = set()
    e: BaseException | None = exc
    while e is not None and id(e) not in seen:
        seen.add(id(e))
        if any(t.__name__ in _MODEL_UNAVAILABLE_TYPES for t in type(e).__mro__):
            return "MODEL_UNAVAILABLE"
        response = getattr(e, "response", None)
        error = response.get("Error") if isinstance(response, dict) else None
        if isinstance(error, dict) and error.get("Code") in _MODEL_UNAVAILABLE_CODES:
            return "MODEL_UNAVAILABLE"
        e = e.__cause__ or e.__context__
    return "HARNESS_ERROR"


def _record_result(**fields) -> None:
    """Update agent-result.json if the job script created one.

    Only prow-job.sh sets AGENT_RESULT_FILE, so a local run writes nothing. A
    write failure is logged and never fails the run (nor masks the exception
    on the HARNESS_ERROR path): the Dispatcher then sees no verdict.
    """
    if not os.environ.get("AGENT_RESULT_FILE"):
        return
    try:
        path = result.result_path()
        if not path.exists():
            return
        result.update(path, **fields)
    except Exception as exc:  # noqa: BLE001 - a result write must never fail the run
        logger.warning("could not update agent-result.json: %s", exc)


class ACKWorkflowRunner:
    """Run the common Planner, Reviewer, Implementer, Reviewer, E2E graph."""

    async def run(self, request: WorkflowRequest) -> WorkflowRunOutput:
        input_problems = validate_inputs(
            service=request.service,
            resource=request.resource,
            field=request.field,
            aws_sdk_version=request.aws_sdk_version,
            require_field=request.definition.requires_field,
        )
        if input_problems:
            _record_result(outcome="needs_human", reason="INVALID_INPUT")
            return self._error_output(
                request,
                "invalid workflow input: " + "; ".join(input_problems),
            )

        cfg = self._build_config(request)
        missing_inputs = cfg.input_problems()
        if missing_inputs:
            message = "; ".join(missing_inputs)
            logger.error("missing workflow inputs: %s", message)
            _record_result(outcome="failed", reason="MISSING_INPUTS")
            return self._error_output(
                request,
                f"cannot run {cfg.workflow_name}: {message}. The job script "
                "sets these before starting the workflow.",
            )
        path_problems = cfg.validate_paths()
        if path_problems:
            message = "; ".join(path_problems)
            logger.error("configuration problems: %s", message)
            _record_result(outcome="failed", reason="MISSING_CHECKOUT")
            return self._error_output(
                request,
                f"cannot run {cfg.workflow_name}: required checkouts are missing: "
                f"{message}. ack-dev-skills is delivered as a Prow extra_ref and "
                "code-generator is cloned at startup; verify both are present.",
            )

        logger.info(
            "starting role-based %s: service=%s resource=%s field=%s controller=%s "
            "codegen=%s skills=%s model=%s e2e=%s",
            cfg.workflow_name,
            cfg.service,
            cfg.resource,
            cfg.field,
            cfg.controller_dir,
            cfg.codegen_dir,
            cfg.skills_dir,
            cfg.model_id,
            cfg.run_e2e,
        )

        # The orchestrator owns a synchronous event loop and blocking E2E
        # subprocess. Keep both off this adapter's already-running event loop.
        try:
            run_result = await asyncio.to_thread(
                orchestrator.run,
                cfg,
                verbose=True,
                progress=True,
            )
        except Exception as exc:
            _record_result(outcome="failed", reason=failure_reason(exc))
            raise
        _record_result(**result_fields(run_result, cfg.run_e2e))

        report = orchestrator.completion_report(run_result)
        print("\n" + "=" * 72)
        print(report)

        # prow-job.sh reads this body when opening a PR. Failure to write it is
        # non-fatal because the wrapper has a deterministic fallback body.
        if run_result.pr_body:
            pr_body_file = os.environ.get("PR_BODY_FILE")
            if pr_body_file:
                try:
                    Path(pr_body_file).write_text(run_result.pr_body)
                except OSError as exc:
                    logger.warning("could not write PR body to %s: %s", pr_body_file, exc)

        # prow-job.sh commits with its static message when this file is empty.
        commit_msg_file = os.environ.get("COMMIT_MSG_FILE")
        if run_result.commit_message and commit_msg_file:
            try:
                Path(commit_msg_file).write_text(run_result.commit_message + "\n")
            except OSError as exc:
                logger.warning("could not write commit message to %s: %s", commit_msg_file, exc)

        # prow-job.sh's address-feedback path posts these as review thread
        # replies. Missing replies only mean no thread replies are posted.
        replies_file = os.environ.get("FEEDBACK_REPLIES_FILE")
        if run_result.item_replies and replies_file:
            try:
                Path(replies_file).write_text(json.dumps(run_result.item_replies, indent=2) + "\n")
            except OSError as exc:
                logger.warning("could not write replies to %s: %s", replies_file, exc)

        e2e_passed = run_result.e2e is not None and run_result.e2e.ok
        success = run_result.approved and (not cfg.run_e2e or e2e_passed)

        problems: list[str] = []
        if run_result.plan_stop_reason:
            problems.append(run_result.plan_stop_reason)
        elif not run_result.approved:
            decision = run_result.impl_decision.value if run_result.impl_decision else "none"
            problems.append(f"Reviewer did not APPROVE the implementation (decision: {decision}).")
        if cfg.run_e2e and not e2e_passed:
            status = run_result.e2e.status if run_result.e2e else "not run"
            problems.append(
                f"E2E validation did not pass (status: {status}); the workflow "
                "is not done until its e2e test passes."
            )

        error_message = ""
        if problems:
            error_message = " ".join(problems) + " See the report for details."

        # prow-job.sh posts this on the issue when no PR is opened.
        outcome_file = os.environ.get("AGENT_OUTCOME_FILE")
        if outcome_file and not success:
            try:
                Path(outcome_file).write_text(error_message + "\n")
            except OSError as exc:
                logger.warning("could not write outcome to %s: %s", outcome_file, exc)

        return WorkflowRunOutput(
            success=success,
            service=cfg.service,
            resource=cfg.resource,
            field=cfg.field,
            build_logs=run_result.impl_summary_text,
            config_changes=run_result.plan_text,
            error_message=error_message,
            report=report,
        )

    @staticmethod
    def _error_output(
        request: WorkflowRequest,
        message: str,
    ) -> WorkflowRunOutput:
        return WorkflowRunOutput(
            success=False,
            service=request.service,
            resource=request.resource,
            field=request.field,
            error_message=message,
        )

    @staticmethod
    def _build_config(request: WorkflowRequest) -> Config:
        """Resolve checkouts provided by prow-job.sh and Prow extra_refs."""
        return Config.resolve(
            service=request.service,
            resource=request.resource,
            field=request.field,
            workflow=request.definition,
            model_id=request.model_id,
            aws_sdk_go_version=request.aws_sdk_version,
            run_e2e=os.environ.get("RUN_E2E", "").lower() == "true",
        )
