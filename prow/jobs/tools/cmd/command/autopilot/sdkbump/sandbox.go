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
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
)

// SandboxGID is the build sandbox's uid and gid
// (scripts/autopilot-dod-sandbox.sh).
const SandboxGID = 65532

// errSandbox: a step could not be sandboxed (the directories could not be
// opened to it, or the sandbox script refused with exit 125). It is the
// pod's environment, never the change: REGEN_ENV_FAILED, backed off.
var errSandbox = errors.New("build sandbox unavailable")

// sandboxFailed reports whether err is a step the sandbox could not run.
func sandboxFailed(o Options, err error) bool {
	var ec interface{ ExitCode() int }
	return errors.Is(err, errSandbox) || (len(o.BuildSandbox) > 0 && errors.As(err, &ec) && ec.ExitCode() == 125)
}

// sandboxDirs are what one sandboxed step may read and write. Write gives the
// sandbox group write on everything below a directory except the directory
// itself and its .git (git keeps running as root: a sandbox that could
// replace .git could make root's git run its config). WriteTop also gives it
// the directory itself (a bin/ or cache directory no git uses).
type sandboxDirs struct {
	Read, Write, WriteTop []string
}

// sandbox runs build steps as the build sandbox: every command but git
// goes through o.BuildSandbox as `<sandbox> env <env...> <name> <args...>`
// (the sandbox starts it with a clean environment, so env goes on its
// command line; none of it is a secret), and before each one the root
// process opens the directories the step needs to the sandbox uid
// (prepare). The token stays with the root process: the script keeps it in a
// root-only file, and ChildEnv keeps it out of every child's environment.
// With no BuildSandbox it is o.Run.
type sandbox struct {
	o    Options
	dirs func(dir string, env []string) sandboxDirs
}

func (s sandbox) run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	p := s.o.BuildSandbox
	if len(p) == 0 || name == "git" || name == p[0] {
		// git runs as root on root-owned repos; dod's build check already
		// prefixes its go steps with the sandbox itself.
		return s.o.Run(ctx, dir, env, name, args...)
	}
	if err := s.o.prepare(s.dirs(dir, env)); err != nil {
		return nil, []byte("sandbox: " + err.Error()), fmt.Errorf("%w: %v", errSandbox, err)
	}
	full := append(append([]string{}, p[1:]...), "env")
	// The sandbox uid reads root-owned repos (crd-compat-check's git show,
	// Go's VCS stamp): only read-only commands, on clones this run made.
	full = append(full, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*")
	full = append(append(append(full, env...), name), args...)
	return s.o.Run(ctx, dir, nil, p[0], full...)
}

// prepare opens d to the sandbox uid; Options.prepareDirs replaces it in
// tests, which do not run as root.
func (o Options) prepare(d sandboxDirs) error {
	if o.prepareDirs != nil {
		return o.prepareDirs(d)
	}
	return prepareDirs(d)
}

// prepareDirs makes d.Read readable (go+rX), d.Write and d.WriteTop
// writable by SandboxGID's group as described on sandboxDirs, and every
// parent of them traversable (o+x), as autopilot-dod-sandbox.sh does for
// its working directory. It runs only between sandboxed steps, when the
// sandbox script has killed every process of the sandbox uid, and follows
// no symlink.
func prepareDirs(d sandboxDirs) error {
	all := append(append(append([]string{}, d.Read...), d.Write...), d.WriteTop...)
	for _, root := range all {
		if err := openParents(root); err != nil {
			return err
		}
	}
	for _, root := range d.Read {
		if err := walk(root, false, false); err != nil {
			return err
		}
	}
	for _, root := range d.Write {
		if err := walk(root, true, false); err != nil {
			return err
		}
	}
	for _, root := range d.WriteTop {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return err
		}
		if err := walk(root, true, true); err != nil {
			return err
		}
	}
	return nil
}

func openParents(p string) error {
	for d := filepath.Dir(filepath.Clean(p)); d != "/" && d != "."; d = filepath.Dir(d) {
		info, err := os.Lstat(d)
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o001 != 0 {
			continue
		}
		if err := os.Chmod(d, info.Mode().Perm()|0o001); err != nil {
			return err
		}
	}
	return nil
}

func walk(root string, write, top bool) error {
	return filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if e.IsDir() && e.Name() == ".git" {
			return fs.SkipDir
		}
		if e.Type()&fs.ModeType != 0 && !e.IsDir() {
			return nil // a device, pipe or socket
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() | 0o044
		if e.IsDir() || info.Mode().Perm()&0o100 != 0 {
			mode |= 0o011
		}
		if write && (top || p != root) {
			if err := os.Lchown(p, -1, SandboxGID); err != nil {
				return err
			}
			mode |= 0o060
			if e.IsDir() {
				mode |= 0o010
			}
		}
		return os.Chmod(p, mode)
	})
}

// envValue is the value of name in env, or "".
func envValue(env []string, name string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

// regenDirs are what sdk-bump's own steps need (regenerate, crd-compat-check):
// the controller checkout written in place, code-generator's bin/ and the
// cache, the code-generator and runtime worktrees read.
func (o Options) regenDirs(codegen, runtime string) func(string, []string) sandboxDirs {
	return func(string, []string) sandboxDirs {
		d := sandboxDirs{Write: []string{o.ControllerDir}}
		if codegen != "" {
			d.Read = append(d.Read, codegen)
			d.WriteTop = append(d.WriteTop, filepath.Join(codegen, "bin"))
		}
		if runtime != "" {
			d.Read = append(d.Read, runtime)
		}
		if o.CacheDir != "" {
			d.WriteTop = append(d.WriteTop, o.CacheDir)
		}
		return d
	}
}

// gateDirs are what the in-process dod gate's non-git steps need: its
// scratch clone (regen-clean's SERVICE_CONTROLLER_SOURCE_PATH, or the step's
// directory) written in place, besides regenDirs.
func (o Options) gateDirs(codegen, runtime string) func(string, []string) sandboxDirs {
	return func(dir string, env []string) sandboxDirs {
		d := o.regenDirs(codegen, runtime)(dir, env)
		d.Write = []string{dir}
		if scratch := envValue(env, "SERVICE_CONTROLLER_SOURCE_PATH"); scratch != "" {
			d.Write = []string{scratch}
		}
		return d
	}
}

var _ dod.Runner = sandbox{}.run
