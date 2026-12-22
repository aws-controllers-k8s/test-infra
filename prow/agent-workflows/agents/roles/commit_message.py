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
"""Split and validate the commit message the PR writer emits.

Workflows with `commit_message` set ask the PR writer to end its output with
a line `=== COMMIT MESSAGE ===` followed by the message. prow-job.sh commits
with the validated message and falls back to its static one when it is empty.
"""

from __future__ import annotations

import re
import textwrap

COMMIT_HEADER = "=== COMMIT MESSAGE ==="
COMMIT_HEADER_RE = re.compile(r"^=== COMMIT MESSAGE ===[ \t]*$", re.MULTILINE)

MAX_WIDTH = 72
SUBJECT_RE = re.compile(r"^(fix|feat|refactor|test|chore|docs)(\([\w./-]+\))?: \S.*$")
ISSUE_REF_RE = re.compile(r"#\d+")
TRAILER_RE = re.compile(r"^(Fixes|Resolves|Closes|Refs|Co-Authored-By|Signed-off-by):? ", re.IGNORECASE)

INSTRUCTIONS = (
    "After the description, output a line containing only "
    f"`{COMMIT_HEADER}`, then the commit message. Its first line is the "
    "subject: `fix: <what changed>` in the imperative, lowercase after the "
    "prefix, at most 72 characters, with no trailing period. Name the code "
    "change (for example `fix: ignore unset sseType against KMS in Table SSE "
    "compare`), never the issue number. Then a blank line and 1-2 sentences "
    "giving the root cause and how the change fixes it. No trailers, issue "
    "references, file lists, or markdown."
)


def split_commit_message(text: str) -> tuple[str, str]:
    """Return (text before the header, raw commit message)."""
    match = COMMIT_HEADER_RE.search(text)
    if not match:
        return text, ""
    return text[: match.start()].rstrip(), text[match.end():].strip()


def normalize(raw: str) -> str:
    """Return the message wrapped at 72 columns, or '' if the subject is invalid."""
    lines = [line.rstrip() for line in raw.strip().strip("`").strip().splitlines()]
    lines = [line for line in lines if not line.startswith("```")]
    while lines and not lines[0]:
        lines.pop(0)
    if not lines:
        return ""
    subject = lines[0].strip()
    if (
        len(subject) > MAX_WIDTH
        or subject.endswith(".")
        or not SUBJECT_RE.match(subject)
        or ISSUE_REF_RE.search(subject)
    ):
        return ""
    words = [
        line.strip()
        for line in lines[1:]
        if line.strip() and not TRAILER_RE.match(line.strip())
    ]
    body = textwrap.fill(
        " ".join(words),
        width=MAX_WIDTH,
        break_long_words=False,
        break_on_hyphens=False,
    )
    return subject + (f"\n\n{body}" if body else "")
