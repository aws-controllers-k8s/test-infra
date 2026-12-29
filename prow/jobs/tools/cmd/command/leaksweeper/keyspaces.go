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
	"fmt"
	"strings"
	"time"
)

// keyspacesService is the ACK service whose account gets the cleanup step.
// aws-nuke v3.69.1 has no Keyspaces resource type.
const keyspacesService = "keyspaces"

// KeyspacesAPI is the part of Amazon Keyspaces the cleanup needs.
type KeyspacesAPI interface {
	ListKeyspaces(ctx context.Context, c Creds, region string) ([]string, error)
	ListTables(ctx context.Context, c Creds, region, keyspace string) ([]string, error)
	DeleteTable(ctx context.Context, c Creds, region, keyspace, table string) error
	DeleteKeyspace(ctx context.Context, c Creds, region, keyspace string) error
}

// KeyspacesResult reports what the step found and removed.
type KeyspacesResult struct {
	// Found are the non-system keyspaces.
	Found   []string
	Removed int
}

const (
	keyspacesPollInterval = 10 * time.Second
	keyspacesPollAttempts = 30
)

// CleanKeyspaces deletes every non-system keyspace and its tables. With apply
// false it only lists. sleep is time.Sleep in production.
func CleanKeyspaces(ctx context.Context, api KeyspacesAPI, c Creds, region string, apply bool, sleep func(time.Duration)) (KeyspacesResult, error) {
	var res KeyspacesResult
	all, err := api.ListKeyspaces(ctx, c, region)
	if err != nil {
		return res, err
	}
	for _, ks := range all {
		// system, system_schema, system_multiregion_info and similar are AWS's.
		if !strings.HasPrefix(ks, "system") {
			res.Found = append(res.Found, ks)
		}
	}
	if !apply {
		return res, nil
	}
	for _, ks := range res.Found {
		tables, err := api.ListTables(ctx, c, region, ks)
		if err != nil {
			return res, err
		}
		for _, t := range tables {
			if err := api.DeleteTable(ctx, c, region, ks, t); err != nil {
				return res, err
			}
		}
		// Table deletion is asynchronous and the keyspace cannot go while a table remains.
		for attempt := 0; len(tables) > 0; attempt++ {
			if attempt == keyspacesPollAttempts {
				return res, fmt.Errorf("keyspace %s still has %d tables after %d checks", ks, len(tables), attempt)
			}
			sleep(keyspacesPollInterval)
			if tables, err = api.ListTables(ctx, c, region, ks); err != nil {
				return res, err
			}
		}
		if err := api.DeleteKeyspace(ctx, c, region, ks); err != nil {
			return res, err
		}
		res.Removed++
	}
	return res, nil
}

// ListKeyspaces implements KeyspacesAPI.
func (c CLI) ListKeyspaces(ctx context.Context, creds Creds, region string) ([]string, error) {
	var out struct {
		Keyspaces []struct{ KeyspaceName string }
	}
	if err := c.json(ctx, creds.Env(), &out, "keyspaces", "list-keyspaces", "--region", region); err != nil {
		return nil, err
	}
	var names []string
	for _, k := range out.Keyspaces {
		names = append(names, k.KeyspaceName)
	}
	return names, nil
}

// ListTables implements KeyspacesAPI.
func (c CLI) ListTables(ctx context.Context, creds Creds, region, keyspace string) ([]string, error) {
	var out struct{ Tables []struct{ TableName string } }
	if err := c.json(ctx, creds.Env(), &out, "keyspaces", "list-tables", "--region", region, "--keyspace-name", keyspace); err != nil {
		return nil, err
	}
	var names []string
	for _, t := range out.Tables {
		names = append(names, t.TableName)
	}
	return names, nil
}

// DeleteTable implements KeyspacesAPI.
func (c CLI) DeleteTable(ctx context.Context, creds Creds, region, keyspace, table string) error {
	return c.quiet(ctx, creds.Env(), "keyspaces", "delete-table", "--region", region, "--keyspace-name", keyspace, "--table-name", table)
}

// DeleteKeyspace implements KeyspacesAPI.
func (c CLI) DeleteKeyspace(ctx context.Context, creds Creds, region, keyspace string) error {
	return c.quiet(ctx, creds.Env(), "keyspaces", "delete-keyspace", "--region", region, "--keyspace-name", keyspace)
}

// quiet runs a command whose output is not needed.
func (c CLI) quiet(ctx context.Context, env []string, args ...string) error {
	b, err := c.Runner.Run(ctx, env, "aws", args...)
	if err != nil {
		return fmt.Errorf("aws %s: %w: %s", strings.Join(args[:2], " "), err, truncate(string(b), 300))
	}
	return nil
}
