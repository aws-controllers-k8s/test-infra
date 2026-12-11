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

package sdkbump

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
)

// gitOps runs git in one repository through a dod.Runner, so tests can see
// (and the push guard can be checked on) every command. pushToken goes to git
// push alone. With lock set, every command first checks that no build step
// changed the repository's git config.
type gitOps struct {
	dir       string
	run       dod.Runner
	pushToken string
	lock      *gitLock
}

// gitEnv never lets git prompt or read the system or global config (a build
// step can write ~/.gitconfig). No askpass helper or credential is
// inherited: the environment is scrubbed (ScrubEnv).
var gitEnv = []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

// gitConfig is set on every command: no hooks and no fsmonitor, whatever a
// build step put in the repository.
var gitConfig = [][2]string{{"core.hooksPath", "/dev/null"}, {"core.fsmonitor", "false"}}

// configEnv sets git config through GIT_CONFIG_COUNT, which outranks every
// config file and, unlike -c, does not show in a process listing.
func configEnv(kv ...[2]string) []string {
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(kv))}
	for i, c := range kv {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c[1]))
	}
	return env
}

// pushAuth is the push's own credential: an Authorization header for
// github.com, with every credential helper cleared.
func pushAuth(token string) [][2]string {
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return [][2]string{{"credential.helper", ""}, {"http.https://github.com/.extraheader", "Authorization: Basic " + basic}}
}

// errCheckoutTampered: the controller checkout's .git or its config changed
// after the run locked it, so a build step may have changed what git runs.
var errCheckoutTampered = errors.New("the controller checkout's git directory or config changed during the run")

// gitLock is the controller checkout's .git directory and config as the run
// found them, before any build step ran. Hooks and fsmonitor are off on
// every command (gitConfig); the config is where anything else that git
// would run (url.insteadOf, filters, credential helpers, includes) is set.
type gitLock struct {
	gitDir string
	info   os.FileInfo
	config []byte
}

func lockGit(dir string) (*gitLock, error) {
	l := &gitLock{gitDir: filepath.Join(dir, ".git")}
	info, err := os.Lstat(l.gitDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", l.gitDir)
	}
	l.info = info
	if l.config, err = os.ReadFile(filepath.Join(l.gitDir, "config")); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *gitLock) verify() error {
	info, err := os.Lstat(l.gitDir)
	if err != nil || !info.IsDir() || !os.SameFile(l.info, info) {
		return errCheckoutTampered
	}
	config, err := os.ReadFile(filepath.Join(l.gitDir, "config"))
	if err != nil || !bytes.Equal(config, l.config) {
		return errCheckoutTampered
	}
	return nil
}

const stderrTail = 2 << 10

func (g gitOps) raw(ctx context.Context, env []string, args ...string) ([]byte, error) {
	return g.rawConfig(ctx, env, nil, args...)
}

// rawConfig is raw with cfg set on top of gitConfig.
func (g gitOps) rawConfig(ctx context.Context, env []string, cfg [][2]string, args ...string) ([]byte, error) {
	if g.lock != nil {
		if err := g.lock.verify(); err != nil {
			return nil, err
		}
	}
	full := append(append([]string{}, gitEnv...), configEnv(append(append([][2]string{}, gitConfig...), cfg...)...)...)
	out, stderr, err := g.run(ctx, g.dir, append(full, env...), "git", args...)
	if err != nil {
		if len(stderr) > stderrTail {
			stderr = stderr[len(stderr)-stderrTail:]
		}
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(stderr))
	}
	return out, nil
}

func (g gitOps) git(ctx context.Context, args ...string) (string, error) {
	out, err := g.raw(ctx, nil, args...)
	return strings.TrimSpace(string(out)), err
}

func (g gitOps) revParse(ctx context.Context, rev string) (string, error) {
	return g.git(ctx, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
}

func (g gitOps) show(ctx context.Context, rev, path string) ([]byte, error) {
	return g.raw(ctx, nil, "show", rev+":"+path)
}

// showIfExists is show, with nil for a path that is not in rev.
func (g gitOps) showIfExists(ctx context.Context, rev, path string) ([]byte, error) {
	if _, err := g.raw(ctx, nil, "cat-file", "-e", rev+":"+path); err != nil {
		return nil, nil
	}
	return g.show(ctx, rev, path)
}

func (g gitOps) dirty(ctx context.Context) (bool, error) {
	s, err := g.git(ctx, "status", "--porcelain=v1", "--untracked-files=all")
	return s != "", err
}

func (g gitOps) checkout(ctx context.Context, rev string) error {
	_, err := g.git(ctx, "checkout", "--quiet", "--force", "--detach", rev)
	return err
}

// commitBump commits the whole working tree on top of base as the bot, dated
// with base's committer date, so the same tree always gives the same commit.
func (g gitOps) commitBump(ctx context.Context, base, msg, name, email string) (string, error) {
	date, err := g.git(ctx, "show", "-s", "--format=%cI", base)
	if err != nil {
		return "", err
	}
	if _, err := g.git(ctx, "add", "--all"); err != nil {
		return "", err
	}
	env := []string{
		"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email, "GIT_COMMITTER_DATE=" + date,
	}
	if _, err := g.raw(ctx, env, "-c", "commit.gpgsign=false", "commit", "--quiet", "--no-verify", "-m", msg); err != nil {
		return "", err
	}
	return g.revParse(ctx, "HEAD")
}

// remoteBranch fetches the service's bump branch from remote into a private
// ref and returns its head, or exists=false when the branch is not there.
func (g gitOps) remoteBranch(ctx context.Context, remote, service string) (string, bool, error) {
	ref := BranchRef(service)
	out, err := g.git(ctx, "ls-remote", "--heads", remote, ref)
	if err != nil {
		return "", false, err
	}
	if out == "" {
		return "", false, nil
	}
	if _, err := g.git(ctx, "fetch", "--quiet", "--no-tags", remote, "+"+ref+":refs/autopilot/remote-sdk-bump"); err != nil {
		return "", false, err
	}
	head, err := g.revParse(ctx, "refs/autopilot/remote-sdk-bump")
	return head, err == nil, err
}

// foreignCommits lists the commits on head since its merge base with base
// that the bot did not both author and commit.
func (g gitOps) foreignCommits(ctx context.Context, base, head, botEmail string) ([]string, error) {
	mb, err := g.git(ctx, "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	out, err := g.git(ctx, "log", "--format=%H%x09%ae%x09%ce", mb+".."+head)
	if err != nil {
		return nil, err
	}
	var foreign []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}
		if !strings.EqualFold(f[1], botEmail) || !strings.EqualFold(f[2], botEmail) {
			foreign = append(foreign, f[0])
		}
	}
	return foreign, nil
}

// versionGoPath is the generated file where ack-generate stamps its build
// date as well (ACKGenerateBuildDate).
const versionGoPath = "pkg/version/version.go"

var volatileLine = regexp.MustCompile(`^[+-]\s*(build_date:|ACKGenerateBuildDate\s*=)`)

// sameBump reports whether remote is one commit on base whose tree differs
// from cand only in the build date lines ack-generate stamps with the clock on
// every run: build_date: in the generation metadata and ACKGenerateBuildDate in
// pkg/version/version.go.
func (g gitOps) sameBump(ctx context.Context, base, remote, cand, metadataPath string) (bool, error) {
	parents, err := g.git(ctx, "rev-list", "--parents", "-n", "1", remote)
	if err != nil {
		return false, err
	}
	if f := strings.Fields(parents); len(f) != 2 || f[1] != base {
		return false, nil
	}
	names, err := g.git(ctx, "diff", "--name-only", remote, cand)
	if err != nil {
		return false, err
	}
	if names == "" {
		return true, nil
	}
	files := strings.Split(names, "\n")
	for _, f := range files {
		if f != metadataPath && f != versionGoPath {
			return false, nil
		}
	}
	diff, err := g.git(ctx, append([]string{"diff", "-U0", "--no-ext-diff", remote, cand, "--"}, files...)...)
	if err != nil {
		return false, err
	}
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") {
			continue
		}
		if (strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-")) && !volatileLine.MatchString(l) {
			return false, nil
		}
	}
	return true, nil
}

// worktree checks rev of repo out in a new temporary directory and returns a
// function that removes it again.
func worktree(ctx context.Context, run dod.Runner, repo, rev string) (string, func(), error) {
	g := gitOps{dir: repo, run: run}
	if _, err := g.revParse(ctx, rev); err != nil {
		return "", nil, fmt.Errorf("%s has no revision %q: %w", repo, rev, err)
	}
	dir, err := os.MkdirTemp("", "sdk-bump-worktree-")
	if err != nil {
		return "", nil, err
	}
	if _, err := g.git(ctx, "worktree", "add", "--quiet", "--force", "--detach", dir, rev); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	done := func() {
		_, _ = g.git(context.Background(), "worktree", "remove", "--force", dir)
		os.RemoveAll(dir)
	}
	return dir, done, nil
}

// push moves the service's bump branch on remote to sha, only if it is still
// at old ("" = must not exist). The refspec comes from pushRefspec alone.
func (g gitOps) push(ctx context.Context, remote, service, sha, old string) error {
	spec, err := pushRefspec(service, sha)
	if err != nil {
		return err
	}
	if old != "" && !shaRE.MatchString(old) {
		return errors.New("push: the lease must be a commit SHA or empty")
	}
	var cfg [][2]string
	if g.pushToken != "" {
		cfg = pushAuth(g.pushToken)
	}
	_, err = g.rawConfig(ctx, nil, cfg, "push", "--quiet", "--no-verify", "--porcelain",
		"--force-with-lease="+BranchRef(service)+":"+old, remote, spec)
	return err
}
