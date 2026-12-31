# Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License"). You may not use this file except in compliance
# with the License. A copy of the License is located at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# or in the 'license' file accompanying this file. This file is distributed on an 'AS IS' BASIS, WITHOUT WARRANTIES
# OR CONDITIONS OF ANY KIND, express or implied. See the License for the specific language governing permissions
# and limitations under the License.
"""Top-level orchestration of the role-based ACK workflow harness.

Wraps the Strands graph (Phases 1, 1.5, 2) and the E2E phase (Phase 3), then
produces the Phase 4 completion report. The graph holds the plan/review/impl
loop state; this module holds the cross-phase state and the final reporting.

`run()` is synchronous (it drives the graph via `asyncio.run` internally). The
workflow adapter calls it off the event loop (via `asyncio.to_thread`) so the
graph's own loop and the E2E phase's blocking subprocess never nest inside an
already-running loop.
"""

from __future__ import annotations

import asyncio
import logging
import os
from dataclasses import dataclass, field

logger = logging.getLogger(__name__)

from strands.multiagent.graph import Graph, GraphResult

from . import e2e
from . import graph as graphmod
from .agents import AgentSet, build_agents
from .commit_message import normalize as normalize_commit_message
from .commit_message import split_commit_message
from .config import Config
from .progress import ProgressReporter
from .replies import split_replies
from .verdict import Decision, PlanOutcome, parse_decision, parse_plan_outcome


def configure_headless_env(cfg: Config) -> None:
    """Put the strands shell/editor tools in non-interactive mode.

    Those tools prompt for confirmation by default; this workflow runs
    unattended (in a ProwJob, or a local background run), so enable the
    documented bypass + non-interactive modes unless the operator already set
    them. Also cap every shell command at cfg.shell_timeout_s seconds so a
    pathological command (e.g. `find /` or a recursive grep over a broad root)
    is killed and returned as an error instead of stalling the whole run.
    """
    os.environ.setdefault("BYPASS_TOOL_CONSENT", "true")
    os.environ.setdefault("STRANDS_NON_INTERACTIVE", "true")
    os.environ["SHELL_DEFAULT_TIMEOUT"] = str(cfg.shell_timeout_s)


def build_task_prompt(cfg: Config) -> str:
    """Build the initial, explicitly scoped task handed to every graph node."""
    sdk = cfg.aws_sdk_go_version or "(detect from controller go.mod)"
    task_parts = [
        cfg.workflow.task_intro(
            service=cfg.service,
            resource=cfg.resource,
            field=cfg.field,
        ),
        cfg.workflow.context_lines(
            service=cfg.service,
            resource=cfg.resource,
            field=cfg.field,
            controller_dir=str(cfg.controller_dir),
            codegen_dir=str(cfg.codegen_dir),
            skills_dir=str(cfg.skills_dir),
            aws_sdk_go_version=sdk,
            inputs=cfg.inputs,
        ),
    ]
    task_parts.append(
        "Relative links in the ack-dev-skills content of your instructions "
        "resolve against that file's location under ACK_DEV_SKILLS_DIR (role "
        "SOPs live in roles/, the ack-dev guide in skills/ack-dev/). Read a "
        "linked file there when you need it."
    )
    if cfg.workflow.role_instruction:
        task_parts.append(cfg.workflow.role_instruction.strip())
    task_parts.append(
        "Execute your role for this target. Planner: produce the plan document. "
        "Reviewer: produce a review document whose first line is "
        "'## Decision: APPROVE' or '## Decision: REVISE'. Implementer: apply the "
        "plan (or address the review feedback), build, and summarize your changes."
    )
    return "\n\n".join(task_parts)


@dataclass
class RunResult:
    cfg: Config
    graph_result: GraphResult | None = None
    graph_status: str = "UNKNOWN"
    plan_text: str = ""
    plan_review_text: str = ""
    impl_summary_text: str = ""
    final_review_text: str = ""
    # None means the impl reviewer never produced a verdict (e.g. the graph
    # halted before it ran). This is distinct from a real REVISE decision.
    impl_decision: Decision | None = None
    impl_reviewer_ran: bool = False
    impl_iterations: int = 0
    replan_attempts: int = 0
    e2e: e2e.E2EResult | None = None
    notes: list[str] = field(default_factory=list)
    # Reader-facing PR description composed by the pr_writer agent (empty unless
    # the run succeeded — we only need it when a PR will actually be opened).
    pr_body: str = ""
    # Per-feedback-item replies (F2 -> text) from the address-feedback reply
    # writer. Empty for other workflows.
    item_replies: dict[str, str] = field(default_factory=dict)
    # Why a gated workflow stopped after planning without implementing. Empty
    # when implementation was attempted or the workflow has no plan gates.
    plan_stop_reason: str = ""
    # Validated commit message from the PR writer; empty selects the static one.
    commit_message: str = ""
    # Model tokens the run used: the graph plus the direct implementer (e2e
    # fixes) and pr_writer calls. Keys input, output, total.
    tokens: dict[str, int] = field(default_factory=lambda: _tokens(None))

    @property
    def approved(self) -> bool:
        return self.impl_decision == Decision.APPROVE


def plan_stop_reason(cfg: Config, plan_text: str, plan_review_text: str) -> str:
    """Return why a gated workflow did not implement its plan, or ''."""
    wf = cfg.workflow
    if wf.plan_outcome_gate and parse_plan_outcome(plan_text) != PlanOutcome.FIX:
        lines = plan_text.strip().splitlines()
        reason = lines[1].strip() if len(lines) > 1 else ""
        return "The planner's outcome is STOP" + (f": {reason}" if reason else ".")
    if wf.require_plan_approval and parse_decision(plan_review_text) != Decision.APPROVE:
        return "The plan reviewer did not approve the plan, so it was not implemented."
    return ""


def _token_count(v) -> int:
    """A reported count as a non-negative int; anything unusable is 0."""
    try:
        return max(0, int(v or 0))
    except (TypeError, ValueError, OverflowError):
        return 0


def _tokens(usage) -> dict[str, int]:
    """A Strands Usage dict as {input, output, total}. Never raises: missing,
    non-numeric and negative counts are 0."""
    if not isinstance(usage, dict):
        usage = {}
    return {
        "input": _token_count(usage.get("inputTokens")),
        "output": _token_count(usage.get("outputTokens")),
        "total": _token_count(usage.get("totalTokens")),
    }


def _agent_tokens(agent) -> dict[str, int]:
    """An agent's cumulative usage across all its calls so far."""
    metrics = getattr(agent, "event_loop_metrics", None)
    return _tokens(getattr(metrics, "accumulated_usage", None))


def _add_tokens(a: dict[str, int], b: dict[str, int]) -> dict[str, int]:
    return {k: a[k] + b[k] for k in ("input", "output", "total")}


def _delta_tokens(before: dict[str, int], after: dict[str, int]) -> dict[str, int]:
    return {k: max(0, after[k] - before[k]) for k in ("input", "output", "total")}


def _latest_text(result: GraphResult, node_id: str) -> str:
    node_result = result.results.get(node_id)
    if node_result is None:
        return ""
    agent_results = node_result.get_agent_results()
    return str(agent_results[-1]) if agent_results else ""


def _count_runs(result: GraphResult, node_id: str) -> int:
    return sum(1 for n in result.execution_order if n.node_id == node_id)


async def _run_graph(cfg: Config, graph: Graph, reporter: ProgressReporter | None) -> GraphResult:
    """Drive the graph via stream_async, rendering node-level progress.

    Returns the final GraphResult. Using stream_async (rather than the blocking
    call) is what lets us emit tagged, node-aware progress in real time.
    """
    task = build_task_prompt(cfg)
    invocation_state = graphmod.invocation_state_for(cfg)
    gres: GraphResult | None = None
    async for event in graph.stream_async(task, invocation_state=invocation_state):
        if reporter is not None:
            reporter.handle(event)
        if event.get("type") == "multiagent_result":
            gres = event.get("result")
    if gres is None:
        raise RuntimeError("graph stream completed without a final result event")
    return gres


def run(
    cfg: Config,
    *,
    agents: AgentSet | None = None,
    graph: Graph | None = None,
    verbose: bool = False,
    progress: bool = True,
) -> RunResult:
    """Execute the complete workflow selected by cfg.workflow.

    progress=True renders node-level progress (which agent is acting + verdicts);
    verbose=True additionally streams each agent's incremental text.
    """
    configure_headless_env(cfg)

    agents = agents or build_agents(cfg)
    graph = graph or graphmod.build_graph(cfg, agents)

    run_result = RunResult(cfg=cfg)
    reporter = ProgressReporter(verbose=verbose) if (progress or verbose) else None

    # The commit the agents start from. The e2e skip check compares against
    # it, so changes an agent committed or amended still count as changes.
    start_sha = e2e.head_sha(cfg)

    # --- Phases 1, 1.5, 2: the Strands graph ---------------------------------
    gres = asyncio.run(_run_graph(cfg, graph, reporter))
    run_result.graph_result = gres
    run_result.graph_status = getattr(gres.status, "name", str(gres.status))
    run_result.plan_text = _latest_text(gres, graphmod.PLANNER)
    run_result.plan_review_text = _latest_text(gres, graphmod.PLAN_REVIEWER)
    run_result.impl_summary_text = _latest_text(gres, graphmod.IMPLEMENTER)
    run_result.final_review_text = _latest_text(gres, graphmod.IMPL_REVIEWER)
    run_result.impl_iterations = _count_runs(gres, graphmod.IMPLEMENTER)
    run_result.replan_attempts = max(0, _count_runs(gres, graphmod.PLANNER) - 1)
    run_result.tokens = _tokens(getattr(gres, "accumulated_usage", None))
    # Calls made outside the graph (e2e fixes, the PR body) are counted as
    # the growth of those agents' own counters from here on.
    direct = [a for a in (agents.implementer, agents.pr_writer) if a is not None]
    direct_before = [_agent_tokens(a) for a in direct]

    # Distinguish "reviewer never ran" from "reviewer said REVISE". Only parse a
    # decision when the impl reviewer actually produced output.
    run_result.impl_reviewer_ran = bool(run_result.final_review_text.strip())
    if run_result.impl_reviewer_ran:
        run_result.impl_decision = parse_decision(run_result.final_review_text)
    else:
        run_result.impl_decision = None

    if run_result.impl_iterations == 0 and run_result.plan_review_text.strip():
        run_result.plan_stop_reason = plan_stop_reason(
            cfg, run_result.plan_text, run_result.plan_review_text,
        )

    if run_result.plan_stop_reason:
        run_result.notes.append(
            f"{run_result.plan_stop_reason} No implementation was attempted."
        )
    elif not run_result.impl_reviewer_ran:
        run_result.notes.append(
            "The implementation reviewer never produced a verdict — the graph "
            f"halted (status: {run_result.graph_status}) after "
            f"{run_result.impl_iterations} implementer iteration(s) but before "
            "review completed. This often means a node hit the execution/node "
            "timeout (e.g. a tool call stalled). Re-run to get a real review; "
            "results below are the implementer's own summary."
        )
    elif not run_result.approved:
        run_result.notes.append(
            "Implementation loop ended without Reviewer APPROVE "
            f"(after {run_result.impl_iterations} implementer iteration(s)); "
            "see final review for unresolved items."
        )

    # --- Phase 3: E2E testing ------------------------------------------------
    if cfg.run_e2e and not e2e.controller_has_changes(cfg, start_sha):
        run_result.e2e = e2e.E2EResult(
            status="NOT_NEEDED",
            detail="The run made no controller changes, so there was nothing new to test.",
        )
        run_result.notes.append("Phase 3 (E2E) skipped: the run made no controller changes.")
    elif cfg.run_e2e:
        run_result.e2e = e2e.run_e2e(cfg, agents)
    else:
        run_result.notes.append("Phase 3 (E2E) skipped by configuration.")

    # --- PR description ------------------------------------------------------
    # Only compose it when the run succeeded (Reviewer APPROVE + e2e passed or
    # not needed, or e2e off) — that's the only case where a PR is actually
    # opened or replied to, so we don't spend a model call on runs that will
    # be gated out.
    e2e_ok = (not cfg.run_e2e) or (run_result.e2e is not None and run_result.e2e.ok)
    if run_result.approved and e2e_ok:
        run_result.pr_body, run_result.item_replies = generate_pr_body(cfg, run_result, agents)

    for agent, before in zip(direct, direct_before):
        run_result.tokens = _add_tokens(run_result.tokens, _delta_tokens(before, _agent_tokens(agent)))
    return run_result


def generate_pr_body(cfg: Config, rr: "RunResult", agents: AgentSet) -> tuple[str, dict[str, str]]:
    """Compose a reader-facing PR description via the pr_writer agent.

    Feeds the plan, the implementer summary, the review verdict, and the e2e
    result to a no-tools summarizer. Falls back to a deterministic body if the
    agent is unavailable or errors, so a PR is never blocked on this nicety.

    Returns the body and any per-item replies the writer emitted (only the
    address-feedback writer does; see roles/replies.py).
    """
    if rr.e2e is not None and rr.e2e.status == "PASS":
        e2e_line = "E2E (`make kind-test`) passed."
    elif rr.e2e is not None and rr.e2e.status == "NOT_NEEDED":
        e2e_line = "E2E was not needed: no controller changes were made."
    else:
        e2e_line = "E2E was not run for this change."
    footer = f"\n\n---\n_Generated by the ACK {cfg.workflow_name} agent._"

    if agents.pr_writer is None:
        return _fallback_pr_body(cfg, rr, e2e_line) + footer, {}

    target = cfg.workflow.task_intro(
        service=cfg.service,
        resource=cfg.resource,
        field=cfg.field,
    )
    prompt = (
        f"{target}\n\n"
        f"## Implementation plan\n{_head(rr.plan_text, 200)}\n\n"
        f"## Implementer change summary\n{_head(rr.impl_summary_text, 120)}\n\n"
        f"## Reviewer verdict\n{_head(rr.final_review_text, 80)}\n\n"
        f"## E2E result\n{e2e_line}"
    )
    try:
        body = str(agents.pr_writer(prompt)).strip()
    except Exception as exc:  # never block the PR on the summary
        logger.warning("PR body generation failed (%s); using fallback", exc)
        body = ""
    body, raw_commit = split_commit_message(body)
    if cfg.workflow.commit_message:
        rr.commit_message = normalize_commit_message(raw_commit)
    body, replies = split_replies(body)
    if not body:
        body = _fallback_pr_body(cfg, rr, e2e_line)
    return body + footer, replies


def _fallback_pr_body(cfg: Config, rr: "RunResult", e2e_line: str) -> str:
    summary = cfg.workflow.task_intro(
        service=cfg.service,
        resource=cfg.resource,
        field=cfg.field,
    )
    return (
        f"{summary}\n\n"
        f"## Implementation summary\n{_head(rr.impl_summary_text, 40) or '(see commits)'}\n\n"
        f"## Testing\n{e2e_line}"
    )


def completion_report(rr: RunResult) -> str:
    """Phase 4: human-readable completion report."""
    cfg = rr.cfg
    lines: list[str] = []
    title = cfg.workflow.report_title
    target = cfg.workflow.report_target(
        service=cfg.service,
        resource=cfg.resource,
        field=cfg.field,
    )
    lines.append(f"# {title} Report: {target}\n")

    lines.append("## Result")
    decision_str = rr.impl_decision.value if rr.impl_decision is not None else "NO VERDICT (reviewer did not run)"
    lines.append(f"- Reviewer decision: **{decision_str}**")
    lines.append(f"- Graph status: {rr.graph_status}")
    lines.append(f"- Implementer iterations: {rr.impl_iterations} (max {cfg.max_impl_iterations})")
    lines.append(f"- Re-plan attempts: {rr.replan_attempts} (max {cfg.max_replan_attempts})")
    t = rr.tokens
    lines.append(f"- Tokens: {t['total']} (input {t['input']}, output {t['output']})")
    if rr.e2e is not None:
        lines.append(f"- E2E status: **{rr.e2e.status}**")
    else:
        lines.append("- E2E status: not run")
    lines.append("")

    if rr.notes:
        lines.append("## Notes")
        lines.extend(f"- {n}" for n in rr.notes)
        lines.append("")

    if rr.plan_stop_reason:
        lines.append("## Plan Review")
        lines.append(_head(rr.plan_review_text, 40) or "_no review produced_")
        lines.append("")

    lines.append("## Plan (summary)")
    lines.append(_head(rr.plan_text, 40) or "_no plan produced_")
    lines.append("")

    lines.append("## Final Review")
    lines.append(_head(rr.final_review_text, 40) or "_no review produced_")
    lines.append("")

    if rr.e2e is not None and rr.e2e.attempts_detail:
        lines.append("## E2E Attempts")
        for a in rr.e2e.attempts_detail:
            lines.append(f"### Attempt {a.number} — {a.status}")
            if a.log_path:
                lines.append(f"_full log: {a.log_path}_")
            if a.failure_excerpt:
                lines.append("```")
                lines.append(_head(a.failure_excerpt, 40))
                lines.append("```")
            if a.fix_summary:
                lines.append("**Implementer's response to this failure:**")
                lines.append(_head(a.fix_summary, 30))
            lines.append("")
    elif rr.e2e is not None:
        lines.append("## E2E Detail")
        lines.append(rr.e2e.detail or "_no detail_")
        lines.append("")

    lines.append("## Next Steps")
    if rr.plan_stop_reason:
        lines.append("- Read the plan's outcome and review above; nothing was implemented")
    elif not rr.impl_reviewer_ran:
        lines.append("- Re-run the workflow — the review phase did not complete (see Notes)")
    lines.append("- Squash commits into a single commit")
    lines.append("- Open a PR (or push to the existing branch)")
    if not rr.approved or (rr.e2e and not rr.e2e.ok):
        lines.append("- Resolve the unresolved items above before submitting")
    return "\n".join(lines)


def _head(text: str, n: int) -> str:
    if not text:
        return ""
    rows = text.splitlines()
    return "\n".join(rows[:n]) + ("\n…" if len(rows) > n else "")
