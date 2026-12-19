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
"""Fix-bug workflow adapter built on the shared role-based ACK harness.

The job script collects the bug report into ISSUE_FILE before this runs (see
FIX_BUG's context_env).
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Optional

from config.defaults import DEFAULT_MODEL_ID
from roles.workflow import FIX_BUG
from workflows.ack_workflow import ACKWorkflowRunner, WorkflowRequest


@dataclass
class BugFixInput:
    """Inputs for fixing one reported bug in an existing ACK resource."""

    service: str
    resource: str
    aws_sdk_version: Optional[str] = None
    model_id: str = DEFAULT_MODEL_ID


@dataclass
class BugFixOutput:
    """Result of one fix-bug run."""

    success: bool
    service: str
    resource: str
    build_logs: str = ""
    error_message: str = ""
    config_changes: str = ""
    report: str = ""


class ACKBugWorkflow:
    """Public fix-bug adapter backed by the shared workflow runner."""

    def __init__(self, runner: ACKWorkflowRunner | None = None) -> None:
        self._runner = runner or ACKWorkflowRunner()

    async def run(self, input_data: BugFixInput) -> BugFixOutput:
        result = await self._runner.run(
            WorkflowRequest(
                definition=FIX_BUG,
                service=input_data.service,
                resource=input_data.resource,
                aws_sdk_version=input_data.aws_sdk_version,
                model_id=input_data.model_id,
            )
        )
        return BugFixOutput(
            success=result.success,
            service=result.service,
            resource=result.resource,
            build_logs=result.build_logs,
            error_message=result.error_message,
            config_changes=result.config_changes,
            report=result.report,
        )


def create_ack_bug_workflow() -> ACKBugWorkflow:
    """Factory for the fix-bug workflow."""
    return ACKBugWorkflow()
