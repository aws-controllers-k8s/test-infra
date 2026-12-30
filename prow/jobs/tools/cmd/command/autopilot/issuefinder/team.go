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

package issuefinder

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadTeam returns the members of alias in the OWNERS_ALIASES file at path, in
// lower case. It reads a file rather than the org team of the same people
// because GitHub shows a team only to members of its org, and the account
// these jobs run as is not one. A missing or empty alias is an error: it would
// otherwise silently ignore every maintainer's command.
func LoadTeam(path, alias string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the owners aliases: %w", err)
	}
	var f struct {
		Aliases map[string][]string `yaml:"aliases"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	out := map[string]bool{}
	for _, l := range f.Aliases[alias] {
		if l = strings.TrimSpace(l); l != "" {
			out[strings.ToLower(l)] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: alias %q is missing or has no members", path, alias)
	}
	return out, nil
}

// inTeam reports whether login may give /autopilot commands. GitHub logins are
// case-insensitive, and the aliases file is written by hand. An empty login (a
// deleted account, say) is nobody's.
func (c Config) inTeam(login string) bool {
	return login != "" && c.Team[strings.ToLower(login)]
}
