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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Creds are temporary credentials for one account. They are passed to child
// processes through the environment and are never logged.
type Creds struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// Env returns the environment variables that make a child process use c.
func (c Creds) Env() []string {
	return []string{
		"AWS_ACCESS_KEY_ID=" + c.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY=" + c.SecretAccessKey,
		"AWS_SESSION_TOKEN=" + c.SessionToken,
	}
}

// String keeps credentials out of logs and error messages.
func (c Creds) String() string { return "Creds{redacted}" }

// Runner runs an external command with extra environment variables and returns
// its combined stdout and stderr.
type Runner interface {
	Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
}

// Assumer assumes a role with an inline session policy.
type Assumer interface {
	Assume(ctx context.Context, roleARN, sessionPolicy string, seconds int) (Creds, error)
}

// IdentityChecker returns the account ID the credentials belong to.
type IdentityChecker interface {
	AccountID(ctx context.Context, c Creds) (string, error)
}

// NetworkReader finds resources inside the default VPCs, which aws-nuke does
// not protect. Types in the result are aws-nuke type names; values are IDs.
type NetworkReader interface {
	DefaultVPCObjects(ctx context.Context, c Creds, regions []string) (map[string][]string, error)
}

// ExecRunner runs commands on the host. Child processes start from the job's
// environment minus ambient AWS credentials, plus env.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(scrubbedEnviron(len(env) > 0), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.Bytes(), err
}

// scrubbedEnviron returns the process environment. When explicit credentials
// follow, the ambient credential sources are dropped so they cannot win.
func scrubbedEnviron(dropCredentials bool) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if dropCredentials && (strings.HasPrefix(k, "AWS_CONTAINER_") || k == "AWS_PROFILE" ||
			k == "AWS_WEB_IDENTITY_TOKEN_FILE" || k == "AWS_ROLE_ARN" ||
			k == "AWS_ACCESS_KEY_ID" || k == "AWS_SECRET_ACCESS_KEY" || k == "AWS_SESSION_TOKEN") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "AWS_PAGER=")
}

// CLI implements the AWS interfaces with the aws command, which the sweeper
// image ships. It avoids pulling more SDK modules into the tools binary.
type CLI struct {
	Runner    Runner
	SSMRegion string
}

func (c CLI) json(ctx context.Context, env []string, out any, args ...string) error {
	args = append(args, "--output", "json")
	b, err := c.Runner.Run(ctx, env, "aws", args...)
	if err != nil {
		return fmt.Errorf("aws %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, truncate(string(b), 300))
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("aws %s: unexpected output: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// GetParameter implements ParameterReader with the job's own credentials.
func (c CLI) GetParameter(ctx context.Context, name string) (string, error) {
	var out struct {
		Parameter struct{ Value string }
	}
	if err := c.json(ctx, nil, &out, "ssm", "get-parameter", "--name", name, "--region", c.SSMRegion); err != nil {
		return "", err
	}
	return out.Parameter.Value, nil
}

// Assume implements Assumer with the job's own credentials.
func (c CLI) Assume(ctx context.Context, roleARN, sessionPolicy string, seconds int) (Creds, error) {
	var out struct {
		Credentials struct {
			AccessKeyId     string
			SecretAccessKey string
			SessionToken    string
		}
	}
	err := c.json(ctx, nil, &out, "sts", "assume-role", "--role-arn", roleARN,
		"--role-session-name", "leak-sweeper", "--policy", sessionPolicy,
		"--duration-seconds", fmt.Sprint(seconds))
	if err != nil {
		return Creds{}, err
	}
	return Creds{out.Credentials.AccessKeyId, out.Credentials.SecretAccessKey, out.Credentials.SessionToken}, nil
}

// AccountID implements IdentityChecker.
func (c CLI) AccountID(ctx context.Context, creds Creds) (string, error) {
	var out struct{ Account string }
	if err := c.json(ctx, creds.Env(), &out, "sts", "get-caller-identity"); err != nil {
		return "", err
	}
	return out.Account, nil
}

// DefaultVPCObjects implements NetworkReader. regions may be ["all"].
func (c CLI) DefaultVPCObjects(ctx context.Context, creds Creds, regions []string) (map[string][]string, error) {
	env := creds.Env()
	if len(regions) == 1 && regions[0] == "all" {
		var r struct{ Regions []struct{ RegionName string } }
		if err := c.json(ctx, env, &r, "ec2", "describe-regions"); err != nil {
			return nil, err
		}
		regions = nil
		for _, x := range r.Regions {
			regions = append(regions, x.RegionName)
		}
	}
	res := map[string][]string{}
	for _, region := range regions {
		if region == "global" {
			continue
		}
		var vpcs struct{ Vpcs []struct{ VpcId string } }
		if err := c.json(ctx, env, &vpcs, "ec2", "describe-vpcs", "--region", region, "--filters", "Name=isDefault,Values=true"); err != nil {
			return nil, err
		}
		for _, v := range vpcs.Vpcs {
			byType := []struct {
				typ, cmd, filter, key string
			}{
				{"EC2SecurityGroup", "describe-security-groups", "vpc-id", "SecurityGroups.GroupId"},
				{"EC2NetworkInterface", "describe-network-interfaces", "vpc-id", "NetworkInterfaces.NetworkInterfaceId"},
				{"EC2InternetGateway", "describe-internet-gateways", "attachment.vpc-id", "InternetGateways.InternetGatewayId"},
				{"EC2RouteTable", "describe-route-tables", "vpc-id", "RouteTables.RouteTableId"},
				{"EC2NetworkACL", "describe-network-acls", "vpc-id", "NetworkAcls.NetworkAclId"},
				{"EC2VPCEndpoint", "describe-vpc-endpoints", "vpc-id", "VpcEndpoints.VpcEndpointId"},
			}
			for _, q := range byType {
				_, idKey, _ := strings.Cut(q.key, ".")
				var raw map[string][]map[string]any
				if err := c.json(ctx, env, &raw, "ec2", q.cmd, "--region", region, "--filters", "Name="+q.filter+",Values="+v.VpcId); err != nil {
					return nil, err
				}
				for _, item := range raw {
					for _, o := range item {
						if id, ok := o[idKey].(string); ok {
							res[q.typ] = append(res[q.typ], id)
						}
					}
				}
			}
		}
	}
	return res, nil
}
