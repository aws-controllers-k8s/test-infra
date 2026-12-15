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
"""Validation for untrusted workflow invocation values.

This module intentionally uses only the Python standard library so prow-job.sh
can invoke it before using service, resource, field, or AWS SDK version values
in repository paths, Git commands, or agent prompts.
"""

from __future__ import annotations

import argparse
import re

_SERVICE_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
_GO_IDENTIFIER_RE = re.compile(r"^[A-Za-z][A-Za-z0-9]*$")
_FIELD_PATH_RE = re.compile(r"^[A-Za-z][A-Za-z0-9]*(?:\.[A-Za-z][A-Za-z0-9]*)*$")
_AWS_SDK_VERSION_RE = re.compile(r"^v?[0-9]+\.[0-9]+\.[0-9]+$")
_WORK_ITEM_RE = re.compile(r"^sha256:[0-9a-f]{16}$")
# Ledger change classes (autopilot/issuefinder/classify.go) a workflow can be
# started for.
CHANGE_CLASSES = ("SDK-bump", "config-only", "hand-written-code", "new-resource")
# Detector work names of config-only items (autopilot/issuefinder classify.go
# configOnlyWork) the Dispatcher passes to add-field as --detector-work.
DETECTOR_WORKS = ("create-only", "not-generated", "server-default")
# --server-default carries the detector's server-default mark
# (ledger server_default): a read returns a value for the field the user did
# not set, whatever the detector work is. Its only value is "true".
SERVER_DEFAULT_VALUES = ("true",)
# Triage runs for needs-config items only; their finder class is one
# of these two.
TRIAGE_CHANGE_CLASSES = ("config-only", "hand-written-code")
# Detector FindingClass names of the field classes (issuefinder classToken).
FINDING_CLASSES = ("spec-field", "status-field", "lifecycle-field")
DETECTOR_WORK_RE = re.compile(r"^[a-z][a-z0-9-]{0,31}$")
# The detector's SDK target is always a per-service aws-sdk-go-v2 tag.
SDK_TO_RE = re.compile(r"^service/[a-z0-9-]+/v[0-9]+\.[0-9]+\.[0-9]+$")
MODEL_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9.:_-]{0,127}$")


def validate_inputs(
    *,
    service: str,
    resource: str,
    field: str | None = None,
    aws_sdk_version: str | None = None,
    require_field: bool = False,
    work_item: str | None = None,
    change_class: str | None = None,
    detector_work: str | None = None,
    server_default: str | None = None,
) -> list[str]:
    """Return validation problems for one workflow invocation.

    A field can be either one SDK/CRD identifier or a dotted path of identifiers,
    such as ``targetConfiguration.mcp.connector``. Empty path segments and all
    other punctuation are rejected.
    """
    problems: list[str] = []
    if not _SERVICE_RE.fullmatch(service):
        problems.append("service must match ^[a-z0-9][a-z0-9-]*$")
    if not _GO_IDENTIFIER_RE.fullmatch(resource):
        problems.append("resource must be an alphanumeric Go-style identifier")
    if require_field and field is None:
        problems.append("field is required for add-field")
    if field is not None and not _FIELD_PATH_RE.fullmatch(field):
        problems.append(
            "field must be an identifier or dotted path of identifiers "
            "(for example targetConfiguration.mcp.connector)"
        )
    if aws_sdk_version is not None and not _AWS_SDK_VERSION_RE.fullmatch(aws_sdk_version):
        problems.append("aws-sdk-version must be a semantic version such as v1.41.0")
    if (work_item is None) != (change_class is None):
        problems.append("work-item and change-class must be given together")
    if work_item is not None and not _WORK_ITEM_RE.fullmatch(work_item):
        problems.append("work-item must be sha256: and 16 hex digits")
    if change_class is not None and change_class not in CHANGE_CLASSES:
        problems.append("change-class must be one of " + ", ".join(CHANGE_CLASSES))
    if detector_work is not None and detector_work not in DETECTOR_WORKS:
        problems.append("detector-work must be one of " + ", ".join(DETECTOR_WORKS))
    if server_default is not None and server_default not in SERVER_DEFAULT_VALUES:
        problems.append("server-default must be true")
    return problems


def validate_triage_inputs(
    *,
    service: str,
    resource: str,
    field: str | None,
    finding_class: str | None,
    detector_work: str | None,
    change_class: str | None,
    sdk_to: str | None,
    work_item: str | None,
    model: str | None = None,
    server_default: str | None = None,
) -> list[str]:
    """Return validation problems for one triage invocation.

    Every value comes from the ledger through the Dispatcher; each is checked
    again here before it reaches a path, a URL or a prompt.
    """
    problems = validate_inputs(
        service=service, resource=resource, field=field, require_field=True,
        work_item=work_item, change_class=change_class, server_default=server_default,
    )
    if work_item is None:
        problems.append("work-item is required for triage")
    if change_class is not None and change_class not in TRIAGE_CHANGE_CLASSES:
        problems.append("triage takes change-class " + " or ".join(TRIAGE_CHANGE_CLASSES))
    if finding_class not in FINDING_CLASSES:
        problems.append("finding-class must be one of " + ", ".join(FINDING_CLASSES))
    if detector_work is None or not DETECTOR_WORK_RE.fullmatch(detector_work):
        problems.append("detector-work must be a detector work name such as create-only")
    elif detector_work == "server-default" and server_default is None:
        # The ledger never has one without the other (ledger Lint).
        problems.append("detector-work server-default needs server-default true")
    if sdk_to is None or not SDK_TO_RE.fullmatch(sdk_to):
        problems.append("sdk-to must be service/<package>/vX.Y.Z")
    if model is not None and not MODEL_ID_RE.fullmatch(model):
        problems.append("model must be a Bedrock model id")
    return problems


def main() -> int:
    parser = argparse.ArgumentParser(description="Validate ACK workflow inputs")
    parser.add_argument("--service", required=True)
    parser.add_argument("--resource", required=True)
    parser.add_argument("--field")
    parser.add_argument("--aws-sdk-version")
    parser.add_argument("--require-field", action="store_true")
    parser.add_argument("--work-item")
    parser.add_argument("--change-class")
    parser.add_argument("--detector-work")
    parser.add_argument("--server-default")
    parser.add_argument("--triage", action="store_true", help="check a triage invocation")
    parser.add_argument("--finding-class")
    parser.add_argument("--sdk-to")
    parser.add_argument("--model")
    args = parser.parse_args()

    if args.triage:
        problems = validate_triage_inputs(
            service=args.service,
            resource=args.resource,
            field=args.field,
            finding_class=args.finding_class,
            detector_work=args.detector_work,
            change_class=args.change_class,
            sdk_to=args.sdk_to,
            work_item=args.work_item,
            model=args.model,
            server_default=args.server_default,
        )
    else:
        problems = validate_inputs(
            service=args.service,
            resource=args.resource,
            field=args.field,
            aws_sdk_version=args.aws_sdk_version,
            require_field=args.require_field,
            work_item=args.work_item,
            change_class=args.change_class,
            detector_work=args.detector_work,
            server_default=args.server_default,
        )
    if problems:
        parser.error("; ".join(problems))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
