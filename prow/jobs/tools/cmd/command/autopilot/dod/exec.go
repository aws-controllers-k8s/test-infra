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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ExecSchema names the exec result document.
const ExecSchema = "ack.autopilot.dod-exec/v1"

// ExecNotice is written into every exec result.
const ExecNotice = "unsigned: written by the job that ran the PR's code, which could have written anything here; no gate reads or trusts this file"

// ExecResult is what an exec run (CheckSetExec) found, for people reading the
// job's artifacts. It is unsigned and written in the same process that runs
// the PR's code (go test) and code-generator over the PR's files, so the PR
// could have written any of it: no gate reads or trusts it. The gate takes
// the exec checks' outcome from the exec job's own success, as Prow records
// it, never from this file; the signed verdict lists them as delegated.
type ExecResult struct {
	Schema        string   `json:"schema"`
	Notice        string   `json:"notice"`
	Tool          Tool     `json:"tool"`
	Subject       Subject  `json:"subject"`
	ChangeClass   string   `json:"change_class"`
	WorkItem      string   `json:"work_item"`
	CodegenSHA    string   `json:"codegen_sha"`
	RuntimeSHA    string   `json:"runtime_sha"`
	SkippedByFlag []string `json:"skipped_by_flag"`
	// Outcome is pass when every binding exec check passed (a skipped binding
	// check fails, as in a verdict), else fail; Reasons are the failures.
	Outcome Status   `json:"outcome"`
	Reasons []string `json:"reasons"`
	Checks  []Check  `json:"checks"`
}

// RunExec runs ExecChecks (o.CheckSet must be CheckSetExec) on the PR head in
// a scratch clone and returns their unsigned result. An error means no
// result.
func RunExec(ctx context.Context, o Options) (*ExecResult, error) {
	if err := o.normalize(); err != nil {
		return nil, err
	}
	if o.CheckSet != CheckSetExec {
		return nil, errors.New("RunExec needs --checks exec")
	}
	r, err := runChecks(ctx, o)
	if err != nil {
		return nil, err
	}
	// Decided like a verdict, over the exec checks alone; provenance is not
	// among them.
	d := decide(o.ChangeClass, false, r.checks)
	return &ExecResult{
		Schema: ExecSchema, Notice: ExecNotice, Tool: r.tool, Subject: r.subject,
		ChangeClass: r.inputs.ChangeClass, WorkItem: r.inputs.WorkItem,
		CodegenSHA: r.inputs.CodegenSHA, RuntimeSHA: r.inputs.RuntimeSHA,
		SkippedByFlag: r.inputs.SkippedByFlag,
		Outcome:       d.Verdict, Reasons: d.Reasons, Checks: d.Checks,
	}, nil
}

// MarshalExecResult sorts every list and returns the result's bytes.
func MarshalExecResult(r *ExecResult) ([]byte, error) {
	for i := range r.Checks {
		r.Checks[i].normalize()
	}
	if r.Checks == nil {
		r.Checks = []Check{}
	}
	r.Reasons = sortedUnique(r.Reasons)
	r.SkippedByFlag = sortedUnique(r.SkippedByFlag)
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// WriteExecText is the human-readable form of an exec result.
func WriteExecText(w io.Writer, r *ExecResult) error {
	var b strings.Builder
	for _, c := range r.Checks {
		role := "info"
		if c.Binding {
			role = "binding"
		}
		fmt.Fprintf(&b, "check %-16s %-4s %-7s %s\n", c.ID, c.Status, role, strings.Join(c.Reasons, ","))
		for _, f := range c.Findings {
			mark := " "
			if f.Fails {
				mark = "!"
			}
			fmt.Fprintf(&b, "  %s %s %s:%d %s\n", mark, f.Signature, f.File, f.Line, f.Detail)
		}
	}
	fmt.Fprintf(&b, "exec %s head=%s tree=%s reasons=%s\n", r.Outcome, r.Subject.HeadSHA, r.Subject.HeadTree, strings.Join(r.Reasons, ","))
	fmt.Fprintf(&b, "exec result %s\n", r.Notice)
	_, err := io.WriteString(w, b.String())
	return err
}
