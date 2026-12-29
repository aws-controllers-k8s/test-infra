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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeJobs struct {
	jobs []ProwJob
	err  error
}

func (f fakeJobs) Jobs(context.Context) ([]ProwJob, error) { return f.jobs, f.err }

const prowJobsFixture = `{"items":[
 {"metadata":{"annotations":{"workflow-agent/command-args":"service=s3,resource=Bucket"}},
  "spec":{"job":"agent-workflow-add-resource"},"status":{"state":"pending"}},
 {"metadata":{},"spec":{"job":"ec2-kind-e2e"},"status":{"state":"triggered"}},
 {"metadata":{},"spec":{"job":"rds-kind-e2e"},"status":{"state":"success"}}
]}`

func TestParseProwJobsFixture(t *testing.T) {
	jobs, err := parseProwJobs([]byte(prowJobsFixture))
	require.NoError(t, err)
	require.Len(t, jobs, 3)
	assert.Equal(t, "agent-workflow-add-resource", jobs[0].Name)
	assert.Equal(t, "pending", jobs[0].State)
	assert.Equal(t, "service=s3,resource=Bucket", jobs[0].Annotations[commandArgsAnnotation])

	_, err = parseProwJobs([]byte(`{}`))
	assert.Error(t, err, "a document without items is not an empty list")
	_, err = parseProwJobs([]byte(`<html>`))
	assert.Error(t, err)
}

func TestGuardRules(t *testing.T) {
	s3 := Account{ID: "111111111111", Services: []string{"s3"}}
	ec2 := Account{ID: "222222222222", Services: []string{"ec2"}}
	shared := Account{ID: "333333333333", Services: []string{"autoscaling", "elasticache"}}
	agent := Account{ID: "444444444444", Services: []string{"sqs"}}
	job := func(name, state, args string) ProwJob {
		return ProwJob{Name: name, State: state, Annotations: map[string]string{commandArgsAnnotation: args}}
	}
	tests := []struct {
		name        string
		jobs        []ProwJob
		agentAcct   string
		acct        Account
		wantSkip    bool
		wantContain string
	}{
		{"no jobs", nil, "444444444444", s3, false, ""},
		{"rule 1 kind e2e", []ProwJob{job("s3-kind-e2e", "pending", "")}, "444444444444", s3, true, "s3-kind-e2e"},
		{"rule 1 chainsaw e2e", []ProwJob{job("s3-chainsaw-e2e", "triggered", "")}, "444444444444", s3, true, "s3-chainsaw-e2e"},
		{"rule 1 soak", []ProwJob{job("s3-soak-on-release", "pending", "")}, "444444444444", s3, true, "soak"},
		{"rule 1 other service does not block", []ProwJob{job("s3-kind-e2e", "pending", "")}, "444444444444", ec2, false, ""},
		{"rule 1 any service of a shared account blocks it", []ProwJob{job("elasticache-kind-e2e", "pending", "")}, "444444444444", shared, true, "elasticache"},
		{"finished jobs do not block", []ProwJob{job("s3-kind-e2e", "success", ""), job("s3-kind-e2e", "failure", "")}, "444444444444", s3, false, ""},
		{"aborted jobs do not block", []ProwJob{job("s3-kind-e2e", "aborted", "")}, "444444444444", s3, false, ""},
		{"rule 2 agent workflow blocks the agent account", []ProwJob{job("agent-workflow-fix-bug", "pending", "service=ec2")}, "444444444444", agent, true, "may use this account"},
		{"rule 2 covers fix-bug", []ProwJob{job("agent-workflow-fix-bug", "triggered", "")}, "444444444444", agent, true, "fix-bug"},
		{"rule 2 covers add-field", []ProwJob{job("agent-workflow-add-field", "pending", "")}, "444444444444", agent, true, "add-field"},
		{"rule 2 covers address-feedback", []ProwJob{job("agent-workflow-address-feedback", "pending", "")}, "444444444444", agent, true, "address-feedback"},
		{"rule 2 covers add-resource", []ProwJob{job("agent-workflow-add-resource", "pending", "")}, "444444444444", agent, true, "add-resource"},
		{"rule 2 does not block other accounts", []ProwJob{job("agent-workflow-add-resource", "pending", "service=ec2")}, "444444444444", s3, false, ""},
		{"rule 3 service arg blocks that service's account", []ProwJob{job("agent-workflow-add-resource", "pending", "resource=X,service=ec2")}, "444444444444", ec2, true, "for service ec2"},
		{"rule 3 service arg of a shared account", []ProwJob{job("agent-workflow-fix-bug", "pending", "service=autoscaling")}, "444444444444", shared, true, "autoscaling"},
		{"unknown agent account blocks every account", []ProwJob{job("agent-workflow-add-field", "pending", "service=ec2")}, "", s3, true, "may use this account"},
		{"non-agent job with service arg is ignored", []ProwJob{job("something-else", "pending", "service=s3")}, "444444444444", s3, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap, err := Guard{Lister: fakeJobs{jobs: tt.jobs}, AgentE2EAccount: tt.agentAcct}.NewSnapshot(context.Background())
			require.NoError(t, err)
			d := snap.Check(tt.acct)
			assert.Equal(t, tt.wantSkip, d.Skip, d.Reason)
			assert.Contains(t, d.Reason, tt.wantContain)
		})
	}
}

func TestGuardFailsClosed(t *testing.T) {
	_, err := Guard{Lister: fakeJobs{err: errors.New("connection refused")}}.NewSnapshot(context.Background())
	assert.ErrorContains(t, err, "no account is safe to sweep")
}

func TestDeckJobLister(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		_, _ = w.Write([]byte(prowJobsFixture))
	}))
	defer srv.Close()
	jobs, err := DeckJobLister{BaseURL: srv.URL + "/"}.Jobs(context.Background())
	require.NoError(t, err)
	assert.Len(t, jobs, 3)
	assert.Equal(t, "/prowjobs.js", gotPath)
	assert.NotContains(t, gotQuery, "annotations", "annotations are needed by rule 3")

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer bad.Close()
	_, err = DeckJobLister{BaseURL: bad.URL}.Jobs(context.Background())
	assert.ErrorContains(t, err, "403")
}
