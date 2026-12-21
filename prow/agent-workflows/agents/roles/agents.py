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
"""Construct the four role agents (planner, implementer, two reviewer modes).

Each agent is a Strands `Agent` backed by a Bedrock Claude model built through
the shared `utils.bedrock` factory (enhanced retries/timeouts), with a system
prompt composed from ack-dev-skills content (see context.py) and a tool set that
mirrors the `tools:` frontmatter of the corresponding ack-dev-skills/agents/*.md
subagent definition:

    ack-planner     -> Read, Grep, Glob, Bash, WebFetch
    ack-implementer -> Read, Write, Edit, Grep, Glob, Bash
    ack-reviewer    -> Read, Grep, Glob, Bash

Strands tool equivalents (all from `strands.vended_tools`):
    Read            -> read (read-only)
    Grep/Glob       -> shell
    Write/Edit      -> file_editor (read + write + edit)
    Bash            -> shell
    WebFetch        -> http_request

The deprecated `strands-agents-tools` package (`strands_tools`) is not used:
since v0.9.0 every tool in it raises ImportError on import. The vended tools
route through the agent's sandbox; since we never pass `sandbox=` to Agent, that
resolves to `NotASandboxLocalEnvironment`, which runs commands and file ops
directly on the host (no isolation), which is what the on-host
`make build-controller`/`git` steps require.

The read-only planner/reviewer roles get `read` instead of `file_editor`: it
enforces the "do not modify files" boundary at the tool level (file_editor can
write). `read` takes absolute paths only and pages by offset/limit; search and
listing go through `shell`. Tools are imported lazily inside build_agents so
this module (and its importers) load without importing the tool modules.
"""

from __future__ import annotations

from dataclasses import dataclass

from strands import Agent
from strands.agent.conversation_manager import SlidingWindowConversationManager

from utils.bedrock import create_enhanced_bedrock_model

from . import commit_message, context
from .config import Config
from .workflow import WorkflowDefinition


def _conversation_manager() -> SlidingWindowConversationManager:
    """Keep context bounded across a long agent loop.

    `should_truncate_results=True` truncates an oversized tool result (e.g. an
    accidental read of a 400K+ generated SDK file) instead of letting it
    overflow the model context window and fail the whole run. Proactive
    compression trims older turns before the window is hit.
    """
    return SlidingWindowConversationManager(
        window_size=40,
        should_truncate_results=True,
    )


@dataclass
class AgentSet:
    planner: Agent
    implementer: Agent
    # The reviewer SOP has two modes; the graph uses them as two distinct nodes
    # because a Strands graph node maps to exactly one executor.
    plan_reviewer: Agent
    impl_reviewer: Agent
    # Lightweight summarizer that composes the PR description from text already
    # gathered (plan/impl/review/e2e). No tools. Optional so callers that build
    # an AgentSet directly (e.g. tests) need not supply it.
    pr_writer: Agent | None = None


def _role_agent(cfg: Config, *, name: str, model_id: str, system_prompt: str, tools: list) -> Agent:
    """Build one role agent through the shared enhanced Bedrock factory.

    The default PrintingCallbackHandler is suppressed (callback_handler=None):
    the orchestrator renders all node output via stream_async + ProgressReporter,
    so the per-agent printer would only duplicate (and de-attribute) that text.
    """
    model = create_enhanced_bedrock_model(
        model_id=model_id,
        region_name=cfg.region,
        temperature=cfg.temperature,
        max_tokens=cfg.max_tokens,
    )
    return Agent(
        name=name,
        model=model,
        system_prompt=system_prompt,
        tools=tools,
        conversation_manager=_conversation_manager(),
        callback_handler=None,
    )


def _pr_writer_prompt() -> str:
    return (
        "You write concise, reader-facing GitHub pull request descriptions for "
        "ACK service-controller changes. You are given the implementation plan, "
        "the implementer's change summary, the reviewer's verdict, and the e2e "
        "result. Output GitHub-flavored markdown only, with no preamble. "
        "Structure it as: a 2-3 sentence summary of what was added; a "
        "'## Key design decisions' bulleted list containing only decisions from "
        "the plan that actually apply; then a short '## Testing' line with the "
        "e2e result. Be factual and terse; never invent details not present in "
        "the inputs."
    )


def pr_writer_system_prompt(workflow: WorkflowDefinition) -> str:
    prompt = workflow.pr_writer_prompt or _pr_writer_prompt()
    if workflow.commit_message:
        prompt += " " + commit_message.INSTRUCTIONS
    return prompt


def build_agents(cfg: Config) -> AgentSet:
    """Build the planner/implementer/reviewer agents for one run."""
    # Imported here (not at module top) so importing this module does not require
    # the tool packages to be installed — see the module docstring.
    from strands.vended_tools import file_editor, http_request, read, shell

    ctx = context.for_config(cfg)

    planner = _role_agent(
        cfg,
        name=cfg.workflow.planner_name,
        model_id=cfg.planner_model,
        system_prompt=context.planner_system_prompt(ctx, cfg.workflow),
        # Planner researches but does not write: read, search, shell, web.
        tools=[read, shell, http_request],
    )

    implementer = _role_agent(
        cfg,
        name="ack-implementer",
        model_id=cfg.implementer_model,
        system_prompt=context.implementer_system_prompt(ctx, cfg.workflow),
        # Implementer is the only writer. file_editor reads + writes + edits.
        tools=[file_editor, shell],
    )

    plan_reviewer = _role_agent(
        cfg,
        name="ack-plan-reviewer",
        model_id=cfg.reviewer_model,
        system_prompt=context.reviewer_system_prompt(
            ctx,
            cfg.workflow,
            mode="plan",
        ),
        # Reviewer reads and runs builds/tests but never writes.
        tools=[read, shell],
    )

    impl_reviewer = _role_agent(
        cfg,
        name="ack-impl-reviewer",
        model_id=cfg.reviewer_model,
        system_prompt=context.reviewer_system_prompt(
            ctx,
            cfg.workflow,
            mode="impl",
        ),
        tools=[read, shell],
    )

    # No tools: it summarizes text passed in the prompt, never touches the repo.
    pr_writer = _role_agent(
        cfg,
        name="ack-pr-writer",
        model_id=cfg.reviewer_model,
        system_prompt=pr_writer_system_prompt(cfg.workflow),
        tools=[],
    )

    return AgentSet(
        planner=planner,
        implementer=implementer,
        plan_reviewer=plan_reviewer,
        impl_reviewer=impl_reviewer,
        pr_writer=pr_writer,
    )
