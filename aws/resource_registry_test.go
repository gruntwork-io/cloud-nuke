package aws

import (
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAllRegisteredResources_NonEmpty(t *testing.T) {
	resources := GetAllRegisteredResources()
	require.NotEmpty(t, resources, "registered resources should not be empty")
}

func TestGetAllRegisteredResources_AllHaveResourceName(t *testing.T) {
	resources := GetAllRegisteredResources()
	for _, r := range resources {
		name := (*r).ResourceName()
		assert.NotEmpty(t, name, "every registered resource must have a non-empty ResourceName()")
	}
}

func TestGetAllRegisteredResources_NoDuplicateNames(t *testing.T) {
	resources := GetAllRegisteredResources()
	seen := make(map[string]bool)
	for _, r := range resources {
		name := (*r).ResourceName()
		assert.False(t, seen[name], "duplicate resource name found: %s", name)
		seen[name] = true
	}
}

func TestRegisteredResources_GlobalAndRegionalCounts(t *testing.T) {
	globalResources := getRegisteredGlobalResources()
	regionalResources := getRegisteredRegionalResources()
	allResources := GetAllRegisteredResources()

	assert.Greater(t, len(globalResources), 0, "should have global resources")
	assert.Greater(t, len(regionalResources), 0, "should have regional resources")
	assert.Equal(t, len(globalResources)+len(regionalResources), len(allResources),
		"total resources should equal global + regional")
}

func TestRegisteredResources_GlobalContainsExpectedResources(t *testing.T) {
	globalResources := getRegisteredGlobalResources()
	names := make([]string, len(globalResources))
	for i, r := range globalResources {
		names[i] = r.ResourceName()
	}

	// IAM resources should be in global list
	assert.Contains(t, names, "iam-user")
	assert.Contains(t, names, "iam-role")
	assert.Contains(t, names, "iam-policy")
	// S3 should be in global list
	assert.Contains(t, names, "s3")
}

func TestRegisteredResources_RegionalContainsExpectedResources(t *testing.T) {
	regionalResources := getRegisteredRegionalResources()
	names := make([]string, len(regionalResources))
	for i, r := range regionalResources {
		names[i] = r.ResourceName()
	}

	// Spot-check some common regional resources
	assert.Contains(t, names, "ec2")
	assert.Contains(t, names, "lambda")
	assert.Contains(t, names, "vpc")
}

// A driver type gets a generic resource type only when the driver lists and deletes it and none of
// cloud-nuke's own types covers it: by listing it, deleting it along with what it lists, or deleting
// it through cloud-nuke's own code. One whose name another type has is left out.
func TestGenericTypesAreTheDriverTypesNoOwnTypeCovers(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "/bin/true")
	both := []string{"list", "get", "delete"}
	var types []clouddriver.Type
	for _, typ := range []string{
		"AWS::EC2::ClientVpnEndpoint",
		"AWS::EC2::VPC",
		"AWS::ElastiCache::CacheCluster",
		"AWS::EC2::VPCGatewayAttachment",
		"AWS::Rds::ParameterGroup",
		"AWS::SecurityHub::Hub",
		"AWS::Route53::HealthCheck",
	} {
		types = append(types, clouddriver.Type{Type: typ, Methods: both, ScopeKinds: []string{"region"}, Taggable: true})
	}
	var got []string
	for _, typ := range generic(types) {
		got = append(got, typ.Type)
	}
	assert.Equal(t, []string{"AWS::EC2::ClientVpnEndpoint", "AWS::Route53::HealthCheck"}, got)
}

// With a driver, a type moved to it lists and deletes its driver types through it, so no generic type
// takes them though nativeDriverTypes no longer names them.
func TestAMovedTypeListsAndDeletesThroughTheDriver(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "/bin/true")
	covers := map[string][]string{}
	for _, r := range regionalResources() {
		if d, ok := r.(interface{ DriverTypes() []string }); ok {
			covers[r.ResourceName()] = d.DriverTypes()
		}
	}
	assert.Equal(t, []string{"AWS::KMS::Key"}, covers["kms-customer-key"])
	assert.NotContains(t, nativeDriverTypes, "AWS::KMS::Key")
	assert.Equal(t, []string{"AWS::EC2::NetworkInterface", "AWS::EC2::EIP", "AWS::EC2::Instance"}, covers["network-interface"])
	assert.NotContains(t, nativeDriverTypes, "AWS::EC2::NetworkInterface")
	assert.Equal(t, []string{"AWS::SecurityHub::Hub"}, covers["security-hub"])
	assert.NotContains(t, nativeDriverTypes, "AWS::SecurityHub::Hub")
	assert.Equal(t, []string{"AWS::Macie::Session", "AWS::Macie::Member"}, covers["macie-member"])
	assert.NotContains(t, nativeDriverTypes, "AWS::Macie::Session")
	assert.NotContains(t, nativeDriverTypes, "AWS::Macie::Member")
	assert.Equal(t, []string{"AWS::EC2::PlacementGroup"}, covers["ec2-placement-groups"])
	assert.NotContains(t, nativeDriverTypes, "AWS::EC2::PlacementGroup")
}
