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

package apichanges

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/apichanges/findingsblock"
)

// TestAnnotateFieldsPairsChangeLists: dynamodb's GlobalTableWitnesses is returned
// but not sent, yet converges through an UpdateTable change list, so it is spec.
func TestAnnotateFieldsPairsChangeLists(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#UpdateTable": {"type": "operation", "input": {"target": "demo#UpdateTableInput"}},
		"demo#UpdateTableInput": {"type": "structure", "members": {
			"TableName": {"target": "smithy.api#String"},
			"GlobalTableWitnessUpdates": {"target": "demo#WitnessUpdates"}}},
		"demo#WitnessUpdates": {"type": "list", "member": {"target": "demo#WitnessUpdate"}},
		"demo#WitnessUpdate": {"type": "structure", "members": {"Create": {"target": "demo#CreateWitness"}}},
		"demo#CreateWitness": {"type": "structure", "members": {"RegionName": {"target": "smithy.api#String"}}},
		"demo#DescribeTable": {"type": "operation", "output": {"target": "demo#DescribeTableOutput"}},
		"demo#DescribeTableOutput": {"type": "structure", "members": {
			"Table": {"target": "demo#TableDescription"}}},
		"demo#TableDescription": {"type": "structure", "members": {
			"GlobalTableWitnesses": {"target": "demo#Witnesses"}}},
		"demo#Witnesses": {"type": "list", "member": {"target": "demo#Witness"}},
		"demo#Witness": {"type": "structure", "members": {
			"RegionName": {"target": "smithy.api#String"},
			"WitnessStatus": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)
	in := &ControllerInputs{Config: &generatorConfig{}}

	got := annotateFields(m, in, []Finding{
		{Kind: "Table", Class: ClassStatusField, Subject: "GlobalTableWitnesses",
			NewSincePin: true, Evidence: "DescribeTable"},
		{Kind: "Table", Class: ClassLifecycleField, Subject: "GlobalTableWitnessUpdates",
			NewSincePin: true, Evidence: "UpdateTable"},
	})
	// RegionName is sent inside the change list, so it is the desired identity;
	// WitnessStatus is only ever returned, so it is a Status candidate of its own.
	assert.Equal(t, []Finding{
		{Kind: "Table", Class: ClassSpecField, Subject: "GlobalTableWitnesses", Work: workChangeList,
			Detail: "custom reconciliation: `UpdateTable` changes it only through the change list " +
				"`GlobalTableWitnessUpdates`, so diffing and updating it needs custom code; Spec needs a " +
				"normalized entry shape holding `RegionName`, with the observed-only members as their own " +
				"Status candidates",
			NewSincePin: true, Evidence: "DescribeTable", ReadBy: "DescribeTable"},
		{Kind: "Table", Class: ClassLifecycleField, Subject: "GlobalTableWitnessUpdates",
			Detail: "internal change list `UpdateTable` applies to `GlobalTableWitnesses`: " +
				"not a field to expose; the custom update for `GlobalTableWitnesses` builds it",
			NewSincePin: true, Evidence: "UpdateTable", SetBy: "UpdateTable"},
		{Kind: "Table", Class: ClassStatusField, Subject: "GlobalTableWitnesses.WitnessStatus",
			Work: workChangeList,
			Detail: "observed-only member of each `GlobalTableWitnesses` entry: no request sends it, " +
				"so it needs a Status entry shape beside Spec's normalized one",
			NewSincePin: true, Evidence: "DescribeTable", ReadBy: "DescribeTable"},
	}, got)
}

// TestAnnotateFieldsFoldsReadBacks: a field sent on Create and read back under
// the resource wrapper is one field. A list wrapper is per-element and stays.
func TestAnnotateFieldsFoldsReadBacks(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#CreateFirewall": {"type": "operation", "input": {"target": "demo#CreateFirewallInput"}},
		"demo#CreateFirewallInput": {"type": "structure", "members": {
			"TransitGatewayId": {"target": "smithy.api#String"}}},
		"demo#DescribeFirewall": {"type": "operation", "output": {"target": "demo#DescribeFirewallOutput"}},
		"demo#DescribeFirewallOutput": {"type": "structure", "members": {
			"Firewall": {"target": "demo#Firewall"},
			"Replicas": {"target": "demo#Replicas"}}},
		"demo#Firewall": {"type": "structure", "members": {
			"TransitGatewayId": {"target": "smithy.api#String"},
			"NumberOfAssociations": {"target": "smithy.api#Integer"}}},
		"demo#Replicas": {"type": "list", "member": {"target": "demo#Replica"}},
		"demo#Replica": {"type": "structure", "members": {
			"TransitGatewayId": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)

	got := annotateFields(m, &ControllerInputs{Config: &generatorConfig{}}, []Finding{
		{Kind: "Firewall", Class: ClassSpecField, Subject: "TransitGatewayId", NewSincePin: true, Evidence: "CreateFirewall"},
		{Kind: "Firewall", Class: ClassStatusField, Subject: "Firewall.TransitGatewayId", NewSincePin: true, Evidence: "DescribeFirewall"},
		{Kind: "Firewall", Class: ClassStatusField, Subject: "Firewall.NumberOfAssociations", NewSincePin: true, Evidence: "DescribeFirewall"},
		{Kind: "Firewall", Class: ClassStatusField, Subject: "Replicas.TransitGatewayId", NewSincePin: true, Evidence: "DescribeFirewall"},
	})
	subjects := make([]string, 0, len(got))
	for _, f := range got {
		subjects = append(subjects, f.Subject)
	}
	assert.Equal(t, []string{"TransitGatewayId", "Firewall.NumberOfAssociations", "Replicas.TransitGatewayId"}, subjects)
	assert.Equal(t, "CreateFirewall,DescribeFirewall", got[0].Evidence)
	assert.Equal(t, "CreateFirewall", got[0].SetBy)
	assert.Equal(t, "DescribeFirewall", got[0].ReadBy, "a read is durable read-back")

	// s3vectors: a new setter's Spec field, and the read's Status finding already
	// keyed behind its wrapper.
	got = annotateFields(m, &ControllerInputs{Config: &generatorConfig{}}, []Finding{
		{Kind: "Firewall", Class: ClassSpecField, Subject: "TransitGatewayId", NewSincePin: true, Evidence: "CreateFirewall"},
		{Kind: "Firewall", Class: ClassStatusField, Subject: "TransitGatewayId", NewSincePin: true,
			Evidence: "DescribeFirewall", SDKPaths: "DescribeFirewall=Firewall.TransitGatewayId"},
	})
	require.Len(t, got, 1)
	assert.Equal(t, "CreateFirewall,DescribeFirewall", got[0].Evidence)
	assert.Equal(t, "DescribeFirewall=Firewall.TransitGatewayId", got[0].SDKPaths)
}

// TestAnnotateFieldsAddsUpdateOperations: a field changed by operations other than
// the resource's Update is flagged for a custom update hook.
func TestAnnotateFieldsAddsUpdateOperations(t *testing.T) {
	m := opsModel(t, map[string][]string{
		"CreateFirewall":                {"FirewallName", "AvailabilityZoneMappings"},
		"AssociateAvailabilityZones":    {"FirewallArn", "AvailabilityZoneMappings"},
		"DisassociateAvailabilityZones": {"FirewallArn", "AvailabilityZoneMappings"},
		"UpdateProxySettings":           {"FirewallArn", "ProxySettings"},
	})
	in := &ControllerInputs{Config: &generatorConfig{}}

	got := annotateFields(m, in, []Finding{
		{Kind: "Firewall", Class: ClassSpecField, Subject: "AvailabilityZoneMappings",
			NewSincePin: true, Evidence: "CreateFirewall"},
		{Kind: "Firewall", Class: ClassNewOperation, Subject: "AssociateAvailabilityZones", NewSincePin: true},
		{Kind: "Firewall", Class: ClassNewOperation, Subject: "DisassociateAvailabilityZones", NewSincePin: true},
		{Kind: "Firewall", Class: ClassNewOperation, Subject: "UpdateProxySettings", NewSincePin: true},
	})
	assert.Equal(t, "AssociateAvailabilityZones,CreateFirewall,DisassociateAvailabilityZones", got[0].Evidence)
	assert.Equal(t, "custom reconciliation: changed through `AssociateAvailabilityZones`, "+
		"`DisassociateAvailabilityZones`, not the resource's own Update, so an update hook must diff "+
		"the list and call them", got[0].Detail)
	assert.Equal(t, workListDiff, got[0].Work)
}

// TestAnnotateFieldsFlagsDedicatedSetter: a field only a non-Update setter changes
// needs its own update hook.
func TestAnnotateFieldsFlagsDedicatedSetter(t *testing.T) {
	m := opsModel(t, map[string][]string{
		"CreateFirewall":      {"FirewallName", "ProxySettings"},
		"UpdateProxySettings": {"FirewallArn", "ProxySettings"},
	})
	got := annotateFields(m, &ControllerInputs{Config: &generatorConfig{}}, []Finding{
		{Kind: "Firewall", Class: ClassSpecField, Subject: "ProxySettings", NewSincePin: true, Evidence: "CreateFirewall"},
		{Kind: "Firewall", Class: ClassNewOperation, Subject: "UpdateProxySettings", NewSincePin: true},
	})
	assert.Equal(t, "custom reconciliation: changed only through `UpdateProxySettings`, not the resource's "+
		"own Update, so it needs a dedicated update hook", got[0].Detail)
	assert.Equal(t, workDedicatedSetter, got[0].Work)
}

// TestAnnotateFieldsFlagsCustomSourcedSiblings: a new field on an operation that
// custom code already handles for another field is flagged.
func TestAnnotateFieldsFlagsCustomSourcedSiblings(t *testing.T) {
	m := opsModel(t, map[string][]string{
		"UpdateLoggingConfiguration": {"FirewallArn", "LoggingConfiguration", "EnableMonitoringDashboard"},
	})
	in := &ControllerInputs{Config: &generatorConfig{
		Resources: map[string]resourceConfig{"Firewall": {Fields: map[string]resourceFieldConfig{
			"LoggingConfiguration": {From: &resourceFieldFrom{
				Operation: "UpdateLoggingConfiguration", Path: "LoggingConfiguration"}},
		}}},
	}}

	got := annotateFields(m, in, []Finding{
		{Kind: "Firewall", Class: ClassSpecField, Subject: "EnableMonitoringDashboard",
			NewSincePin: true, Evidence: "UpdateLoggingConfiguration"},
	})
	assert.Equal(t, "sent with `LoggingConfiguration` on `UpdateLoggingConfiguration`, which custom code "+
		"reconciles: adding it means updating that hook, not only regenerating", got[0].Detail)
	assert.Equal(t, workFromSibling, got[0].Work)
}

// TestAnnotateFieldsMarksCreateOnlyFields: a field only Create sends is
// immutable; one another operation sends under a shorter path is not.
func TestAnnotateFieldsMarksCreateOnlyFields(t *testing.T) {
	m := opsModel(t, map[string][]string{
		"CreateFunction":      {"FunctionName", "StorageMode", "Runtime"},
		"UpdateFunctionCode":  {"FunctionName", "StorageMode"},
		"PublishLayerVersion": {"LayerName", "Runtime"},
	})
	in := &ControllerInputs{
		Config:  &generatorConfig{},
		UsedOps: map[string]map[string]bool{"function": {"CreateFunction": true, "UpdateFunctionCode": true}},
	}

	got := annotateFields(m, in, []Finding{
		{Kind: "Function", Class: ClassSpecField, Subject: "Runtime", NewSincePin: true, Evidence: "CreateFunction"},
		{Kind: "Function", Class: ClassSpecField, Subject: "StorageMode", NewSincePin: true, Evidence: "CreateFunction"},
	})
	assert.Equal(t, createOnlyDetail, got[0].Detail)
	assert.Equal(t, workCreateOnly, got[0].Work)
	assert.Empty(t, got[1].Detail)
	assert.Equal(t, workNone, got[1].Work)
}

// TestAnnotateFieldsMultiRoleOperationIsNotCreateOnly: an operation declared
// [Create, Update] is also the Update, so its fields are mutable.
func TestAnnotateFieldsMultiRoleOperationIsNotCreateOnly(t *testing.T) {
	m := opsModel(t, map[string][]string{"PutWidget": {"WidgetName", "Color"}})
	in := &ControllerInputs{
		Config: &generatorConfig{Operations: map[string]operationOverride{
			"PutWidget": {OperationType: stringArray{"Create", "Update"}, ResourceName: stringArray{"Widget"}},
		}},
		UsedOps: map[string]map[string]bool{"widget": {"PutWidget": true}},
	}

	got := annotateFields(m, in, []Finding{
		{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true, Evidence: "PutWidget"},
	})
	assert.Empty(t, got[0].Detail)
}

// TestAnnotateFieldsFlagsHandWrittenUpdate: an Update field needs a hook only
// when update_operation.custom_method_name replaces the generated Update.
func TestAnnotateFieldsFlagsHandWrittenUpdate(t *testing.T) {
	m := opsModel(t, map[string][]string{
		"CreateWidget": {"WidgetName"},
		"UpdateWidget": {"WidgetName", "Color"},
	})
	findings := []Finding{
		{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true, Evidence: "UpdateWidget"},
	}
	usedOps := map[string]map[string]bool{"widget": {"CreateWidget": true, "UpdateWidget": true}}

	generated := annotateFields(m, &ControllerInputs{Config: &generatorConfig{}, UsedOps: usedOps}, findings)
	assert.Empty(t, generated[0].Detail)
	assert.Equal(t, workNone, generated[0].Work)

	widget := resourceConfig{}
	widget.UpdateOperation.CustomMethodName = "customUpdateWidget"
	in := &ControllerInputs{
		Config:  &generatorConfig{Resources: map[string]resourceConfig{"Widget": widget}},
		UsedOps: usedOps,
	}
	got := annotateFields(m, in, findings)
	assert.Equal(t, "custom reconciliation: sent on `UpdateWidget`, the resource's own Update, but that "+
		"update is the hand-written `customUpdateWidget`, so adding it means changing that code, not only "+
		"regenerating", got[0].Detail)
	assert.Equal(t, workCustomUpdate, got[0].Work)
}

// TestAnnotateFieldsSeparatesSummaryAndDetailedViews: ec2's detailed
// ApplicationStatus and ApplicationStatusSummary are different states, so both
// stay, named for the state rather than the `ApplicationStatuses` wrapper.
func TestAnnotateFieldsSeparatesSummaryAndDetailedViews(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#DescribeApplicationStatus": {"type": "operation", "output": {"target": "demo#AppOut"}},
		"demo#AppOut": {"type": "structure", "members": {"ApplicationStatuses": {"target": "demo#AppResp"}}},
		"demo#AppResp": {"type": "structure", "members": {"Instances": {"target": "demo#AppInstances"}}},
		"demo#AppInstances": {"type": "list", "member": {"target": "demo#AppInstance"}},
		"demo#AppInstance": {"type": "structure", "members": {
			"InstanceId": {"target": "smithy.api#String"},
			"ApplicationStatus": {"target": "demo#ApplicationStatus"}}},
		"demo#ApplicationStatus": {"type": "structure", "members": {
			"Status": {"target": "smithy.api#String"}, "StatusSince": {"target": "smithy.api#String"},
			"ResumeAt": {"target": "smithy.api#String"}}},
		"demo#DescribeInstanceStatus": {"type": "operation", "output": {"target": "demo#StatusOut"}},
		"demo#StatusOut": {"type": "structure", "members": {"InstanceStatuses": {"target": "demo#Statuses"}}},
		"demo#Statuses": {"type": "list", "member": {"target": "demo#InstanceStatus"}},
		"demo#InstanceStatus": {"type": "structure", "members": {
			"ApplicationStatus": {"target": "demo#ApplicationStatusSummary"}}},
		"demo#ApplicationStatusSummary": {"type": "structure", "members": {
			"Status": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)

	got := annotateFields(m, &ControllerInputs{Config: &generatorConfig{}}, []Finding{
		{Kind: "Instance", Class: ClassStatusField, Subject: "ApplicationStatuses",
			Detail: secondaryReadDetail, Work: workSecondaryRead, NewSincePin: true,
			Evidence: "DescribeApplicationStatus"},
		{Kind: "Instance", Class: ClassStatusField, Subject: "InstanceStatuses.ApplicationStatus",
			Detail: secondaryReadDetail, Work: workSecondaryRead, NewSincePin: true,
			Evidence: "DescribeInstanceStatus"},
	})
	require.Len(t, got, 2, "a summary beside a detailed view is two candidates")
	assert.Equal(t, secondaryReadDetail+"; candidate field `ApplicationStatus`, the detailed view: "+
		"`ApplicationStatus` (3 members) at `ApplicationStatuses.Instances.ApplicationStatus`, beside "+
		"`ApplicationStatusSummary` (1 member) from another read; list them as summary and detailed status, "+
		"or normalize them into one summary on purpose", got[0].Detail)
	assert.Equal(t, secondaryReadDetail+"; candidate field `ApplicationStatusSummary`, the summary view: "+
		"`ApplicationStatusSummary` (1 member) at `InstanceStatuses.ApplicationStatus`, beside "+
		"`ApplicationStatus` (3 members) from another read; list them as summary and detailed status, "+
		"or normalize them into one summary on purpose", got[1].Detail)
}

// TestAnnotateFieldsFoldsIdenticalViews: two reads returning the same shape are one
// candidate, and one whose shape the model does not give is left alone.
func TestAnnotateFieldsFoldsIdenticalViews(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#DescribeHealth": {"type": "operation", "output": {"target": "demo#HealthOut"}},
		"demo#HealthOut": {"type": "structure", "members": {"Healths": {"target": "demo#HealthList"}}},
		"demo#HealthList": {"type": "list", "member": {"target": "demo#Health"}},
		"demo#Health": {"type": "structure", "members": {"Status": {"target": "smithy.api#String"}}},
		"demo#DescribeWidgetStatus": {"type": "operation", "output": {"target": "demo#WidgetOut"}},
		"demo#WidgetOut": {"type": "structure", "members": {"Widgets": {"target": "demo#Widgets"}}},
		"demo#Widgets": {"type": "list", "member": {"target": "demo#Widget"}},
		"demo#Widget": {"type": "structure", "members": {"Health": {"target": "demo#Health"}}}
	}}`))
	require.NoError(t, err)

	got := annotateFields(m, &ControllerInputs{Config: &generatorConfig{}}, []Finding{
		{Kind: "Widget", Class: ClassStatusField, Subject: "Healths",
			Detail: secondaryReadDetail, Work: workSecondaryRead, NewSincePin: true, Evidence: "DescribeHealth"},
		{Kind: "Widget", Class: ClassStatusField, Subject: "Widgets.Health",
			Detail: secondaryReadDetail, Work: workSecondaryRead, NewSincePin: true,
			Evidence: "DescribeWidgetStatus"},
	})
	require.Len(t, got, 1)
	assert.Equal(t, "DescribeHealth,DescribeWidgetStatus", got[0].Evidence)
	assert.Equal(t, secondaryReadDetail+"; candidate field `Healths`, one state with alternative sources, "+
		"`Healths` from `DescribeHealth` or `Widgets.Health` from `DescribeWidgetStatus`", got[0].Detail)
}

// TestAnnotateResourcesFlagsPartsBeyondCRUD: networkfirewall's ProxyRuleGroup has
// no Update, and its rule operations take an update token from a different read.
func TestAnnotateResourcesFlagsPartsBeyondCRUD(t *testing.T) {
	requests := map[string][]string{
		"CreateProxyRuleGroup":      {"ProxyRuleGroupName"},
		"DeleteProxyRuleGroup":      {"ProxyRuleGroupName"},
		"DescribeProxyRuleGroup":    {"ProxyRuleGroupName", "ProxyRuleGroupArn"},
		"DescribeProxyRule":         {"ProxyRuleGroupName", "ProxyRuleGroupArn", "ProxyRuleName"},
		"CreateProxyRules":          {"ProxyRuleGroupName", "ProxyRuleGroupArn", "Rules"},
		"UpdateProxyRule":           {"ProxyRuleGroupName", "ProxyRuleGroupArn", "ProxyRuleName", "UpdateToken"},
		"UpdateProxyRulePriorities": {"ProxyRuleGroupName", "ProxyRuleGroupArn", "Rules", "UpdateToken"},
		"CreateLookupTable":         {"Name"},
		"DeleteLookupTable":         {"Name"},
	}
	m := responsesModel(t, requests, map[string][]string{
		"DescribeProxyRuleGroup": {"ProxyRuleGroup", "UpdateToken"},
		"DescribeProxyRule":      {"ProxyRule", "UpdateToken"},
	})
	in := &ControllerInputs{Config: &generatorConfig{}}

	got := annotateResources(m, in, []Finding{
		{Kind: "ProxyRuleGroup", Class: ClassNewResource, Subject: "ProxyRuleGroup", Detail: "implied",
			Evidence: "CreateProxyRuleGroup,CreateProxyRules,DeleteProxyRuleGroup,DescribeProxyRule," +
				"DescribeProxyRuleGroup,UpdateProxyRule,UpdateProxyRulePriorities"},
		{Kind: "LookupTable", Class: ClassNewResource, Subject: "LookupTable", Detail: "implied",
			Evidence: "CreateLookupTable,DeleteLookupTable"},
	})
	assert.Equal(t, "implied; it has no Update of its own: `CreateProxyRules`, `UpdateProxyRule`, "+
		"`UpdateProxyRulePriorities` are how it changes, and codegen does not wire them in, so it needs a "+
		"custom diff and update hooks; `UpdateProxyRule` takes the update token `DescribeProxyRule` returns, "+
		"`UpdateProxyRulePriorities` takes the update token `DescribeProxyRuleGroup` returns", got[0].Detail)
	assert.Equal(t, "implied", got[1].Detail, "a resource of only its own operations needs no note")
}

// TestAnnotateFieldsAttributesRolesByPath: ec2's setter sends a top-level Scope
// that responses return only inside each PayerResponsibilities entry; the
// maintainer needs to see that path difference.
func TestAnnotateFieldsAttributesRolesByPath(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#ModifyVpcEndpointPayerResponsibility": {"type": "operation",
			"input": {"target": "demo#ModifyInput"}, "output": {"target": "demo#ModifyOutput"}},
		"demo#ModifyInput": {"type": "structure", "members": {
			"VpcEndpointId": {"target": "smithy.api#String"},
			"Scope": {"target": "smithy.api#String"}}},
		"demo#ModifyOutput": {"type": "structure", "members": {
			"VpcEndpointId": {"target": "smithy.api#String"},
			"PayerResponsibilities": {"target": "demo#Payers"}}},
		"demo#Payers": {"type": "list", "member": {"target": "demo#Payer"}},
		"demo#Payer": {"type": "structure", "members": {"Scope": {"target": "smithy.api#String"}}},
		"demo#DescribeVpcEndpoints": {"type": "operation", "output": {"target": "demo#DescribeOutput"}},
		"demo#DescribeOutput": {"type": "structure", "members": {
			"VpcEndpoints": {"target": "demo#Endpoints"},
			"NextToken": {"target": "smithy.api#String"}}},
		"demo#Endpoints": {"type": "list", "member": {"target": "demo#Endpoint"}},
		"demo#Endpoint": {"type": "structure", "members": {"PayerResponsibilities": {"target": "demo#Payers"}}}
	}}`))
	require.NoError(t, err)
	in := &ControllerInputs{
		Config:  &generatorConfig{},
		UsedOps: map[string]map[string]bool{"vpcendpoint": {"DescribeVpcEndpoints": true}},
	}

	got := annotateFields(m, in, []Finding{
		{Kind: "VPCEndpoint", Class: ClassLifecycleField, Subject: "Scope", NewSincePin: true,
			Evidence: "ModifyVpcEndpointPayerResponsibility"},
		{Kind: "VPCEndpoint", Class: ClassStatusField, Subject: "PayerResponsibilities", NewSincePin: true,
			Evidence: "ModifyVpcEndpointPayerResponsibility"},
	})
	assert.Equal(t, "ModifyVpcEndpointPayerResponsibility", got[0].SetBy)
	assert.Equal(t, "DescribeVpcEndpoints=VpcEndpoints.PayerResponsibilities.Scope", got[0].ReadBy)
	assert.Equal(t, "ModifyVpcEndpointPayerResponsibility=PayerResponsibilities.Scope", got[0].ReturnedBy)
	assert.Equal(t, "DescribeVpcEndpoints", got[1].ReadBy)
	assert.Equal(t, "ModifyVpcEndpointPayerResponsibility", got[1].ReturnedBy)
}

func TestCanSetExcludesReadsAndDeletes(t *testing.T) {
	assert.True(t, canSet(OpTypes{OpTypeUpdate}, "PutWidgetConfig"))
	assert.True(t, canSet(OpTypes{OpTypeCreate, OpTypeDelete}, "ChangeWidget"))
	assert.False(t, canSet(OpTypes{OpTypeList}, "ListWidgets"))
	assert.False(t, canSet(OpTypes{OpTypeDelete}, "DeleteWidget"))
}

// TestCreateOnlyFollowsRenames: UpdateThing sends Mode as ThingMode, renamed to
// Mode, so Mode is mutable though only Create has a member named `Mode`.
func TestCreateOnlyFollowsRenames(t *testing.T) {
	m := thingModel(t, true)
	in := &ControllerInputs{
		Config: &generatorConfig{Resources: map[string]resourceConfig{
			"Thing": {Renames: resourceRenames{Operations: map[string]operationRenames{
				"UpdateThing": {InputFields: map[string]string{"ThingMode": "Mode"}},
			}}},
		}},
		UsedOps: map[string]map[string]bool{"thing": {"CreateThing": true, "UpdateThing": true}},
	}
	f := Finding{Kind: "Thing", Class: ClassSpecField, Subject: "Mode", NewSincePin: true, Evidence: "CreateThing"}
	assert.False(t, createOnly(m, in, nil, nil, f), "renamed on UpdateThing")

	in.Config = &generatorConfig{}
	assert.True(t, createOnly(m, in, nil, nil, f), "without the rename, ThingMode is another field")

	f.SDKPaths = "UpdateThing=ThingMode"
	assert.False(t, createOnly(m, in, nil, nil, f), "a recorded SDK path on UpdateThing")
}

// serverDefaultModel has a Widget with Create, Update, a Get returning Color,
// and a ListWidgets read that does not return it.
func serverDefaultModel(t *testing.T) *SmithyModel {
	t.Helper()
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#CreateWidgetInput"}},
		"demo#CreateWidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#UpdateWidgetInput"}},
		"demo#UpdateWidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
		"demo#GetWidgetOutput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#DescribeWidgetHistory": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#ListWidgets": {"type": "operation", "input": {"target": "demo#ListWidgetsInput"},
			"output": {"target": "demo#ListWidgetsOutput"}},
		"demo#ListWidgetsInput": {"type": "structure", "members": {"NextToken": {"target": "smithy.api#String"}}},
		"demo#ListWidgetsOutput": {"type": "structure", "members": {"NextToken": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)
	return m
}

func colorFinding() []Finding {
	return []Finding{{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true,
		Evidence: "CreateWidget,UpdateWidget"}}
}

// serverDefaults runs annotateFields, then markServerDefaults, as
// findingsWithCodegen does around reconcileWithCodegen.
func serverDefaults(t *testing.T, in *ControllerInputs, findings []Finding) []Finding {
	t.Helper()
	return markServerDefaults(in, nil, annotateFields(serverDefaultModel(t), in, findings))
}

// TestMarkServerDefaultsFlagsServerDefault: a new Spec field the controller's
// read returns may be filled in by the service, so existing resources would
// show a delta after the upgrade. Regeneration alone is not enough.
func TestMarkServerDefaultsFlagsServerDefault(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
		"widget": {"CreateWidget": true, "UpdateWidget": true, "GetWidget": true}}}

	annotated := annotateFields(serverDefaultModel(t), in, colorFinding())
	assert.Equal(t, workNone, annotated[0].Work, "annotateFields leaves it to markServerDefaults")

	got := markServerDefaults(in, nil, annotated)
	require.Len(t, got, 1)
	assert.Equal(t, "GetWidget", got[0].ReadBy)
	assert.Equal(t, workServerDefault, got[0].Work)
	assert.True(t, got[0].ServerDefault)
	assert.Equal(t, serverDefaultDetail, got[0].Detail)
	assert.NotContains(t, got[0].Detail, "GetWidget", "the rendered bullet already names the read")
	assert.Less(t, strings.Index(got[0].Detail, "compare.is_ignored"), strings.Index(got[0].Detail, "late_initialize"),
		"Update runs before late initialization, so is_ignored comes first")
	reason, ok := needsWork(got[0])
	assert.True(t, ok)
	assert.Equal(t, got[0].Detail, reason)
	assert.Equal(t, "server-default", workServerDefault.name())
}

// TestMarkServerDefaultsNeedsACalledRead: a read the controller does not call
// cannot produce the delta, when the controller is known to call another read,
// unless regeneration makes sdkFind call it (a new ReadOne replaces the
// ReadMany called today).
func TestMarkServerDefaultsNeedsACalledRead(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
		"widget": {"CreateWidget": true, "UpdateWidget": true, "ListWidgets": true}}}
	finding := colorFinding()
	finding[0].Evidence = "CreateWidget,GetWidget,UpdateWidget"
	view := func(read string) *codegenView {
		return &codegenView{latest: codegenCRDs{"widget": {Kind: "Widget", Read: read,
			Ops: []string{"CreateWidget", "GetWidget", "ListWidgets", "UpdateWidget"}}}}
	}

	for name, v := range map[string]*codegenView{"no view": nil, "codegen keeps the list": view("ListWidgets"),
		"custom find": view("")} {
		got := markServerDefaults(in, v, annotateFields(serverDefaultModel(t), in, finding))
		require.Equal(t, "GetWidget", got[0].ReadBy, name)
		assert.Equal(t, workNone, got[0].Work, name)
		assert.Empty(t, got[0].Detail, name)
	}

	got := markServerDefaults(in, view("GetWidget"), annotateFields(serverDefaultModel(t), in, finding))
	assert.Equal(t, workServerDefault, got[0].Work, "regenerated sdkFind calls GetWidget")
}

// TestMarkServerDefaultsWithoutUsedOps: when the controller's calls are
// unknown, any read counts, so missing data cannot mean regeneration.
func TestMarkServerDefaultsWithoutUsedOps(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}}
	finding := colorFinding()
	finding[0].Evidence = "CreateWidget,GetWidget,UpdateWidget"

	got := serverDefaults(t, in, finding)
	assert.Equal(t, workServerDefault, got[0].Work)
}

// TestMarkServerDefaultsWithoutACalledRead: scanUsedOps can miss reads made
// through helpers, so a package with no read at all among its calls counts as
// unknown too.
func TestMarkServerDefaultsWithoutACalledRead(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
		"widget": {"CreateWidget": true, "UpdateWidget": true}}}
	finding := colorFinding()
	finding[0].Evidence = "CreateWidget,GetWidget,UpdateWidget"

	got := serverDefaults(t, in, finding)
	require.Equal(t, "GetWidget", got[0].ReadBy)
	assert.Equal(t, workServerDefault, got[0].Work)
}

// TestMarkServerDefaultsKeepsOtherWork: work already found is kept, and the
// mark and Detail carry the hazard, so the gates see it whatever the Work
// (is_immutable allows nil to a value, so it does not remove the delta). Status
// fields are not affected. The Status field is Name, not Color: a Status Color
// would be folded into the Spec Color by foldReadBacks.
func TestMarkServerDefaultsKeepsOtherWork(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
		"widget": {"CreateWidget": true, "GetWidget": true}}}

	got := serverDefaults(t, in, []Finding{
		{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true, Evidence: "CreateWidget"},
		{Kind: "Widget", Class: ClassStatusField, Subject: "Name", NewSincePin: true, Evidence: "GetWidget"},
	})
	require.Len(t, got, 2)
	assert.Equal(t, workCreateOnly, got[0].Work, "only Create sends it, so it still needs is_immutable")
	assert.True(t, got[0].ServerDefault)
	assert.Equal(t, createOnlyDetail+"; "+serverDefaultDetail, got[0].Detail)
	assert.Contains(t, got[0].Detail, "late_initialize")
	assert.Equal(t, "GetWidget", got[1].ReadBy)
	assert.Equal(t, workNone, got[1].Work)
	assert.False(t, got[1].ServerDefault)
	assert.Empty(t, got[1].Detail)
}

// TestMarkServerDefaultsSkipsNotGeneratedAndPreexisting: a field codegen does
// not add is not in the CRD, so it cannot show a delta; a field that predates
// the generation pin is not this upgrade's change.
func TestMarkServerDefaultsSkipsNotGeneratedAndPreexisting(t *testing.T) {
	in := &ControllerInputs{Config: &generatorConfig{}}
	read := "GetWidget"
	got := markServerDefaults(in, nil, []Finding{
		{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true, ReadBy: read,
			Work: workNotGenerated, Detail: "regeneration does not add it"},
		{Kind: "Widget", Class: ClassSpecField, Subject: "Size", ReadBy: read},
	})
	assert.Equal(t, workNotGenerated, got[0].Work)
	assert.False(t, got[0].ServerDefault)
	assert.Equal(t, "regeneration does not add it", got[0].Detail)
	assert.Equal(t, workNone, got[1].Work)
	assert.False(t, got[1].ServerDefault)
	assert.Empty(t, got[1].Detail)
}

func TestServerDefaultReadParsesRoleEntries(t *testing.T) {
	in := &ControllerInputs{UsedOps: map[string]map[string]bool{"widget": {"GetWidget": true}}}
	assert.True(t, serverDefaultRead(in, nil, Finding{Kind: "Widget", ReadBy: "DescribeWidgetHistory,GetWidget"}))
	assert.True(t, serverDefaultRead(in, nil, Finding{Kind: "Widget", ReadBy: "DescribeWidgetHistory,GetWidget=Widget.Colour",
		SDKPaths: "GetWidget=Widget.Colour"}), "a recorded SDK path is one codegen fills Spec from")
	assert.False(t, serverDefaultRead(in, nil, Finding{Kind: "Widget", ReadBy: "DescribeWidgetHistory,GetWidget=Entries.Color"}),
		"a nested member matched by name only")
	assert.False(t, serverDefaultRead(in, nil, Finding{Kind: "Widget", ReadBy: "DescribeWidgetHistory"}))
	assert.False(t, serverDefaultRead(in, nil, Finding{Kind: "Widget"}))
}

// TestMarkServerDefaultsIgnoresNestedSameName: a read that returns another,
// nested member named like the field (an `Entries[].Color`) is not a read-back,
// because codegen fills Spec only from a top-level member or the resource
// wrapper.
func TestMarkServerDefaultsIgnoresNestedSameName(t *testing.T) {
	m, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
		"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
		"demo#WidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
		"demo#GetWidgetOutput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Entries": {"target": "demo#EntryList"},
			"Other": {"target": "demo#Entry"}}},
		"demo#EntryList": {"type": "list", "member": {"target": "demo#Entry"}},
		"demo#Entry": {"type": "structure", "members": {"Color": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)
	in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
		"widget": {"CreateWidget": true, "UpdateWidget": true, "GetWidget": true}}}

	got := markServerDefaults(in, nil, annotateFields(m, in, colorFinding()))
	require.Len(t, got, 1)
	assert.Equal(t, "GetWidget=Entries.Color", got[0].ReadBy)
	assert.Equal(t, workNone, got[0].Work)
	assert.Empty(t, got[0].Detail)
}

// TestFindingsWithCodegenRunsServerDefaultsLast: the server-default pass runs
// after reconcileWithCodegen, so a field codegen does not add stays
// not-generated even though a called read returns it, and one codegen adds
// gets server-default.
func TestFindingsWithCodegenRunsServerDefaultsLast(t *testing.T) {
	baseline, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#CreateWidgetInput"}},
		"demo#CreateWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
		"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#CreateWidgetInput"}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
		"demo#GetWidgetOutput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)
	latest, err := LoadSmithyModel([]byte(`{"shapes": {
		"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#CreateWidgetInput"}},
		"demo#CreateWidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"},
			"Hidden": {"target": "smithy.api#String"}}},
		"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#CreateWidgetInput"}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
		"demo#GetWidgetOutput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"},
			"Hidden": {"target": "smithy.api#String"}}}
	}}`))
	require.NoError(t, err)
	in := codegenFixtureInputs("")
	// UpdateWidget sends both fields, so neither is create-only.
	in.UsedOps = map[string]map[string]bool{"widget": {"CreateWidget": true, "GetWidget": true, "UpdateWidget": true}}
	pin := &codegenCRD{Kind: "Widget", Spec: map[string]string{"name": "Name"}, Status: map[string]string{},
		Ops: []string{"CreateWidget", "GetWidget", "UpdateWidget"}, Create: "CreateWidget"}
	gen := *pin
	gen.Spec = map[string]string{"name": "Name", "color": "Color"}
	view := &codegenView{pin: codegenCRDs{"widget": pin}, latest: codegenCRDs{"widget": &gen}}

	got := findingsWithCodegen(latest, baseline, in, view)
	spec := map[string]Finding{}
	for _, f := range got {
		if f.Class == ClassSpecField {
			spec[f.Subject] = f
		}
	}
	require.Contains(t, spec, "Color")
	require.Contains(t, spec, "Hidden")
	assert.Equal(t, "GetWidget", spec["Color"].ReadBy)
	assert.Equal(t, workServerDefault, spec["Color"].Work)
	assert.Equal(t, "GetWidget", spec["Hidden"].ReadBy)
	assert.Equal(t, workNotGenerated, spec["Hidden"].Work)
	assert.False(t, spec["Hidden"].ServerDefault)
	assert.NotContains(t, spec["Hidden"].Detail, "late_initialize")

	// And so the findings block says.
	lines := map[string]findingsblock.Line{}
	for _, l := range blockLines(got) {
		if l.Class == "spec-field" {
			lines[l.Subject] = l
		}
	}
	assert.Equal(t, findingsblock.Line{Class: "spec-field", Kind: "Widget", Subject: "Color",
		Bucket: findingsblock.BucketNeedsConfig, Work: "server-default", ServerDefault: true}, lines["Color"])
	assert.Equal(t, findingsblock.Line{Class: "spec-field", Kind: "Widget", Subject: "Hidden",
		Bucket: findingsblock.BucketNeedsConfig, Work: "not-generated"}, lines["Hidden"])
}

// TestFindingsWithCodegenMarksCodegenOnlyFields: a field only code-generator
// reports (the on-disk CRD lacks its parent, so no producer does) gets its
// roles from the operations codegen maps, so a read returning it still marks it.
func TestFindingsWithCodegenMarksCodegenOnlyFields(t *testing.T) {
	model := func(cfg string) *SmithyModel {
		m, err := LoadSmithyModel([]byte(`{"shapes": {
			"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
			"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
			"demo#WidgetInput": {"type": "structure", "members": {
				"Name": {"target": "smithy.api#String"}, "Cfg": {"target": "demo#Cfg"}}},
			"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
				"output": {"target": "demo#GetWidgetOutput"}},
			"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},
			"demo#GetWidgetOutput": {"type": "structure", "members": {
				"Name": {"target": "smithy.api#String"}, "Cfg": {"target": "demo#Cfg"}}},
			"demo#Cfg": {"type": "structure", "members": ` + cfg + `}
		}}`))
		require.NoError(t, err)
		return m
	}
	baseline := model(`{"A": {"target": "smithy.api#String"}}`)
	latest := model(`{"A": {"target": "smithy.api#String"}, "B": {"target": "smithy.api#String"}}`)
	in := codegenFixtureInputs("")
	in.UsedOps = map[string]map[string]bool{"widget": {"CreateWidget": true, "GetWidget": true, "UpdateWidget": true}}
	pin := &codegenCRD{Kind: "Widget", Spec: map[string]string{"name": "Name", "cfg": "Cfg", "cfg.a": "Cfg.A"},
		Status: map[string]string{}, Ops: []string{"CreateWidget", "GetWidget", "UpdateWidget"},
		Create: "CreateWidget", Read: "GetWidget"}
	gen := *pin
	gen.Spec = map[string]string{"name": "Name", "cfg": "Cfg", "cfg.a": "Cfg.A", "cfg.b": "Cfg.B"}
	view := &codegenView{pin: codegenCRDs{"widget": pin}, latest: codegenCRDs{"widget": &gen}}

	got := findingsWithCodegen(latest, baseline, in, view)
	var b *Finding
	for i := range got {
		if got[i].Class == ClassSpecField && got[i].Subject == "Cfg.B" {
			b = &got[i]
		}
	}
	require.NotNil(t, b, "%+v", got)
	assert.Equal(t, codegenEvidence, b.Evidence)
	assert.Equal(t, "GetWidget", b.ReadBy)
	assert.Equal(t, "CreateWidget,UpdateWidget", b.SetBy)
	assert.Equal(t, workServerDefault, b.Work)
	assert.True(t, b.ServerDefault)
}

func TestServerDefaultShare(t *testing.T) {
	marked, spec := serverDefaultShare([]Finding{
		{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true, Work: workServerDefault, ServerDefault: true},
		{Kind: "Widget", Class: ClassSpecField, Subject: "Mode", NewSincePin: true, Work: workCreateOnly, ServerDefault: true},
		{Kind: "Widget", Class: ClassSpecField, Subject: "Size", NewSincePin: true},
		{Kind: "Widget", Class: ClassSpecField, Subject: "Old", ServerDefault: true},
		{Kind: "Widget", Class: ClassStatusField, Subject: "State", NewSincePin: true},
	})
	assert.Equal(t, 2, marked)
	assert.Equal(t, 3, spec, "only actionable Spec fields count")
}

// TestMarkServerDefaultsReadShapes: the read-backs codegen copies into Spec are
// marked: one under the resource wrapper, one at a recorded SDK path (a
// rename), and one from a GetAttributes-style read.
func TestMarkServerDefaultsReadShapes(t *testing.T) {
	const input = `"demo#CreateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
		"demo#UpdateWidget": {"type": "operation", "input": {"target": "demo#WidgetInput"}},
		"demo#GetWidgetInput": {"type": "structure", "members": {"Name": {"target": "smithy.api#String"}}},`
	for _, tc := range []struct {
		name, shapes, read string
		finding            Finding
		used               string
	}{{
		name: "resource wrapper",
		shapes: input + `
		"demo#WidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#GetWidgetOutput"}},
		"demo#GetWidgetOutput": {"type": "structure", "members": {"Widget": {"target": "demo#WidgetInput"}}}`,
		finding: colorFinding()[0], used: "GetWidget", read: "GetWidget",
	}, {
		name: "recorded SDK path",
		shapes: input + `
		"demo#WidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Colour": {"target": "smithy.api#String"}}},
		"demo#GetWidget": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#WidgetInput"}}`,
		finding: Finding{Kind: "Widget", Class: ClassSpecField, Subject: "Color", NewSincePin: true,
			Evidence: "CreateWidget,UpdateWidget", SDKPaths: "CreateWidget=Colour,GetWidget=Colour,UpdateWidget=Colour"},
		used: "GetWidget", read: "GetWidget=Colour",
	}, {
		name: "GetAttributes",
		shapes: input + `
		"demo#WidgetInput": {"type": "structure", "members": {
			"Name": {"target": "smithy.api#String"}, "Color": {"target": "smithy.api#String"}}},
		"demo#GetWidgetAttributes": {"type": "operation", "input": {"target": "demo#GetWidgetInput"},
			"output": {"target": "demo#WidgetInput"}}`,
		finding: colorFinding()[0], used: "GetWidgetAttributes", read: "GetWidgetAttributes",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := LoadSmithyModel([]byte(`{"shapes": {` + tc.shapes + `}}`))
			require.NoError(t, err)
			in := &ControllerInputs{Config: &generatorConfig{}, UsedOps: map[string]map[string]bool{
				"widget": {"CreateWidget": true, "UpdateWidget": true, tc.used: true}}}
			got := markServerDefaults(in, nil, annotateFields(m, in, []Finding{tc.finding}))
			require.Len(t, got, 1)
			assert.Equal(t, tc.read, got[0].ReadBy)
			assert.Equal(t, workServerDefault, got[0].Work)
			assert.True(t, got[0].ServerDefault)
		})
	}
}
