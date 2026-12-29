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

package leaksweeper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ProwJob is the part of a ProwJob the guard reads.
type ProwJob struct {
	Name        string
	State       string
	Annotations map[string]string
}

// JobLister returns the ProwJobs that exist, running or not.
type JobLister interface {
	Jobs(ctx context.Context) ([]ProwJob, error)
}

// agentWorkflowPrefix is the job name prefix of agent workflow ProwJobs.
const agentWorkflowPrefix = "agent-workflow-"

// agentWorkflows are the workflows that can leave resources in test accounts.
// The guard covers all of them whatever their e2e setting is.
var agentWorkflows = []string{"add-resource", "add-field", "fix-bug", "address-feedback"}

// commandArgsAnnotation holds the workflow's CLI arguments as `k=v,k=v`.
const commandArgsAnnotation = "workflow-agent/command-args"

// GuardSnapshot is the set of active jobs at one moment.
type GuardSnapshot struct {
	active          []ProwJob
	agentE2EAccount string
}

// Guard decides whether an account may be swept right now.
type Guard struct {
	Lister JobLister
	// AgentE2EAccount is the account agent workflow e2e runs use. Empty when it
	// could not be read; then any active agent workflow blocks every account.
	AgentE2EAccount string
}

// NewSnapshot reads the active jobs. It fails closed: if the job list cannot be
// read, the caller must not sweep.
func (g Guard) NewSnapshot(ctx context.Context) (*GuardSnapshot, error) {
	jobs, err := g.Lister.Jobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to read the Prow job list, so no account is safe to sweep: %w", err)
	}
	s := &GuardSnapshot{agentE2EAccount: g.AgentE2EAccount}
	for _, j := range jobs {
		if j.State == "triggered" || j.State == "pending" {
			s.active = append(s.active, j)
		}
	}
	return s, nil
}

// GuardDecision is the result of checking one account.
type GuardDecision struct {
	Skip   bool
	Reason string
}

// Check applies the four rules to an account.
func (s *GuardSnapshot) Check(acct Account) GuardDecision {
	for _, j := range s.active {
		for _, svc := range acct.Services {
			// Rule 1: a job of the service's own e2e or soak tests.
			switch j.Name {
			case svc + "-kind-e2e", svc + "-chainsaw-e2e", svc + "-soak-on-release":
				return GuardDecision{true, fmt.Sprintf("job %s is %s", j.Name, j.State)}
			}
		}
		if !isAgentWorkflow(j.Name) {
			continue
		}
		// Rule 2: any agent workflow uses the shared agent e2e account. When that
		// account is unknown, every account is blocked.
		if s.agentE2EAccount == "" || s.agentE2EAccount == acct.ID {
			return GuardDecision{true, fmt.Sprintf("agent workflow job %s is %s and may use this account", j.Name, j.State)}
		}
		// Rule 3: an agent workflow for one of this account's services.
		args := parseCommandArgs(j.Annotations[commandArgsAnnotation])
		for _, svc := range acct.Services {
			if args["service"] == svc {
				return GuardDecision{true, fmt.Sprintf("agent workflow job %s for service %s is %s", j.Name, svc, j.State)}
			}
		}
	}
	return GuardDecision{}
}

func isAgentWorkflow(name string) bool {
	for _, w := range agentWorkflows {
		if name == agentWorkflowPrefix+w {
			return true
		}
	}
	return false
}

func parseCommandArgs(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// DeckJobLister reads jobs from Deck's /prowjobs.js endpoint.
type DeckJobLister struct {
	BaseURL string
	Client  *http.Client
}

// Jobs implements JobLister.
func (d DeckJobLister) Jobs(ctx context.Context) ([]ProwJob, error) {
	u, err := url.Parse(strings.TrimRight(d.BaseURL, "/") + "/prowjobs.js")
	if err != nil {
		return nil, err
	}
	// Annotations are needed for rule 3; the pod spec and decoration config are not.
	u.RawQuery = url.Values{"omit": {"pod_spec,decoration_config,labels"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %s", u.Path, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, err
	}
	return parseProwJobs(body)
}

func parseProwJobs(body []byte) ([]ProwJob, error) {
	var doc struct {
		Items []struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Job string `json:"job"`
			} `json:"spec"`
			Status struct {
				State string `json:"state"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("unable to parse the job list: %w", err)
	}
	if doc.Items == nil {
		// An empty list is `{"items":[]}`. A missing key is a different document.
		return nil, fmt.Errorf("the job list has no items key")
	}
	out := make([]ProwJob, 0, len(doc.Items))
	for _, it := range doc.Items {
		out = append(out, ProwJob{Name: it.Spec.Job, State: it.Status.State, Annotations: it.Metadata.Annotations})
	}
	return out, nil
}
