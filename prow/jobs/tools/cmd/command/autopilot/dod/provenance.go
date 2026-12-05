// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package dod

import (
	"slices"
	"strings"
)

func firstValue(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return vs[0]
}

func botEmail(email string, botEmails []string) bool {
	return slices.ContainsFunc(botEmails, func(e string) bool { return strings.EqualFold(e, email) })
}

// isBot reports whether a commit's author is a bot email.
func isBot(c commit, botEmails []string) bool { return botEmail(c.AuthorEmail, botEmails) }

// humanCommit reports whether a person made or rewrote a commit: its author
// or its committer is not a bot email. Both are set by whoever pushes, so this
// is a count, not proof of origin.
func humanCommit(c commit, botEmails []string) bool {
	return !isBot(c, botEmails) || !botEmail(c.CommitterEmail, botEmails)
}

// autopilotHead reports whether the PR head claims to be autopilot's: its
// author is a bot email, or it carries a Producer: autopilot/* trailer. Such a
// head makes provenance binding even without --work-item, so a bot head that
// lacks its Work-Item trailer fails instead of going unchecked.
func autopilotHead(head commit, botEmails []string) bool {
	return isBot(head, botEmails) || strings.HasPrefix(firstValue(parseTrailers(head.Message)["Producer"]), "autopilot/")
}

// autopilotPR decides whether provenance binds without a work item. When the
// PR author is known (Prow's JOB_SPEC), it alone decides: commit emails and
// trailers are set by whoever pushes. Without one (a local run), the head
// commit decides (autopilotHead).
func autopilotPR(prAuthor string, botLogins []string, head commit, botEmails []string) bool {
	if prAuthor != "" {
		return slices.ContainsFunc(botLogins, func(l string) bool { return strings.EqualFold(l, prAuthor) })
	}
	return autopilotHead(head, botEmails)
}

// checkProvenance: a commit by a bot email must carry the
// trailers for this work item and class (fail closed). A commit or
// merge whose author or committer is not a bot is a human commit, allowed and
// counted; a bot-authored commit a person rewrote is both. It returns the
// human commit count.
func checkProvenance(commits []commit, botEmails []string, workItem, class string) (Check, int) {
	if len(botEmails) == 0 {
		return skipCheck(CheckProvenance, "NO_BOT_EMAILS"), 0
	}
	var findings []Finding
	humans, bots := 0, 0
	for _, c := range commits {
		short := c.SHA
		if len(short) > 12 {
			short = short[:12]
		}
		if humanCommit(c, botEmails) {
			humans++
			what := "commit "
			if c.Merge {
				what = "merge "
			}
			findings = append(findings, Finding{Signature: "HUMAN_COMMIT", Detail: what + short})
		}
		if c.Merge || !isBot(c, botEmails) {
			continue
		}
		bots++
		t := parseTrailers(c.Message)
		sig := ""
		switch {
		case !strings.HasPrefix(firstValue(t["Producer"]), "autopilot/"):
			sig = "BOT_COMMIT_WITHOUT_TRAILERS"
		case firstValue(t["Work-Item"]) == "":
			sig = "BOT_COMMIT_WITHOUT_WORK_ITEM"
		case workItem != "" && firstValue(t["Work-Item"]) != workItem:
			sig = "BOT_COMMIT_WRONG_WORK_ITEM"
		case firstValue(t["Change-Class"]) != class:
			sig = "BOT_COMMIT_WRONG_CLASS"
		}
		if sig != "" {
			findings = append(findings, Finding{Signature: sig, Detail: "commit " + short, Fails: true})
		}
	}
	if bots == 0 {
		findings = append(findings, Finding{Signature: "NO_BOT_COMMIT", Fails: true})
	}
	return newCheck(CheckProvenance, findings), humans
}
