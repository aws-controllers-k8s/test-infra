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

package dispatcher

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ResultSchema is the schema of agent-result.json, written by
// prow/agent-workflows/agents/workflows/result.py. Both sides test against
// the testdata/agent-result-v1*.json golden files.
const ResultSchema = "ack.autopilot.result/v1"

// MaxResultBytes bounds what is read from a run's artifacts. A launcher reads
// at most MaxResultBytes+1 bytes, so a larger file fails ParseResult.
const MaxResultBytes = 64 << 10

// Upper bounds on a single run's counts. Real runs are far below them; they
// keep a bad or hostile file from pushing the ledger's running totals past
// what fits in an int64 or int.
const (
	maxResultTokens = 1 << 40
	maxResultCount  = 1000
)

// infraReasons are the reasons of a "failed" run that the job's environment
// caused, not the agent's work: a setup step, GitHub, the model service or the
// job itself failed. reconcile backs them off (infraRetry); every other
// "failed" reason, including an unknown one, is the agent's work failing, which
// is retried at once and escalates after max_runs_per_item. Keep in sync with
// INFRA_REASONS in prow/agent-workflows/agents/workflows/result.py; both sides
// test against testdata/result-reasons-v1.json.
var infraReasons = map[string]bool{
	// prow-job.sh: the file it creates, so the job died before recording
	// anything (a clone, sync or auth step failed, or the pod was killed).
	"JOB_INCOMPLETE": true,
	// prow-job.sh: GitHub and git.
	"FORK_FAILED":                true,
	"CLONE_MISMATCH":             true,
	"FEEDBACK_COLLECTION_FAILED": true,
	"PUSH_FAILED":                true,
	"PR_CREATE_FAILED":           true,
	// prow-job.sh: GET /user for the token's account, and the pre-push
	// preflight failing to build or decide. PREFLIGHT_FAILED (the preflight
	// blocked the commit) is the agent's work.
	"IDENTITY_LOOKUP_FAILED": true,
	"PREFLIGHT_UNAVAILABLE":  true,
	// prow-job.sh and the harness: e2e setup (Docker, the test role, the
	// test config) or an e2e run that timed out or could not start.
	"E2E_SETUP_FAILED": true,
	"E2E_NOT_RUN":      true,
	"E2E_ERROR":        true,
	// The harness: inputs or checkouts the job should have provided, the model
	// service throttling or unavailable, or any other harness exception.
	"MISSING_INPUTS":    true,
	"MISSING_CHECKOUT":  true,
	"MODEL_UNAVAILABLE": true,
	"HARNESS_ERROR":     true,
	// sdk-bump (no LLM): GitHub, git and the checkout the job made, a module
	// download, a regeneration step cut short or failing on the network, the
	// gate failing to run or failing only on its environment. Its other
	// failed reason (BRANCH_MOVED) is the bump's own work; a regeneration
	// step that fails otherwise is needs_human.
	"GITHUB_READ_FAILED":  true,
	"FETCH_FAILED":        true,
	"PR_UPDATE_FAILED":    true,
	"CHECKOUT_UNREADABLE": true,
	"DIRTY_CHECKOUT":      true,
	"COMMIT_FAILED":       true,
	"GO_GET_FAILED":       true,
	"GATE_ERROR":          true,
	"GATE_ENV":            true,
	"REGEN_ENV_FAILED":    true,
	// triage: the public clone, the SDK model download, or the
	// Bedrock call. reconcileTriage backs these off too (triageFailed).
	"CONTROLLER_CLONE_FAILED": true,
	"SDK_MODEL_FETCH_FAILED":  true,
	"MODEL_CALL_FAILED":       true,
}

// InfraReason reports whether reason, from a run whose outcome is "failed",
// is an infrastructure failure. An unknown reason is not: it fails toward a
// person.
func InfraReason(reason string) bool { return infraReasons[reason] }

type resultFile struct {
	Schema    string `json:"schema"`
	Workflow  string `json:"workflow"`
	WorkItem  string `json:"work_item"`
	ProwJobID string `json:"prow_job_id"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason"`
	PR        string `json:"pr"`
	Tokens    struct {
		Input  int64 `json:"input"`
		Output int64 `json:"output"`
		Total  int64 `json:"total"`
	} `json:"tokens"`
	Iterations struct {
		Impl   int `json:"impl"`
		Replan int `json:"replan"`
	} `json:"iterations"`
	E2E struct {
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
	} `json:"e2e"`
	// Triage is kept raw; ParseTriage checks it strictly.
	Triage json.RawMessage `json:"triage"`
}

// ErrResultSchema is returned for a file whose schema is not ResultSchema.
// Additive changes stay inside v1 (the reader ignores unknown fields). A new
// schema ships reader first: the Dispatcher learns to read it before any
// image writes it. A mismatch is a rollout error, so a caller should escalate
// it rather than retry the run.
var ErrResultSchema = errors.New("unsupported agent-result.json schema")

// ParseResult decodes a run's agent-result.json for the work item workItem,
// which must not be empty and must equal the file's work_item, so a launcher
// can never apply another item's result. Use ParseResultAny for a run with no
// work item (one started by hand).
func ParseResult(data []byte, workItem string) (RunResult, error) {
	if workItem == "" {
		return RunResult{}, errors.New("no work item to check agent-result.json against")
	}
	f, err := parseResult(data)
	if err != nil {
		return RunResult{}, err
	}
	if f.WorkItem != workItem {
		return RunResult{}, fmt.Errorf("agent-result.json is for work item %q, want %q", f.WorkItem, workItem)
	}
	return f.runResult(), nil
}

// ParseResultAny is ParseResult without the work-item check, for a run no
// Dispatcher started (read-result with no --work-item, a hand-started run).
func ParseResultAny(data []byte) (RunResult, error) {
	f, err := parseResult(data)
	if err != nil {
		return RunResult{}, err
	}
	return f.runResult(), nil
}

// parseResult checks only structure; reconcile still checks the outcome,
// reason and PR link. Unknown fields are ignored, so a newer writer with
// extra fields still parses.
//
// encoding/json is looser than result.py, which refuses all three of these:
// keys match case-insensitively ("Work_Item" fills WorkItem), a null group
// ("tokens": null) reads as zeros, and a duplicate key keeps its last value.
// That is fine for a reader whose values are checked again; the work-item
// check guards against launcher miswiring, not an adversarial run.
func parseResult(data []byte) (resultFile, error) {
	var f resultFile
	if len(data) > MaxResultBytes {
		return f, fmt.Errorf("agent-result.json is larger than %d bytes", MaxResultBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&f); err != nil {
		return f, fmt.Errorf("decode agent-result.json: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return f, errors.New("decode agent-result.json: data after the object")
	}
	if f.Schema != ResultSchema {
		return f, fmt.Errorf("%w: %q, want %q", ErrResultSchema, f.Schema, ResultSchema)
	}
	// result.py always writes an outcome (failed/JOB_INCOMPLETE until told
	// otherwise), so a file without one was cut off or miswritten: an error,
	// which is retried, not an unknown verdict, which escalates.
	if f.Outcome == "" {
		return f, errors.New("agent-result.json has no outcome")
	}
	if f.Tokens.Input < 0 || f.Tokens.Output < 0 || f.Tokens.Total < 0 ||
		f.E2E.Attempts < 0 || f.Iterations.Impl < 0 || f.Iterations.Replan < 0 {
		return f, errors.New("agent-result.json has a negative count")
	}
	if f.Tokens.Input > maxResultTokens || f.Tokens.Output > maxResultTokens || f.Tokens.Total > maxResultTokens {
		return f, fmt.Errorf("agent-result.json tokens out of range (max %d)", int64(maxResultTokens))
	}
	if f.E2E.Attempts > maxResultCount || f.Iterations.Impl > maxResultCount || f.Iterations.Replan > maxResultCount {
		return f, fmt.Errorf("agent-result.json iterations or e2e.attempts out of range (max %d)", maxResultCount)
	}
	return f, nil
}

// runResult is what reconcile is handed. Tokens is the larger of total and
// input+output, so a file cannot under-report by its total alone (each value
// is at most maxResultTokens, so the sum cannot overflow). The counts stay
// advisory: the run writes them (see ledger.Usage).
func (f resultFile) runResult() RunResult {
	return RunResult{
		Outcome: f.Outcome, Reason: f.Reason, PR: f.PR, Workflow: f.Workflow, ProwJobID: f.ProwJobID,
		Tokens:  max(f.Tokens.Total, f.Tokens.Input+f.Tokens.Output),
		E2ERuns: f.E2E.Attempts,
		Triage:  f.Triage,
	}
}
