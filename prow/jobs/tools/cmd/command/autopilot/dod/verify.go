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
	"errors"
	"fmt"
	"slices"
)

var (
	ErrDigestMismatch  = errors.New("the verdict's digest is not the Gate-Verdict value")
	ErrTreeMismatch    = errors.New("the verdict's head_tree is not the commit's tree")
	ErrBaseNotAncestor = errors.New("the verdict's base_sha is not an ancestor of the commit")
	ErrInconsistent    = errors.New("the verdict does not follow from its checks")
)

// Commits answers the two questions Verify asks about a commit. A local git
// checkout answers them (Verify); the Dispatcher, which has no checkout,
// answers them through the GitHub API.
type Commits interface {
	// TreeSHA is the commit's tree.
	TreeSHA(ctx context.Context, commit string) (string, error)
	// IsAncestor reports whether base is an ancestor of commit (or is it).
	IsAncestor(ctx context.Context, base, commit string) (bool, error)
}

// Verify checks a Gate-Verdict value against a verdict file and a commit:
// the digest matches the exact bytes, the document is one decide could have
// written (Consistent), the commit has the verdict's head tree, and the
// verdict's base is an ancestor of the commit (the metrics and, in Phase 5, the
// Merger). This shows the three agree; it does not show who wrote the file.
// That needs VerifySignature, or a trailer only the bot can write. A pending
// verdict (a static run's) verifies too; it is not a pass, and the caller
// must see its Delegated checks pass in their own job.
func Verify(ctx context.Context, repoDir, commit string, data []byte, want string) (*Verdict, error) {
	return VerifyWith(ctx, gitCommits{gitRepo{dir: repoDir}}, commit, data, want)
}

// VerifyWith is Verify with the commit questions answered by c.
func VerifyWith(ctx context.Context, c Commits, commit string, data []byte, want string) (*Verdict, error) {
	v, err := ParseVerdict(data)
	if err != nil {
		return nil, err
	}
	if got := Digest(data); got != want {
		return v, fmt.Errorf("%w: file %s, trailer %s", ErrDigestMismatch, got, want)
	}
	if err := Consistent(v); err != nil {
		return v, err
	}
	tree, err := c.TreeSHA(ctx, commit)
	if err != nil {
		return v, err
	}
	if tree != v.Subject.HeadTree {
		return v, fmt.Errorf("%w: %s has %s, the verdict says %s", ErrTreeMismatch, commit, tree, v.Subject.HeadTree)
	}
	ok, err := c.IsAncestor(ctx, v.Subject.BaseSHA, commit)
	if err != nil {
		return v, err
	}
	if !ok {
		return v, fmt.Errorf("%w: %s", ErrBaseNotAncestor, v.Subject.BaseSHA)
	}
	return v, nil
}

// Consistent errors unless v is what decide writes for its own checks: this
// tool's name, a gated class, every check in CheckOrder, each check's status
// and reasons following from its findings, each check's binding flag, and the
// verdict, reasons, reclassify_to, labels, not_covered, check_set and
// delegated recomputed. A delegated check carries nothing but its one reason,
// the delegated checks are none or exactly ExecChecks, and delegated_ref is
// empty unless some are. A static verdict is consistent with build and
// regen-clean delegated, and its verdict is then pending or fail, never pass:
// consistency never covers a check that did not run. A hand-written "pass"
// with no checks fails here; a fully forged document does not, which is what
// the signature is for.
func Consistent(v *Verdict) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInconsistent, fmt.Sprintf(format, args...))
	}
	if v.Tool.Name != ToolName {
		return bad("tool %q", v.Tool.Name)
	}
	if !validClass(v.Inputs.ChangeClass) {
		return bad("change_class %q", v.Inputs.ChangeClass)
	}
	if len(v.Checks) != len(CheckOrder) {
		return bad("%d checks, want %d", len(v.Checks), len(CheckOrder))
	}
	checks := make([]Check, len(v.Checks))
	provBinds := false
	for i, c := range v.Checks {
		if c.ID != CheckOrder[i] {
			return bad("check %d is %q, want %q", i, c.ID, CheckOrder[i])
		}
		if c.ID == CheckProvenance {
			provBinds = c.Binding
		}
		var want Check
		switch c.Status {
		case StatusSkip:
			want = Check{ID: c.ID, Status: StatusSkip, Reasons: c.Reasons}
			if len(c.Reasons) != 1 || len(c.Findings) != 0 {
				return bad("skipped check %s", c.ID)
			}
		case StatusDelegated:
			want = DelegatedCheck(c.ID)
			if len(c.Findings) != 0 || len(c.Labels) != 0 || c.Reclassify != "" {
				return bad("delegated check %s carries results", c.ID)
			}
		case StatusPass, StatusFail:
			want = newCheck(c.ID, slices.Clone(c.Findings))
		default:
			return bad("check %s status %q", c.ID, c.Status)
		}
		if want.Status != c.Status || !slices.Equal(sortedUnique(want.Reasons), sortedUnique(c.Reasons)) {
			return bad("check %s: status or reasons do not follow from its findings", c.ID)
		}
		checks[i] = c
	}
	d := decide(v.Inputs.ChangeClass, provBinds, checks)
	if len(d.Delegated) > 0 && !slices.Equal(sortedUnique(d.Delegated), sortedUnique(ExecChecks)) {
		return bad("delegated %v, want none or %v", d.Delegated, ExecChecks)
	}
	for i := range checks {
		if checks[i].Binding != v.Checks[i].Binding {
			return bad("check %s binding", checks[i].ID)
		}
	}
	switch {
	case d.Verdict != v.Verdict:
		return bad("verdict %s, its checks give %s", v.Verdict, d.Verdict)
	case !slices.Equal(sortedUnique(d.Reasons), sortedUnique(v.Reasons)):
		return bad("reasons")
	case d.ReclassifyTo != v.ReclassifyTo:
		return bad("reclassify_to %q, its checks give %q", v.ReclassifyTo, d.ReclassifyTo)
	case !slices.Equal(sortedUnique(d.Labels), sortedUnique(v.Labels)):
		return bad("labels")
	case !slices.Equal(sortedUnique(d.NotCovered), sortedUnique(v.NotCovered)):
		return bad("not_covered")
	case d.CheckSet != v.CheckSet:
		return bad("check_set %q, its checks give %q", v.CheckSet, d.CheckSet)
	case !slices.Equal(sortedUnique(d.Delegated), sortedUnique(v.Delegated)):
		return bad("delegated")
	case v.DelegatedRef != "" && (v.CheckSet != CheckSetStatic || !delegatedRefRE.MatchString(v.DelegatedRef)):
		return bad("delegated_ref %q", v.DelegatedRef)
	}
	return nil
}

// gitCommits answers Commits from a local checkout.
type gitCommits struct{ g gitRepo }

func (c gitCommits) TreeSHA(ctx context.Context, commit string) (string, error) {
	return c.g.treeSHA(ctx, commit)
}

// IsAncestor treats any merge-base failure as "not an ancestor", as Verify
// always has: an unknown base is not an ancestor.
func (c gitCommits) IsAncestor(ctx context.Context, base, commit string) (bool, error) {
	_, err := c.g.run(ctx, "merge-base", "--is-ancestor", "--end-of-options", base, commit)
	return err == nil, nil
}
