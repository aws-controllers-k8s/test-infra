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
	"os"
	"strings"
)

// childEnvNames and childEnvPrefixes are the parts of the job's environment
// the commands this workflow starts may see. go get, make build-controller,
// ack-generate and dod's go test run code this job does not control (the
// controller, its modules, the generator's scripts), so no token or other
// secret reaches them. Only git push gets the token (Options.PushToken).
var (
	childEnvNames = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true, "TERM": true,
		"TZ": true, "LANG": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CC": true, "CXX": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "http_proxy": true, "https_proxy": true, "no_proxy": true,
		"GOPATH": true, "GOROOT": true, "GOBIN": true, "GOCACHE": true, "GOMODCACHE": true, "GOTMPDIR": true, "GOENV": true,
		"GOFLAGS": true, "GOPROXY": true, "GONOPROXY": true, "GOPRIVATE": true, "GONOSUMDB": true, "GOSUMDB": true,
		"GOINSECURE": true, "GOTOOLCHAIN": true, "GOOS": true, "GOARCH": true, "GOAMD64": true, "GOARM64": true,
		"GODEBUG": true, "GOEXPERIMENT": true, "GOMAXPROCS": true, "GOGC": true, "GOMEMLIMIT": true, "GOWORK": true,
		"GOTELEMETRY": true,
	}
	childEnvPrefixes = []string{"LC_", "CGO_", "XDG_"}
)

// defaultGoProxy has no "direct": a module the proxy does not serve fails
// instead of falling back to a VCS fetch.
const defaultGoProxy = "https://proxy.golang.org"

// ChildEnv keeps the allowed entries of environ, in order.
func ChildEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		allowed := childEnvNames[k]
		for _, p := range childEnvPrefixes {
			allowed = allowed || strings.HasPrefix(k, p)
		}
		if allowed {
			out = append(out, kv)
		}
	}
	return out
}

// ScrubEnv replaces the process environment with ChildEnv of it (and
// GOPROXY=defaultGoProxy when unset), so every child inherits only that:
// dod's runners add to os.Environ(). It returns the environment it replaced.
func ScrubEnv() []string {
	old := os.Environ()
	os.Clearenv()
	for _, kv := range ChildEnv(old) {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
	}
	if os.Getenv("GOPROXY") == "" {
		_ = os.Setenv("GOPROXY", defaultGoProxy)
	}
	return old
}
