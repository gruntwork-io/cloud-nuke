package aws

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/aws/resources"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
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
	globalResources := getRegisteredGlobalResources(nil)
	regionalResources := getRegisteredRegionalResources(nil)
	allResources := GetAllRegisteredResources()

	assert.Greater(t, len(globalResources), 0, "should have global resources")
	assert.Greater(t, len(regionalResources), 0, "should have regional resources")
	assert.Equal(t, len(globalResources)+len(regionalResources), len(allResources),
		"total resources should equal global + regional")
}

func TestRegisteredResources_GlobalContainsExpectedResources(t *testing.T) {
	globalResources := getRegisteredGlobalResources(nil)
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
	regionalResources := getRegisteredRegionalResources(nil)
	names := make([]string, len(regionalResources))
	for i, r := range regionalResources {
		names[i] = r.ResourceName()
	}

	// Spot-check some common regional resources
	assert.Contains(t, names, "ec2")
	assert.Contains(t, names, "lambda")
	assert.Contains(t, names, "vpc")
}

// A moved type whose cloud-nuke code filters on its own tags keeps that code where the driver reports
// no tags for its type, since through the driver no tag, cloud-nuke-excluded among them, could keep
// one of its resources, as for an EventBridge schedule, a Macie session or a launch template whose
// driver type reports none, or a CloudWatch alarm, whose composite alarms have tags while the metric
// alarms its AlsoList names report none. A type whose code reads no tags, such as a launch configuration, an
// EventBridge archive, whose tags AWS refuses to read, and a Lambda layer version, filtered on its
// layer's tags, move all the same, as does a type the driver reports tags for.
func TestATypeFilteredOnTagsTheDriverDoesNotReportKeepsItsOwnCode(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "")
	own := map[string]reflect.Type{}
	for _, r := range getRegisteredRegionalResources(nil) {
		own[r.ResourceName()] = reflect.TypeOf(r)
	}
	typ := func(name string, taggable bool) clouddriver.Type {
		return clouddriver.Type{Type: name, ScopeKinds: []string{"region"}, Methods: []string{"list", "get", "delete"}, Taggable: taggable}
	}
	clouddrivertest.UseTypes(t, []clouddriver.Type{
		typ("AWS::Scheduler::Schedule", false),
		typ("AWS::Macie::Session", false),
		typ("AWS::EC2::LaunchTemplate", false),
		typ("AWS::AutoScaling::LaunchConfiguration", false),
		typ("AWS::Events::Archive", false),
		typ("AWS::Lambda::LayerVersion", false),
		typ("AWS::Lambda::Layer", true),
		typ("AWS::Events::Rule", true),
		typ("AWS::EC2::Instance", true),
		typ("AWS::CloudWatch::CompositeAlarm", true),
		typ("AWS::CloudWatch::Alarm", false),
	})
	cfg, _ := standIn(t, nil)
	types, err := resources.DriverTypes(context.Background(), cfg)
	require.NoError(t, err)
	want := map[string]bool{
		"event-bridge-schedule": true,
		"cloudwatch-alarm":      true,
		"macie-member":          true,
		"launch-template":       true,
		"launch-configuration":  false,
		"event-bridge-archive":  false,
		"lambda-layer":          false,
		"event-bridge-rule":     false,
		"ec2":                   false,
	}
	kept := map[string]bool{}
	for _, r := range getRegisteredRegionalResources(types) {
		if _, ok := want[r.ResourceName()]; ok {
			kept[r.ResourceName()] = reflect.TypeOf(r) == own[r.ResourceName()]
		}
	}
	assert.Equal(t, want, kept)
}

// eip keeps cloud-nuke's own code unless the driver both lists and gets the instances, VPCs and Elastic
// IP associations it reads to judge whether AWS would refuse a release, since through the driver it
// would fail every release that needs one, which cloud-nuke's own code sends.
func TestAnElasticIPKeepsItsOwnCodeWithoutWhatItsReleaseReads(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "")
	own := reflect.TypeOf(resources.NewEIPAddresses())
	typ := func(name string, methods ...string) clouddriver.Type {
		return clouddriver.Type{Type: name, ScopeKinds: []string{"region"}, Methods: methods, Taggable: true}
	}
	all := []clouddriver.Type{
		typ("AWS::EC2::EIP", "list", "get", "delete"),
		typ("AWS::EC2::Instance", "list", "get", "delete"),
		typ("AWS::EC2::VPC", "list", "get", "delete"),
		typ("AWS::EC2::EIPAssociation", "list", "get", "delete"),
	}
	for _, c := range []struct {
		types []clouddriver.Type
		kept  bool
	}{
		{all, false},
		{all[:3], true},
		{append(all[:3:3], typ("AWS::EC2::EIPAssociation", "list")), true},
	} {
		clouddrivertest.UseTypes(t, c.types)
		cfg, _ := standIn(t, nil)
		types, err := resources.DriverTypes(context.Background(), cfg)
		require.NoError(t, err)
		registered := getRegisteredRegionalResources(types)
		i := slices.IndexFunc(registered, func(r resources.AwsResource) bool { return r.ResourceName() == "eip" })
		require.GreaterOrEqual(t, i, 0)
		assert.Equal(t, c.kept, reflect.TypeOf(registered[i]) == own, "with %d types", len(c.types))
	}
}

// A moved type keeps cloud-nuke's own code unless the driver both lists and deletes its driver type
// and each type its AlsoList names, since through the driver some of its resources could otherwise not
// be found or deleted: a type the driver only reads, one it does not describe, and one whose AlsoList
// names a type it does not describe keep their own code, and so does a type NativeWhen wraps, such as
// security-group. A type the driver lists and deletes moves.
func TestATypeTheDriverCannotListAndDeleteKeepsItsOwnCode(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("aws"), "")
	own := map[string]reflect.Type{}
	for _, r := range getRegisteredRegionalResources(nil) {
		own[r.ResourceName()] = reflect.TypeOf(r)
	}
	typ := func(name string, methods ...string) clouddriver.Type {
		return clouddriver.Type{Type: name, ScopeKinds: []string{"region"}, Methods: methods, Taggable: true}
	}
	clouddrivertest.UseTypes(t, []clouddriver.Type{
		typ("AWS::Lambda::Function", "list", "get"),
		typ("AWS::CloudWatch::CompositeAlarm", "list", "get", "delete"),
		typ("AWS::EC2::SecurityGroup", "list", "get"),
		typ("AWS::CertificateManager::Certificate", "list", "get", "delete"),
		typ("AWS::Events::Rule", "list", "get", "delete"),
	})
	cfg, _ := standIn(t, nil)
	types, err := resources.DriverTypes(context.Background(), cfg)
	require.NoError(t, err)
	want := map[string]bool{
		"lambda":            true,
		"cloudwatch-alarm":  true,
		"security-group":    true,
		"sns-topic":         true,
		"acm":               false,
		"event-bridge-rule": false,
	}
	kept := map[string]bool{}
	for _, r := range getRegisteredRegionalResources(types) {
		if _, ok := want[r.ResourceName()]; ok {
			kept[r.ResourceName()] = reflect.TypeOf(r) == own[r.ResourceName()]
		}
	}
	assert.Equal(t, want, kept)
}
