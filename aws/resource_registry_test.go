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

// genericNames are the generic resource types the registry makes of driverTypes, each of which the
// driver lists and deletes and whose resources carry tags.
func genericNames(t *testing.T, driverTypes ...string) []string {
	t.Helper()
	t.Setenv(clouddriver.EnvVar("aws"), "/bin/true")
	var types []clouddriver.Type
	for _, typ := range driverTypes {
		types = append(types, clouddriver.Type{Type: typ, Methods: []string{"list", "get", "delete"}, ScopeKinds: []string{"region"}, Taggable: true})
	}
	var names []string
	for _, typ := range generic(types) {
		name, _ := typ.Names()
		names = append(names, name)
	}
	return names
}

// A driver type gets a generic resource type only when the driver lists and deletes it and none of
// cloud-nuke's own types lists its resources as its own: by its driver type, by AlsoList, or under
// another driver type, as a DB subnet group RDS, DocumentDB and Neptune share. One whose name another
// type has is left out.
func TestGenericTypesAreTheDriverTypesNoOwnTypeLists(t *testing.T) {
	got := genericNames(t,
		"AWS::EC2::ClientVpnEndpoint",
		"AWS::EC2::VPC",
		"AWS::ElastiCache::CacheCluster",
		"AWS::Rds::ParameterGroup",
		"AWS::SecurityHub::Hub",
		"AWS::Route53::HealthCheck",
		"AWS::Lambda::Layer",
	)
	assert.Equal(t, []string{"ec2-client-vpn-endpoint", "route53-health-check"}, got)
}

// RDS's API serves DocumentDB and Neptune too, and cloud-nuke's own code lists their instances,
// clusters, global clusters and DB parameter groups as RDS ones, so their config sections govern them,
// and no generic type lists them again. The DB subnet groups and the event subscriptions the three
// services share are listed once, by rds-subnet-group and the generic rds-event-subscription. Cluster
// parameter groups, which no type of cloud-nuke's own lists, keep their generic types.
func TestDocumentDBAndNeptuneResourcesAreListedAsRDSOnes(t *testing.T) {
	assert.Equal(t, []string{"rds-db-cluster-parameter-group", "rds-event-subscription", "doc-db-db-cluster-parameter-group", "neptune-db-cluster-parameter-group"}, genericNames(t,
		"AWS::RDS::DBInstance", "AWS::RDS::DBCluster", "AWS::RDS::GlobalCluster", "AWS::RDS::DBSubnetGroup", "AWS::RDS::DBParameterGroup", "AWS::RDS::DBClusterParameterGroup", "AWS::RDS::EventSubscription",
		"AWS::DocDB::DBInstance", "AWS::DocDB::DBCluster", "AWS::DocDB::GlobalCluster", "AWS::DocDB::DBSubnetGroup", "AWS::DocDB::DBClusterParameterGroup",
		"AWS::Neptune::DBInstance", "AWS::Neptune::DBCluster", "AWS::Neptune::GlobalCluster", "AWS::Neptune::DBSubnetGroup", "AWS::Neptune::DBParameterGroup", "AWS::Neptune::DBClusterParameterGroup", "AWS::Neptune::EventSubscription",
	))
}

// A type cloud-nuke's own types only delete along with their own, such as a transit gateway's
// attachments, keeps its generic type, so one left on its own is still deleted. Before, each type an
// option named counted as covered, and none of these had a generic type. A type that is another's own,
// such as an Elastic IP, and one listed under another type stay out.
func TestTypesOnlyDeletedAsDependentsKeepTheirGenericTypes(t *testing.T) {
	before := []string{
		"AWS::EC2::TransitGatewayAttachment",
		"AWS::EC2::TransitGatewayConnect",
		"AWS::EC2::VPNGateway",
		"AWS::EFS::AccessPoint",
		"AWS::EKS::FargateProfile",
		"AWS::EKS::Nodegroup",
		"AWS::ElasticBeanstalk::Environment",
		"AWS::IAM::VirtualMFADevice",
		"AWS::Kinesis::StreamConsumer",
		"AWS::SageMaker::App",
		"AWS::SageMaker::InferenceComponent",
		"AWS::SageMaker::MlflowTrackingServer",
		"AWS::SageMaker::Space",
		"AWS::SageMaker::UserProfile",
		"AWS::VpcLattice::ServiceNetworkResourceAssociation",
		"AWS::VpcLattice::ServiceNetworkServiceAssociation",
		"AWS::VpcLattice::ServiceNetworkVpcAssociation",
		"AWS::EC2::EIP",
		"AWS::EC2::Instance",
		"AWS::IAM::InstanceProfile",
		"AWS::EFS::FileSystem",
		"AWS::Macie::Member",
		"AWS::Lambda::Layer",
	}
	after := []string{
		"ec2-transit-gateway-attachment",
		"ec2-transit-gateway-connect",
		"ec2-vpn-gateway",
		"efs-access-point",
		"eks-fargate-profile",
		"eks-nodegroup",
		"elastic-beanstalk-environment",
		"iam-virtual-mfa-device",
		"kinesis-stream-consumer",
		"sage-maker-app",
		"sage-maker-inference-component",
		"sage-maker-mlflow-tracking-server",
		"sage-maker-space",
		"sage-maker-user-profile",
		"vpc-lattice-service-network-resource-association",
		"vpc-lattice-service-network-service-association",
		"vpc-lattice-service-network-vpc-association",
	}
	assert.Equal(t, after, genericNames(t, before...))
}

// With a driver, a type moved to it lists its driver types through it, so no generic type takes them
// though nativeDriverTypes does not name them. What it only deletes along with them is not its own.
func TestAMovedTypeListsAndDeletesThroughTheDriver(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "/bin/true")
	covers := map[string][]string{}
	for _, r := range append(globalResources(), regionalResources()...) {
		if d, ok := r.(interface{ DriverTypes() []string }); ok {
			covers[r.ResourceName()] = d.DriverTypes()
		}
	}
	assert.Equal(t, []string{"AWS::KMS::Key"}, covers["kms-customer-key"])
	assert.Equal(t, []string{"AWS::EC2::NetworkInterface"}, covers["network-interface"])
	assert.Equal(t, []string{"AWS::SecurityHub::Hub"}, covers["security-hub"])
	assert.Equal(t, []string{"AWS::Macie::Session"}, covers["macie-member"])
	assert.Equal(t, []string{"AWS::EC2::PlacementGroup"}, covers["ec2-placement-groups"])
	assert.Equal(t, []string{"AWS::RDS::DBInstance", "AWS::DocDB::DBInstance", "AWS::Neptune::DBInstance"}, covers["rds-instance"])
	assert.Equal(t, []string{"AWS::RDS::DBCluster", "AWS::DocDB::DBCluster", "AWS::Neptune::DBCluster"}, covers["rds-cluster"])
	assert.Equal(t, []string{"AWS::RDS::GlobalCluster", "AWS::DocDB::GlobalCluster", "AWS::Neptune::GlobalCluster"}, covers["rds-global-cluster"])
	assert.Equal(t, []string{"AWS::RDS::DBParameterGroup", "AWS::Neptune::DBParameterGroup"}, covers["rds-parameter-group"])
	assert.Empty(t, nativeDriverTypes)
}
