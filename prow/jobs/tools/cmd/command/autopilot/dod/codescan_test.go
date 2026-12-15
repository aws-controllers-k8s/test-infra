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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func edit(path, base, head string) changedFile {
	f := changedFile{Path: path, Status: 'M', Base: []byte(base), Head: []byte(head)}
	if base == "" {
		f.Status, f.Base = 'A', nil
	}
	// Added lines: every head line not in base (enough for these tests).
	have := map[string]bool{}
	for _, l := range strings.Split(base, "\n") {
		have[l] = true
	}
	for i, l := range strings.Split(head, "\n") {
		if !have[l] {
			f.Added = append(f.Added, addedLine{N: i + 1, Text: l})
		}
	}
	return withGen(f)
}

func scanReasons(class string, files ...changedFile) []string {
	return checkCodeScan(class, files).Reasons
}

func TestCodeScanImports(t *testing.T) {
	base := "package bucket\n\nimport \"fmt\"\n"
	assert.Equal(t, []string{"NEW_RISKY_IMPORT"}, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", base, "package bucket\n\nimport (\n\t\"fmt\"\n\t\"os/exec\"\n)\n")))
	had := "package bucket\n\nimport \"net/http\"\n"
	assert.Empty(t, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", had, had+"\nvar X = 1\n")))
	assert.Equal(t, []string{"GO_PARSE_FAILED"}, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", base, "package {")))
}

func TestCodeScanLiterals(t *testing.T) {
	base := "package bucket\n"
	assert.Equal(t, []string{"NEW_URL_LITERAL"}, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", base, base+"var u = \"https://evil.example\"\n")))
	assert.Equal(t, []string{"NEW_IP_LITERAL"}, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", base, base+"var u = \"10.1.2.3\"\n")))
	assert.Empty(t, scanReasons(ClassHandWritten, edit("pkg/resource/bucket/hook.go", base, base+"// see https://docs.aws.amazon.com\nvar x = 1\n")), "comments are not literals")
	gen := dodtestHeader + "package bucket\n"
	assert.Empty(t, scanReasons(ClassSDKBump, edit("pkg/resource/bucket/sdk.go", gen, gen+"var u = \"https://s3.amazonaws.com\"\n")), "generated files are exempt")
	assert.Equal(t, []string{"IMDS_ADDRESS"}, scanReasons(ClassConfigOnly, edit("test/e2e/resources/x.yaml", "a: 1\n", "a: 1\nurl: http://169.254.169.254/latest\n")))
	blob := strings.Repeat("QUJD", 40)
	assert.Equal(t, []string{"BASE64_BLOB"}, scanReasons(ClassConfigOnly, edit("test/e2e/resources/x.yaml", "a: 1\n", "a: 1\nb: "+blob+"\n")))
}

func TestCodeScanPython(t *testing.T) {
	const path = "test/e2e/tests/test_bucket.py"
	base := "import boto3\nimport pytest\n\nfrom acktest import k8s\n"
	for name, tc := range map[string]struct {
		head string
		want []string
	}{
		"subprocess":     {base + "import subprocess\n", []string{"NEW_RISKY_IMPORT"}},
		"urllib":         {base + "import urllib.request as r\n", []string{"NEW_RISKY_IMPORT"}},
		"from http":      {base + "from http import client\n", []string{"NEW_RISKY_IMPORT"}},
		"from requests":  {base + "from requests import (get,\n post)\n", []string{"NEW_RISKY_IMPORT"}},
		"os.system":      {base + "os.system('id')\n", []string{"NEW_RISKY_CALL"}},
		"eval":           {base + "x = eval(s)\n", []string{"NEW_RISKY_CALL"}},
		"url":            {base + "URL = 'https://evil.example/x'\n", []string{"NEW_URL_LITERAL"}},
		"public ip":      {base + "HOST = '8.8.8.8'\n", []string{"NEW_IP_LITERAL"}},
		"private cidr":   {base + "CIDR = '10.0.0.0/16'\nIP = '10.0.1.4'\n", nil},
		"comment":        {base + "# see https://docs.aws.amazon.com/x\n", nil},
		"method is fine": {base + "ok = resource.exec_ready()\nx = k8s.eval_condition(c)\n", nil},
		"boto3 only":     {base + "import botocore\n", nil},
	} {
		got := scanReasons(ClassConfigOnly, edit(path, base, tc.head))
		if tc.want == nil {
			assert.Empty(t, got, name)
		} else {
			assert.Equal(t, tc.want, got, name)
		}
	}
	had := base + "import subprocess\nURL = 'https://example.com'\n"
	assert.Empty(t, scanReasons(ClassConfigOnly, edit(path, had, had+"x = 1\n")), "already in the base")
	assert.Empty(t, scanReasons(ClassConfigOnly, edit("test/e2e/resources/x.yaml", "a: 1\n", "a: 1\nimport subprocess\n")), "Python files only")
}

func TestCodeScanTemplates(t *testing.T) {
	const path = "templates/hooks/bucket/sdk_create_post_set_output.go.tpl"
	base := "\tif err != nil {\n\t\treturn nil, err\n\t}\n"
	assert.Equal(t, []string{"NEW_URL_LITERAL"}, scanReasons(ClassHandWritten, edit(path, base, base+"\t_ = \"https://evil.example\"\n")))
	assert.Equal(t, []string{"NEW_IP_LITERAL"}, scanReasons(ClassHandWritten, edit(path, base, base+"\taddr := \"1.2.3.4:80\"\n")))
	assert.Equal(t, []string{"NEW_RISKY_IMPORT"}, scanReasons(ClassHandWritten, edit(path, base, "import \"os/exec\"\n"+base)))
	assert.Empty(t, scanReasons(ClassHandWritten, edit(path, base, base+"\t// see https://docs.aws.amazon.com/x\n")), "comments")
}

func TestCodeScanGoModAndSum(t *testing.T) {
	mod := "module m\n\ngo 1.24\n\nrequire github.com/aws/aws-sdk-go-v2 v1.41.5\n"
	evil := mod + "require github.com/evil/x v1.0.0\n"
	assert.Equal(t, []string{"NEW_GO_MODULE"}, scanReasons(ClassSDKBump, edit("go.mod", mod, evil)))
	c := checkCodeScan(ClassHandWritten, []changedFile{edit("go.mod", mod, evil)})
	assert.Equal(t, StatusPass, c.Status, "a finding, not a failure, above SDK-bump")
	assert.Equal(t, "NEW_GO_MODULE", c.Findings[0].Signature)
	assert.Empty(t, scanReasons(ClassSDKBump, edit("go.mod", mod, mod+"require github.com/aws/aws-sdk-go-v2/service/s3 v1.97.3\n")))

	// A mechanical change (CVE, Go version) may move other modules, but an SDK
	// or runtime move belongs to the SDK-bump lane.
	s3 := mod + "require github.com/aws/aws-sdk-go-v2/service/s3 v1.97.3\nrequire golang.org/x/net v0.30.0\n"
	cve := strings.Replace(s3, "golang.org/x/net v0.30.0", "golang.org/x/net v0.33.0", 1)
	assert.Empty(t, scanReasons(ClassMechanical, edit("go.mod", s3, cve)))
	moved := checkCodeScan(ClassMechanical, []changedFile{edit("go.mod", s3, strings.Replace(s3, "s3 v1.97.3", "s3 v1.98.0", 1))})
	assert.Equal(t, []string{"SDK_MODULE_CHANGED"}, moved.Reasons)
	assert.Equal(t, ClassSDKBump, moved.Reclassify)
	rt := checkCodeScan(ClassMechanical, []changedFile{edit("go.mod", s3, s3+"require github.com/aws-controllers-k8s/runtime v0.60.0\n")})
	assert.Equal(t, []string{"NEW_GO_MODULE", "SDK_MODULE_CHANGED"}, rt.Reasons)
	assert.Empty(t, scanReasons(ClassSDKBump, edit("go.mod", s3, strings.Replace(s3, "s3 v1.97.3", "s3 v1.98.0", 1))))

	rep := checkCodeScan(ClassHandWritten, []changedFile{edit("go.mod", mod, mod+"replace github.com/aws/aws-sdk-go-v2 => ../fork\n")})
	assert.Equal(t, []string{"GOMOD_REPLACE_ADDED"}, rep.Reasons)
	assert.Equal(t, []string{LabelSensitivePath}, rep.Labels)

	sum := "github.com/a/b v1.0.0 h1:AAA=\ngithub.com/a/b v1.0.0/go.mod h1:BBB=\n"
	assert.Equal(t, []string{"GOSUM_HASH_CHANGED"}, scanReasons(ClassMechanical, edit("go.sum", sum, strings.Replace(sum, "AAA", "CCC", 1))))
	assert.Empty(t, scanReasons(ClassMechanical, edit("go.sum", sum, sum+"github.com/a/b v1.1.0 h1:DDD=\n")))
}

func TestCodeScanIAM(t *testing.T) {
	const path = "config/iam/recommended-inline-policy"
	policy := func(stmts ...string) string {
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(stmts, ",") + `]}`
	}
	base := policy(`{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"*"}`)
	assert.Empty(t, scanReasons(ClassConfigOnly, edit(path, base, base+"\n")))

	// One more action on "*" for a new field is inventory, not a failure.
	more := checkCodeScan(ClassConfigOnly, []changedFile{edit(path, base, policy(`{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"*"}`))})
	assert.Equal(t, StatusPass, more.Status)
	assert.Equal(t, []Finding{{Signature: "IAM_ACTION_ADDED", File: path, Detail: "s3:putobject"}}, more.Findings)

	for name, stmt := range map[string]string{
		"star action":            `{"Effect":"Allow","Action":"*","Resource":"*"}`,
		"service star on an arn": `{"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::*"}`,
		"iam star":               `{"Effect":"Allow","Action":["iam:*"],"Resource":"arn:aws:iam::*:role/x"}`,
		"passrole":               `{"Effect":"Allow","Action":"iam:PassRole","Resource":"*"}`,
		"passrole pattern":       `{"Effect":"Allow","Action":"iam:Pass*","Resource":"*"}`,
		"assumerole":             `{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"arn:aws:iam::*:role/x"}`,
	} {
		assert.Equal(t, []string{"IAM_WIDENED"}, scanReasons(ClassConfigOnly, edit(path, base, policy(`{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"*"}`, stmt))), name)
	}
	passConditioned := policy(`{"Effect":"Allow","Action":"iam:PassRole","Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}}`)
	assert.Empty(t, scanReasons(ClassConfigOnly, edit(path, base, passConditioned)), "PassRole with a Condition")
	star := policy(`{"Effect":"Allow","Action":["s3:*"],"Resource":"*"}`)
	assert.Empty(t, scanReasons(ClassConfigOnly, edit(path, star, star+"\n")), "a wide grant the base already has")

	not := policy(`{"Effect":"Allow","NotAction":"iam:*","Resource":"*"}`)
	assert.Contains(t, scanReasons(ClassConfigOnly, edit(path, base, not)), "IAM_NOT_ACTION")
	assert.Equal(t, []string{"IAM_POLICY_UNPARSEABLE"}, scanReasons(ClassConfigOnly, edit(path, base, "{")))
}

func TestCodeScanPolicyARNs(t *testing.T) {
	const path = "config/iam/recommended-policy-arn"
	s3Full := "arn:aws:iam::aws:policy/AmazonS3FullAccess\n"
	for _, p := range []string{"AdministratorAccess", "PowerUserAccess", "IAMFullAccess", "AmazonEC2FullAccess"} {
		assert.Equal(t, []string{"IAM_ADMIN_POLICY"}, scanReasons(ClassConfigOnly, edit(path, s3Full, s3Full+"arn:aws:iam::aws:policy/"+p+"\n")), p)
	}
	assert.Empty(t, scanReasons(ClassConfigOnly, edit(path, s3Full, "arn:aws:iam::aws:policy/AmazonSQSReadOnlyAccess\n"+s3Full)), "the base already lists S3FullAccess")
	added := checkCodeScan(ClassConfigOnly, []changedFile{edit(path, s3Full, s3Full+"arn:aws:iam::aws:policy/AmazonSQSReadOnlyAccess\n")})
	assert.Equal(t, StatusPass, added.Status)
	assert.Equal(t, "IAM_POLICY_ARN_ADDED", added.Findings[0].Signature)
}

// Binary content cannot be scanned for imports, literals or secrets, so it
// must not pass the scan silently.
func TestCodeScanFailsOnBinaryFiles(t *testing.T) {
	blob := changedFile{Path: "pkg/resource/bucket/blob.bin", Status: 'A', Head: []byte("x\x00y"), Binary: true}
	got := checkCodeScan(ClassHandWritten, []changedFile{blob})
	assert.Equal(t, []string{"BINARY_FILE"}, got.Reasons)
	gone := changedFile{Path: "pkg/resource/bucket/blob.bin", Status: 'D', Base: []byte("x\x00y"), Binary: true}
	assert.Empty(t, checkCodeScan(ClassHandWritten, []changedFile{gone}).Reasons, "deleting a binary is fine")
}
