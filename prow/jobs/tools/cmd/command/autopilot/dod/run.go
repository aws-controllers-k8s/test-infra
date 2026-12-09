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
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"

	acksdk "github.com/aws-controllers-k8s/code-generator/pkg/sdk"
)

// Options are one run's inputs. RepoDir is read, never written.
type Options struct {
	RepoDir, Repo, Service string
	BaseRef, HeadRef       string
	ChangeClass, WorkItem  string
	BotEmails              []string
	// PRAuthor is the PR's GitHub author; when set, it alone decides whether
	// this is an autopilot PR (BotLogins), since commit emails are spoofable.
	PRAuthor  string
	BotLogins []string
	// CodegenDir and RuntimeDir are code-generator and runtime checkouts at
	// the SHAs the run is pinned to; regen-clean skips without CodegenDir.
	CodegenDir, RuntimeDir string
	// ACKGenerate is a built ack-generate with crd-compat JSON output, run in the
	// scratch clone; CRDCompatJSON is the same document from a file. At most
	// one is set.
	ACKGenerate   string
	CRDCompatJSON []byte
	// SDKModelPath overrides the model ack-generate cached under CacheDir.
	SDKModelPath, CacheDir string
	PRBody                 []byte
	Skip                   []string
	// CheckSet is CheckSetAll ("" too), CheckSetStatic or CheckSetExec. A
	// static run regenerates nothing and runs no go, so it takes no
	// CodegenDir or RuntimeDir, and delegates ExecChecks. It may run
	// ACKGenerate's crd-compat-check, which only parses the PR's CRD YAML,
	// and it fetches the head pin's SDK model into CacheDir when the cache
	// does not have it (one JSON file, read as data). An exec run takes none
	// of the static checks' inputs (ACKGenerate, CRDCompatJSON, SDKModelPath,
	// PRBody) and goes through RunExec.
	CheckSet string
	// DelegatedRef is recorded as a static verdict's delegated_ref: where
	// the delegated checks run (for example the exec job's launch and head).
	DelegatedRef string
	// BuildSandbox is a command prefix the build check runs every go step
	// through, so PR code cannot write the exec result or reach what the
	// job's root process holds. Empty runs go directly. A static run, which
	// builds nothing, refuses it.
	BuildSandbox []string
	ToolRevision string
	Run          Runner
	Log          io.Writer
	// fetchModel replaces fetchModelFile in tests.
	fetchModel modelFetcher
}

var (
	workItemRE = regexp.MustCompile(`^sha256:[0-9a-f]{16}$`)
	serviceRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

func (o *Options) normalize() error {
	switch {
	case o.RepoDir == "":
		return errors.New("--repo-dir must be set")
	case !serviceRE.MatchString(o.Service):
		return fmt.Errorf("--service %q is not a service alias", o.Service)
	case strings.TrimSpace(o.BaseRef) == "":
		return errors.New("--base-ref must be set")
	case !validClass(o.ChangeClass):
		return fmt.Errorf("--change-class %q is not one of %s", o.ChangeClass, strings.Join(InputClasses, ", "))
	case o.WorkItem != "" && !workItemRE.MatchString(o.WorkItem):
		return fmt.Errorf("--work-item %q is not sha256:<16 hex>", o.WorkItem)
	case o.PRAuthor != "" && len(o.BotLogins) == 0:
		return errors.New("--pr-author needs --bot-login")
	case o.ACKGenerate != "" && o.CRDCompatJSON != nil:
		return errors.New("give --ack-generate or --crd-compat-json, not both")
	}
	o.CheckSet = cmp.Or(o.CheckSet, CheckSetAll)
	switch o.CheckSet {
	case CheckSetAll:
	case CheckSetStatic:
		// --codegen-dir and --runtime-dir are only for regeneration, which
		// a static run never does.
		if o.CodegenDir != "" || o.RuntimeDir != "" {
			return errors.New("--checks static regenerates nothing: drop --codegen-dir and --runtime-dir")
		}
		// It runs no go either, so there is nothing to sandbox.
		if len(o.BuildSandbox) > 0 {
			return errors.New("--checks static builds nothing: drop --build-sandbox")
		}
	case CheckSetExec:
		if o.ACKGenerate != "" || o.CRDCompatJSON != nil || o.SDKModelPath != "" || o.PRBody != nil {
			return errors.New("--checks exec runs only build and regen-clean: drop --ack-generate, --crd-compat-json, --sdk-model and --pr-body-file")
		}
	default:
		return fmt.Errorf("--checks %q is not one of %s", o.CheckSet, strings.Join(CheckSets, ", "))
	}
	switch {
	case o.DelegatedRef != "" && o.CheckSet != CheckSetStatic:
		return errors.New("--delegated-ref needs --checks static")
	case o.DelegatedRef != "" && !delegatedRefRE.MatchString(o.DelegatedRef):
		return fmt.Errorf("--delegated-ref %q is not one token of [A-Za-z0-9._:/@+=-]", o.DelegatedRef)
	}
	for _, s := range o.Skip {
		if !slices.Contains(CheckOrder, s) {
			return fmt.Errorf("--skip-check %q is not a check (%s)", s, strings.Join(CheckOrder, ", "))
		}
		if !inCheckSet(o.CheckSet, s) {
			return fmt.Errorf("--skip-check %q is not in --checks %s (%s)", s, o.CheckSet, strings.Join(ChecksIn(o.CheckSet), ", "))
		}
	}
	o.HeadRef = cmp.Or(o.HeadRef, "HEAD")
	if o.Run == nil {
		o.Run = ExecRunner
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.fetchModel == nil {
		o.fetchModel = fetchModelFile
	}
	for _, p := range []*string{&o.RepoDir, &o.CodegenDir, &o.RuntimeDir, &o.ACKGenerate, &o.SDKModelPath, &o.CacheDir} {
		if *p == "" {
			continue
		}
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = abs
	}
	return nil
}

// sdkModel returns the head pin's model and a label with no machine path. A
// model that is not in the cache, or a pin or name that is not a plain
// version or name (sdkVersionRE, sdkNameRE), is (nil, label, nil): the checks
// then skip, and a skipped binding check fails the verdict.
func sdkModel(o Options, pins sdkPins, gen generatorConfig) ([]byte, string, error) {
	if o.SDKModelPath != "" {
		b, err := os.ReadFile(o.SDKModelPath)
		return b, "file " + filepath.Base(o.SDKModelPath), err
	}
	model := modelName(o.Service, gen)
	pkg := filepath.Base(cmp.Or(gen.SDKNames.PackageName, o.Service))
	// The pins and names come from the PR and go into the cache path: one
	// that is not a plain version or name is a missing model, never a path.
	for _, v := range []string{pins.Core, pins.Service} {
		if v != "" && !sdkVersionRE.MatchString(v) {
			return nil, "", nil
		}
	}
	if !sdkNameRE.MatchString(model) || !sdkNameRE.MatchString(pkg) {
		return nil, "", nil
	}
	var rel, label string
	switch {
	case pins.Service != "":
		v := "v" + strings.TrimLeft(pins.Service, "v")
		rel, label = filepath.Join("models", "service", pkg, v), "service/"+pkg+"/"+v
	case pins.Core != "":
		rel, label = filepath.Join("models", pins.Core), pins.Core
	default:
		return nil, "", nil
	}
	label += " " + model + ".json"
	if o.CacheDir == "" {
		return nil, label, nil
	}
	b, err := os.ReadFile(filepath.Join(o.CacheDir, rel, "codegen", "sdk-codegen", "aws-models", model+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, label, nil
	}
	return b, label, err
}

// modelFetcher puts one SDK model file into the ack-generate cache layout
// sdkModel reads: core is aws_sdk_go_version, service (when set)
// aws_service_sdk_version.
type modelFetcher func(ctx context.Context, cacheDir, core, pkg, model, service string) error

// fetchModelFile is code-generator's own model fetch, the one regeneration
// uses: an HTTPS GET of the single model JSON at the pinned aws-sdk-go-v2
// tag, written to the cache. No module is downloaded and no SDK code runs.
func fetchModelFile(ctx context.Context, cacheDir, core, pkg, model, service string) error {
	_, err := acksdk.EnsureModel(ctx, cacheDir, core, pkg, model, service)
	return err
}

var (
	// sdkVersionRE and sdkNameRE bound the PR-controlled pin and names that
	// go into the fetch URL and the cache path.
	sdkVersionRE = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)
	sdkNameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// fetchSDKModel fetches the head pin's model into o.CacheDir when it is not
// there. Nothing to fetch (--sdk-model, no cache dir, no pin), a pin or name
// that is not a plain version or name, or a failed fetch leaves the model
// missing: the checks that need it skip (SDK_MODEL_MISSING) and, binding,
// fail the verdict. The PR controls the pins, so a bad one must fail, not
// give no verdict.
func fetchSDKModel(ctx context.Context, o Options, pins sdkPins, gen generatorConfig) {
	if o.SDKModelPath != "" || o.CacheDir == "" || (pins.Core == "" && pins.Service == "") {
		return
	}
	if b, _, err := sdkModel(o, pins, gen); err == nil && b != nil {
		return
	}
	model := modelName(o.Service, gen)
	pkg := filepath.Base(cmp.Or(gen.SDKNames.PackageName, o.Service))
	for _, v := range []string{pins.Core, pins.Service} {
		if v != "" && !sdkVersionRE.MatchString(v) {
			fmt.Fprintf(o.Log, "sdk model: pin %q is not a version; not fetched\n", v)
			return
		}
	}
	if pins.Service == "" && !strings.HasPrefix(pins.Core, "v") {
		fmt.Fprintf(o.Log, "sdk model: core pin %q has no v prefix; not fetched\n", pins.Core)
		return
	}
	if !sdkNameRE.MatchString(model) || !sdkNameRE.MatchString(pkg) {
		fmt.Fprintf(o.Log, "sdk model: name %q or package %q is not plain; not fetched\n", model, pkg)
		return
	}
	if err := o.fetchModel(ctx, o.CacheDir, pins.Core, pkg, model, pins.Service); err != nil {
		fmt.Fprintf(o.Log, "sdk model: %v\n", err)
	}
}

// runCRDCompat runs crd-compat-check in the scratch clone. Exit 1 with a
// document is a breaking result; anything else non-zero is a failure (nil).
func runCRDCompat(ctx context.Context, o Options, dir, base string) []byte {
	stdout, stderr, err := o.Run(ctx, dir, nil, o.ACKGenerate, "crd-compat-check", "--output", "json", "--base-ref", base)
	if err == nil {
		return stdout
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) && ec.ExitCode() == 1 && len(bytes.TrimSpace(stdout)) > 0 {
		return stdout
	}
	fmt.Fprintf(o.Log, "crd-compat-check: %v\n", err)
	logTail(o.Log, "ack-generate crd-compat-check", stderr)
	return nil
}

// errCRDDoc is a CRD document that must not be used for this run: a file
// that is not for its head, or CRD paths crd-compat-check must not read.
type errCRDDoc struct{ sig, file, detail string }

func (e errCRDDoc) Error() string { return e.detail }

// crdPaths are the directories crd-compat-check reads CRD files from, with
// os.ReadFile on the checkout (its default --crd-paths).
var crdPaths = []string{"config/crd/bases", "helm/crds"}

// ReasonCRDPathNotRegular: a path crd-compat-check would read, or a
// directory on the way to one, is not a regular file (or directory) in the
// head tree. A committed symlink there would make the tool read what it
// points at (a key, a token file, /dev/zero) in the job that runs it, so the
// tool does not run and crd-diff fails.
const ReasonCRDPathNotRegular = "CRD_PATH_NOT_REGULAR_FILE"

// crdPathProblem returns the first head-tree entry that crd-compat-check
// could read and that is not a regular blob (100644 or 100755): a symlink, a
// submodule, or a non-directory where a CRD directory or one of its parents
// is. It reads git objects only; "" when there is none.
func crdPathProblem(ctx context.Context, src gitRepo, head string) (string, error) {
	dirs := map[string]bool{}
	var roots []string
	for _, p := range crdPaths {
		for d := p; d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
		if r, _, _ := strings.Cut(p, "/"); !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	out, err := src.run(ctx, append([]string{"ls-tree", "-r", "-t", "-z", "--full-tree", head, "--"}, roots...)...)
	if err != nil {
		return "", err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		mode, _, _ := strings.Cut(meta, " ")
		switch {
		case dirs[p]:
			if mode != "040000" {
				return p, nil
			}
		case underCRDPath(p):
			if mode != "100644" && mode != "100755" && mode != "040000" {
				return p, nil
			}
		}
	}
	return "", nil
}

func underCRDPath(p string) bool {
	for _, d := range crdPaths {
		if strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// crdDiskProblem is crdPathProblem on the scratch checkout itself, right
// before crd-compat-check runs there: every CRD directory and its parents
// are absent or real directories, and everything under them is a directory
// or a regular file. WalkDir never follows a symlink.
func crdDiskProblem(dir string) string {
	for _, p := range crdPaths {
		parts := strings.Split(p, "/")
		present := true
		for i := range parts {
			rel := strings.Join(parts[:i+1], "/")
			fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
			if errors.Is(err, fs.ErrNotExist) {
				present = false
				break
			}
			if err != nil || !fi.IsDir() {
				return rel
			}
		}
		if !present {
			continue
		}
		bad := ""
		root := filepath.Join(dir, filepath.FromSlash(p))
		_ = filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
			rel, _ := filepath.Rel(dir, full)
			switch {
			case err != nil:
				bad = filepath.ToSlash(rel)
			case d.IsDir() || d.Type().IsRegular():
				return nil
			default:
				bad = filepath.ToSlash(rel)
			}
			return fs.SkipAll
		})
		if bad != "" {
			return bad
		}
	}
	return ""
}

// crdFileHead checks a file document's head_ref: it must resolve to a commit
// whose tree is the head tree (the verdict binds the tree).
func crdFileHead(ctx context.Context, src gitRepo, d *crdCompat, headTree string) error {
	if strings.TrimSpace(d.HeadRef) == "" {
		return errCRDDoc{sig: "CRD_COMPAT_HEAD_MISSING", detail: "the crd-compat document has no head_ref"}
	}
	if t, err := src.treeSHA(ctx, d.HeadRef); err != nil || t != headTree {
		return errCRDDoc{sig: "CRD_COMPAT_HEAD_MISMATCH", detail: "document head_ref " + d.HeadRef}
	}
	return nil
}

// crdDocProblem is the check to report when the CRD document is unusable.
func crdDocProblem(id string, d *crdCompat, err error, runFailed bool) (Check, bool) {
	var doc errCRDDoc
	switch {
	case errors.As(err, &doc):
		return newCheck(id, []Finding{{Signature: doc.sig, File: doc.file, Detail: doc.detail, Fails: true}}), true
	case runFailed:
		return newCheck(id, []Finding{{Signature: "CRD_COMPAT_RUN_FAILED", Fails: true}}), true
	case err != nil:
		return newCheck(id, []Finding{{Signature: "CRD_COMPAT_INVALID", Detail: err.Error(), Fails: true}}), true
	case d == nil:
		return skipCheck(id, "CRD_COMPAT_MISSING"), true
	}
	return Check{}, false
}

// sensitiveCRDs reads, from git, the head CRDs the document's added buckets
// name. It runs before regen-clean and build, which run other code.
func sensitiveCRDs(ctx context.Context, src gitRepo, head string, d *crdCompat) (map[string][]map[string]any, []Finding) {
	crds := map[string][]map[string]any{}
	var extra []Finding
	if d == nil {
		return crds, nil
	}
	for _, b := range addedBuckets {
		for _, ch := range d.Buckets[b] {
			if _, done := crds[ch.File]; done {
				continue
			}
			data, err := src.showIfExists(ctx, head, ch.File)
			if err == nil && data == nil {
				err = errors.New("not in the head tree")
			}
			var schemas []map[string]any
			if err == nil {
				schemas, err = crdVersionSchemas(data)
			}
			if err != nil {
				extra = append(extra, Finding{Signature: "CRD_UNREADABLE", File: ch.File, Fails: true})
			}
			crds[ch.File] = schemas
		}
	}
	return crds, extra
}

func sensitiveCheck(d *crdCompat, docErr error, runFailed bool, crds map[string][]map[string]any, extra []Finding, model []byte) Check {
	if c, bad := crdDocProblem(CheckSensitive, d, docErr, runFailed); bad {
		return c
	}
	if model == nil {
		return skipCheck(CheckSensitive, "SDK_MODEL_MISSING")
	}
	names, err := smithySensitiveNames(model)
	if err != nil {
		return newCheck(CheckSensitive, []Finding{{Signature: "SDK_MODEL_INVALID", Fails: true}})
	}
	return checkSensitive(d, crds, names, extra)
}

func sdkPinCheck(class string, base sdkPins, baseErr error, head sdkPins, headErr error) Check {
	if baseErr != nil || headErr != nil {
		return newCheck(CheckSDKPin, []Finding{{Signature: "SDK_PIN_UNREADABLE", Fails: true}})
	}
	return checkSDKPin(class, base, head)
}

// runOrder is the order checks run in; build is last (it runs PR code).
var runOrder = []string{
	CheckPathAllowlist, CheckProvenance, CheckCRDDiff, CheckCodeScan, CheckLeaks, CheckSDKPin,
	CheckRegenClean, CheckSensitive, CheckIgnore, CheckBuild,
}

// Run gathers one PR's inputs from git, runs the checks of o.CheckSet (all of
// CheckOrder by default; StaticChecks, with ExecChecks delegated, for
// CheckSetStatic) and decides. An error means no verdict. An exec run has no
// verdict: use RunExec.
func Run(ctx context.Context, o Options) (*Verdict, error) {
	if err := o.normalize(); err != nil {
		return nil, err
	}
	if o.CheckSet == CheckSetExec {
		return nil, errors.New("--checks exec writes an exec result, not a verdict (RunExec)")
	}
	r, err := runChecks(ctx, o)
	if err != nil {
		return nil, err
	}
	v := decide(o.ChangeClass, r.provenanceBinds, r.checks)
	v.Tool = r.tool
	v.Subject = r.subject
	v.Inputs = r.inputs
	v.HumanCommits = r.humans
	v.DelegatedRef = o.DelegatedRef
	return &v, nil
}

// ran is what runChecks found: the checks of the run's set (and, for a static
// run, the delegated ones) in CheckOrder.
type ran struct {
	tool            Tool
	subject         Subject
	inputs          Inputs
	humans          int
	provenanceBinds bool
	checks          []Check
}

// runChecks runs o.CheckSet's checks; o is normalized.
func runChecks(ctx context.Context, o Options) (*ran, error) {
	src := gitRepo{dir: o.RepoDir}
	head, err := src.commitSHA(ctx, o.HeadRef)
	if err != nil {
		return nil, fmt.Errorf("--head-ref: %w", err)
	}
	base, err := src.commitSHA(ctx, o.BaseRef)
	if err != nil {
		return nil, fmt.Errorf("--base-ref: %w", err)
	}
	mb, err := src.mergeBase(ctx, base, head)
	if err != nil {
		return nil, err
	}
	tree, err := src.treeSHA(ctx, head)
	if err != nil {
		return nil, err
	}
	files, err := gather(ctx, src, mb, head)
	if err != nil {
		return nil, err
	}
	commits, err := src.commits(ctx, mb, head)
	if err != nil {
		return nil, err
	}
	headCommit, err := src.commitInfo(ctx, head)
	if err != nil {
		return nil, err
	}
	provenanceBinds := o.WorkItem != "" || autopilotPR(o.PRAuthor, o.BotLogins, headCommit, o.BotEmails)

	in := Inputs{ChangeClass: o.ChangeClass, WorkItem: o.WorkItem, PRBodySHA256: PRBodyDigest(o.PRBody), IgnoreLoader: IgnoreLoader(), SkippedByFlag: slices.Clone(o.Skip)}
	if o.CodegenDir != "" {
		if in.CodegenSHA, err = (gitRepo{dir: o.CodegenDir}).commitSHA(ctx, "HEAD"); err != nil {
			return nil, fmt.Errorf("--codegen-dir: %w", err)
		}
	}
	if o.RuntimeDir != "" {
		if in.RuntimeSHA, err = (gitRepo{dir: o.RuntimeDir}).commitSHA(ctx, "HEAD"); err != nil {
			return nil, fmt.Errorf("--runtime-dir: %w", err)
		}
	}

	skip := func(id string) bool { return slices.Contains(o.Skip, id) }
	runs := func(id string) bool { return inCheckSet(o.CheckSet, id) && !skip(id) }
	var scratch gitRepo
	if o.ACKGenerate != "" || runs(CheckBuild) || (o.CodegenDir != "" && runs(CheckRegenClean)) {
		s, cleanup, err := cloneScratch(ctx, src, head)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		scratch = s
	}

	// The CRD document comes before regen-clean touches the scratch tree.
	// crd-compat-check reads the CRD files from the checkout, so it runs only
	// when every path it reads is a regular file, in the head tree and on
	// disk; otherwise crd-diff fails and no document is used.
	raw, runFailed := o.CRDCompatJSON, false
	var compatErr error
	if o.ACKGenerate != "" || raw != nil {
		bad, err := crdPathProblem(ctx, src, head)
		if err != nil {
			return nil, err
		}
		if bad != "" {
			compatErr = errCRDDoc{sig: ReasonCRDPathNotRegular, file: bad, detail: "not a regular file in the head tree"}
		}
	}
	switch {
	case o.ACKGenerate != "":
		in.CRDCompatSource = "ack-generate"
		if compatErr == nil {
			if bad := crdDiskProblem(scratch.dir); bad != "" {
				compatErr = errCRDDoc{sig: ReasonCRDPathNotRegular, file: bad, detail: "not a regular file in the checkout"}
			}
		}
		if compatErr == nil {
			raw = runCRDCompat(ctx, o, scratch.dir, mb)
			runFailed = raw == nil
		}
	case raw != nil:
		in.CRDCompatSource = "file"
	}
	var compat *crdCompat
	if raw != nil {
		in.CRDCompatSHA256 = Digest(raw)
	}
	if raw != nil && compatErr == nil {
		compat, compatErr = parseCRDCompat(raw)
		if compatErr == nil && in.CRDCompatSource == "file" {
			compatErr = crdFileHead(ctx, src, compat, tree)
		}
	}

	read := func(rev, p string) []byte {
		if err == nil {
			var b []byte
			b, err = src.showIfExists(ctx, rev, p)
			return b
		}
		return nil
	}
	baseMeta, headMeta := read(mb, metadataPath), read(head, metadataPath)
	baseMod, headMod := read(mb, "go.mod"), read(head, "go.mod")
	baseGen, headGen := read(mb, "generator.yaml"), read(head, "generator.yaml")
	if err != nil {
		return nil, err
	}
	basePins, basePinErr := readPins(baseMeta, baseMod)
	headPins, headPinErr := readPins(headMeta, headMod)
	headCfg, _ := readGeneratorConfig(headGen) // ignore-effective reports a bad file

	var docBase string
	if compat != nil {
		docBase, _ = src.commitSHA(ctx, compat.BaseRef)
	}
	crds, crdExtra := sensitiveCRDs(ctx, src, head, compat)

	// The model is read before regen-clean when it is already there
	// (--sdk-model, a warm cache); otherwise after it, since regeneration
	// fills ack-generate's cache. Either way before build. A static run,
	// which never regenerates, fetches the one model file into the cache
	// first, as regeneration would.
	var model []byte
	fetched := false
	loadModel := func() error {
		if model != nil {
			return nil
		}
		if o.CheckSet == CheckSetStatic && !fetched {
			fetched = true
			fetchSDKModel(ctx, o, headPins, headCfg)
		}
		var err error
		model, in.SDKModel, err = sdkModel(o, headPins, headCfg)
		if model != nil {
			in.SDKModelSHA256 = Digest(model)
		}
		return err
	}
	if o.CheckSet != CheckSetExec {
		if err := loadModel(); err != nil {
			return nil, err
		}
	}

	// Checks run in runOrder: everything that only reads inputs first, then
	// regen-clean (trusted tools), then the model-based checks, and build last,
	// because go test runs PR code. The verdict lists them in CheckOrder.
	results := map[string]Check{}
	humans := 0
	for _, id := range runOrder {
		if !inCheckSet(o.CheckSet, id) {
			if o.CheckSet == CheckSetStatic {
				results[id] = DelegatedCheck(id)
			}
			continue
		}
		if skip(id) {
			results[id] = skipCheck(id, "SKIPPED_BY_FLAG")
			continue
		}
		var c Check
		switch id {
		case CheckPathAllowlist:
			c = checkPathAllowlist(o.ChangeClass, files)
			if o.ChangeClass == ClassNewResource {
				c = withNewResourceTests(c, files)
			}
		case CheckProvenance:
			c, humans = checkProvenance(commits, o.BotEmails, o.WorkItem, o.ChangeClass)
		case CheckRegenClean:
			c = checkRegen(ctx, scratch, head, regenOptions{
				Service: o.Service, CodegenDir: o.CodegenDir, RuntimeDir: o.RuntimeDir, CacheDir: o.CacheDir, Run: o.Run, Log: o.Log,
			})
		case CheckBuild:
			// regen-clean resets the clone; never build anything but head.
			if err := scratchAtHead(ctx, scratch, head); err != nil {
				return nil, fmt.Errorf("build: %w", err)
			}
			c = checkBuild(ctx, o.ChangeClass, scratch, o.Run, o.Log, o.BuildSandbox)
		case CheckCRDDiff:
			if p, bad := crdDocProblem(id, compat, compatErr, runFailed); bad {
				c = p
			} else {
				c = checkCRDDiff(o.ChangeClass, compat, docBase, mb)
			}
		case CheckSensitive:
			if err := loadModel(); err != nil {
				return nil, err
			}
			c = sensitiveCheck(compat, compatErr, runFailed, crds, crdExtra, model)
		case CheckCodeScan:
			c = checkCodeScan(o.ChangeClass, files)
		case CheckLeaks:
			c = checkLeaks(files, commits, o.PRBody)
		case CheckSDKPin:
			c = sdkPinCheck(o.ChangeClass, basePins, basePinErr, headPins, headPinErr)
		case CheckIgnore:
			if err := loadModel(); err != nil {
				return nil, err
			}
			c = ignoreCheck(baseGen, headGen, model, modelName(o.Service, headCfg))
		}
		results[id] = c
	}
	checks := make([]Check, 0, len(CheckOrder))
	for _, id := range CheckOrder {
		if c, ok := results[id]; ok {
			checks = append(checks, c)
		}
	}
	// Tools killed by the deadline look like failing checks; a run that ran
	// out of time has no verdict.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("dod did not finish: %w", err)
	}
	return &ran{
		tool:    Tool{Name: ToolName, Revision: cmp.Or(o.ToolRevision, "unknown")},
		subject: Subject{Repo: o.Repo, Service: o.Service, BaseSHA: mb, HeadSHA: head, HeadTree: tree},
		inputs:  in, humans: humans, provenanceBinds: provenanceBinds, checks: checks,
	}, nil
}

// WriteText is the human-readable form of a verdict.
func WriteText(w io.Writer, v *Verdict, digest string) error {
	var b strings.Builder
	for _, c := range v.Checks {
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
	fmt.Fprintf(&b, "verdict %s reclassify_to=%q labels=%s human_commits=%d not_covered=%s check_set=%s delegated=%s\n",
		v.Verdict, v.ReclassifyTo, strings.Join(v.Labels, ","), v.HumanCommits, strings.Join(v.NotCovered, ","),
		v.CheckSet, strings.Join(v.Delegated, ","))
	if len(v.Delegated) > 0 {
		fmt.Fprintf(&b, "delegated %s: not run here and not covered by this verdict; they must pass in their own job (delegated_ref=%q)\n",
			strings.Join(v.Delegated, ","), v.DelegatedRef)
	}
	fmt.Fprintf(&b, "%s: %s\n", TrailerKey, digest)
	_, err := io.WriteString(w, b.String())
	return err
}

// BuildRevision is the binary's VCS revision, recorded in every verdict (and
// never used to decide it). It is the build's vcs.revision stamp; a binary
// built without one (go build from a git worktree, go test) falls back to the
// HEAD of the tools checkout it was compiled from, if that is still on disk;
// otherwise "unknown".
func BuildRevision() string {
	var settings []debug.BuildSetting
	if info, ok := debug.ReadBuildInfo(); ok {
		settings = info.Settings
	}
	src := ""
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		src = filepath.Dir(file)
	}
	return revisionFrom(settings, src)
}

func revisionFrom(settings []debug.BuildSetting, srcDir string) string {
	rev, dirty := "", false
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" && srcDir != "" {
		g := gitRepo{dir: srcDir}
		ctx := context.Background()
		if sha, err := g.commitSHA(ctx, "HEAD"); err == nil {
			rev = sha
			out, err := g.run(ctx, "status", "--porcelain", "--untracked-files=no")
			dirty = err != nil || len(bytes.TrimSpace(out)) > 0
		}
	}
	if rev == "" {
		return "unknown"
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
}
