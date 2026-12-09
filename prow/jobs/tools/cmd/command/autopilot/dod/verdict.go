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

// Package dod is ACK Autopilot's Definition-of-Done gate runner.
// It checks one controller PR without an LLM or credentials and writes
// a reproducible verdict document. A run does every check (CheckSetAll), or
// is one half of a split: a static run (CheckSetStatic) runs nothing from the
// PR (git, crd-compat-check, the SDK model as data) and writes a verdict that
// delegates the exec checks, and an exec run (CheckSetExec) runs those, the
// ones that execute the PR's code or regenerate over it, and writes an
// unsigned result nothing trusts.
package dod

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Schema names the verdict document. v2 added check_set, delegated and
// delegated_ref, the delegated check status and the pending verdict.
const Schema = "ack.autopilot.verdict/v2"

// ToolName is recorded in every verdict.
const ToolName = "ack-build-tools autopilot dod"

// TrailerKey is the provenance trailer that carries a verdict's digest.
const TrailerKey = "Gate-Verdict"

const maxVerdictBytes = 4 << 20

// delegatedRefRE is a delegated_ref: one printable token.
var delegatedRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+=-]{0,255}$`)

// Status is a check's outcome (pass, fail, skip or delegated) or a verdict's
// (pass, fail or pending).
type Status string

const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
	// StatusDelegated is a check this run did not run because another job
	// runs it (a static run's ExecChecks). It is neither a pass nor a skip.
	StatusDelegated Status = "delegated"
	// StatusPending is a verdict whose checks that ran pass but which
	// delegated checks: it is not a pass, and the delegated checks must pass
	// in their own job before anything may treat the PR as gated.
	StatusPending Status = "pending"
)

// ReasonDelegated is a delegated check's only reason: the check set that runs
// it.
const ReasonDelegated = "DELEGATED_TO_EXEC"

// Finding is one observation. Fails marks the findings that fail their check;
// the others are inventory. Detail never holds a secret value.
type Finding struct {
	Signature string `json:"signature"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Fails     bool   `json:"fails"`
}

// Check is one gate's result. Reclassify is the least change class its
// findings require; Labels are PR labels it asks for.
type Check struct {
	ID         string    `json:"id"`
	Binding    bool      `json:"binding"`
	Status     Status    `json:"status"`
	Reasons    []string  `json:"reasons"`
	Reclassify string    `json:"reclassify,omitempty"`
	Labels     []string  `json:"labels"`
	Findings   []Finding `json:"findings"`
}

type Tool struct {
	Name     string `json:"name"`
	Revision string `json:"revision"`
}

// Subject is what the verdict is about: the merge base, the head commit and
// its tree. Verify checks the tree (a squash merge keeps it, not the commit);
// HeadSHA names the commits provenance and leak-inventory read, which a
// same-tree force-push replaces, so a consumer that has the PR head compares
// it too.
type Subject struct {
	Repo     string `json:"repo"`
	Service  string `json:"service"`
	BaseSHA  string `json:"base_sha"`
	HeadSHA  string `json:"head_sha"`
	HeadTree string `json:"head_tree"`
}

// Inputs records everything besides the subject that the checks read.
type Inputs struct {
	ChangeClass string `json:"change_class"`
	WorkItem    string `json:"work_item"`
	// PRBodySHA256 is PRBodyDigest of the PR body leak-inventory scanned,
	// "" when none was given.
	PRBodySHA256 string `json:"pr_body_sha256"`
	CodegenSHA   string `json:"codegen_sha"`
	RuntimeSHA   string `json:"runtime_sha"`
	// IgnoreLoader is IgnoreLoader(): the code-generator version
	// ignore-effective loads models with, which can differ from codegen_sha.
	IgnoreLoader    string   `json:"ignore_loader"`
	CRDCompatSource string   `json:"crd_compat_source"`
	CRDCompatSHA256 string   `json:"crd_compat_sha256"`
	SDKModel        string   `json:"sdk_model"`
	SDKModelSHA256  string   `json:"sdk_model_sha256"`
	SkippedByFlag   []string `json:"skipped_by_flag"`
}

// Verdict is the ack.autopilot.verdict/v2 document.
type Verdict struct {
	Schema       string   `json:"schema"`
	Tool         Tool     `json:"tool"`
	Subject      Subject  `json:"subject"`
	Inputs       Inputs   `json:"inputs"`
	Verdict      Status   `json:"verdict"`
	Reasons      []string `json:"reasons"`
	ReclassifyTo string   `json:"reclassify_to"`
	Labels       []string `json:"labels"`
	HumanCommits int      `json:"human_commits"`
	NotCovered   []string `json:"not_covered"`
	// CheckSet is "all" when every check ran here, "static" when Delegated
	// names the checks another job runs (decide sets both from the checks).
	CheckSet  string   `json:"check_set"`
	Delegated []string `json:"delegated"`
	// DelegatedRef identifies the run of the delegated checks, as whoever
	// launched both jobs named it; "" when not recorded, and always "" in an
	// "all" verdict. It is recorded, never checked: the gate matches the
	// delegated run itself.
	DelegatedRef string  `json:"delegated_ref"`
	Checks       []Check `json:"checks"`
}

// newCheck builds a check from its findings: fail when any finding fails.
// Reasons are the failing signatures, sorted and unique.
func newCheck(id string, findings []Finding) Check {
	c := Check{ID: id, Status: StatusPass, Findings: findings}
	for _, f := range findings {
		if f.Fails {
			c.Status = StatusFail
			c.Reasons = append(c.Reasons, f.Signature)
		}
	}
	c.Reasons = sortedUnique(c.Reasons)
	return c
}

// skipCheck is a check that did not run, and why.
func skipCheck(id, reason string) Check {
	return Check{ID: id, Status: StatusSkip, Reasons: []string{reason}}
}

// DelegatedCheck is a check this run left to the exec job.
func DelegatedCheck(id string) Check {
	return Check{ID: id, Status: StatusDelegated, Reasons: []string{ReasonDelegated}}
}

func sortedUnique(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []string{}
	}
	return out
}

func (c *Check) normalize() {
	c.Reasons = sortedUnique(c.Reasons)
	c.Labels = sortedUnique(c.Labels)
	slices.SortFunc(c.Findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Signature, b.Signature), cmp.Compare(a.Detail, b.Detail),
			cmp.Compare(fmt.Sprint(a.Fails), fmt.Sprint(b.Fails)))
	})
	c.Findings = slices.Compact(c.Findings)
	if c.Findings == nil {
		c.Findings = []Finding{}
	}
}

// Marshal sorts every list and returns the document's canonical bytes, which
// Digest hashes. The check order is kept (decide sets it).
func Marshal(v *Verdict) ([]byte, error) {
	for i := range v.Checks {
		v.Checks[i].normalize()
	}
	if v.Checks == nil {
		v.Checks = []Check{}
	}
	v.Reasons = sortedUnique(v.Reasons)
	v.Labels = sortedUnique(v.Labels)
	v.NotCovered = sortedUnique(v.NotCovered)
	v.Delegated = sortedUnique(v.Delegated)
	v.Inputs.SkippedByFlag = sortedUnique(v.Inputs.SkippedByFlag)
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Digest is "sha256:<64 hex>" of the exact bytes.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Trailer is the Gate-Verdict trailer line for a verdict's bytes.
func Trailer(b []byte) string { return TrailerKey + ": " + Digest(b) }

// PRBodyDigest is the digest of a PR body without its Gate-Verdict trailer
// lines (which are written after the verdict), with CRLF read as LF and
// surrounding whitespace dropped; "" for no body.
func PRBodyDigest(body []byte) string {
	if body == nil {
		return ""
	}
	var keep []string
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if m := trailerLine.FindStringSubmatch(line); m != nil && strings.EqualFold(m[1], TrailerKey) {
			continue
		}
		keep = append(keep, line)
	}
	return Digest([]byte(strings.TrimSpace(strings.Join(keep, "\n"))))
}

// ParseVerdict decodes a verdict strictly: unknown keys, trailing data, another
// schema (v1 included) or a verdict other than pass, fail or pending are
// errors.
func ParseVerdict(data []byte) (*Verdict, error) {
	if len(data) > maxVerdictBytes {
		return nil, fmt.Errorf("verdict is larger than %d bytes", maxVerdictBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var v Verdict
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("decode verdict: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("decode verdict: data after the object")
	}
	if v.Schema != Schema {
		return nil, fmt.Errorf("verdict schema %q, want %q", v.Schema, Schema)
	}
	if v.Verdict != StatusPass && v.Verdict != StatusFail && v.Verdict != StatusPending {
		return nil, fmt.Errorf("verdict %q is not pass, fail or pending", v.Verdict)
	}
	return &v, nil
}

// TrailerValue returns the Gate-Verdict value in the last trailer block of a
// PR body or commit message.
func TrailerValue(text []byte) (string, bool) {
	vs := parseTrailers(string(text))[TrailerKey]
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

var trailerLine = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*):[ \t]*(.*?)[ \t]*$`)

// parseTrailers returns the trailers in a message's last paragraph, or nil
// when the message has one paragraph or any line of the last one is not a
// "Key: value" line (git's rule, without continuation lines).
func parseTrailers(msg string) map[string][]string {
	paras := strings.Split(strings.TrimSpace(strings.ReplaceAll(msg, "\r\n", "\n")), "\n\n")
	if len(paras) < 2 {
		return nil
	}
	out := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(paras[len(paras)-1]), "\n") {
		m := trailerLine.FindStringSubmatch(line)
		if m == nil {
			return nil
		}
		out[m[1]] = append(out[m[1]], m[2])
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
