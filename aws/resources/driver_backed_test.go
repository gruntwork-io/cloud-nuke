package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/pterm/pterm"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

var stands int

func driverBacked(t *testing.T, resources []clouddriver.Resource, r AwsResource, driverType string, opts ...DriverBackedOption) AwsResource {
	t.Helper()
	// The driver's AWS IDs end in the cloud's own identifier, which it reports as nativeId.
	for i := range resources {
		if resources[i].NativeID == "" {
			resources[i].NativeID = strings.SplitN(resources[i].ID, "/", 4)[3]
		}
	}
	clouddrivertest.Use(t, "aws", resources)
	// cloud-nuke starts one driver per account, so each stand-in gets an account of its own.
	stands++
	account := fmt.Sprintf("%012d", stands)
	driverAccount = func(context.Context, aws.Config) (string, error) { return account, nil }
	t.Cleanup(func() { driverAccount = accountOf })
	d := DriverBacked(r, driverType, opts...)
	d.Init(aws.Config{Region: "us-east-1"}, account)
	return d
}

func matching(re string) []config.Expression {
	return []config.Expression{{RE: *regexp.MustCompile(re)}}
}

func TestADriverBackedTypeIsTheSameTypeToAUser(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/keep", Type: typ, Scope: "us-east-1", Name: "keep", Tags: map[string]string{"team": "a"}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/other", Type: typ, Scope: "us-east-1", Name: "other", Tags: map[string]string{"team": "b"}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/refused", Type: typ, Scope: "us-east-1", Name: "refused", Tags: map[string]string{"team": "a"}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/default.mysql8.0", Type: typ, Scope: "us-east-1", Name: "default.mysql8.0", Tags: map[string]string{"team": "a"}, NotDeletableReason: "it is a default group"},
	}, NewRdsParameterGroup(), typ, SkipUndeletable())
	require.Equal(t, "rds-parameter-group", r.ResourceName())

	// The config's section for the type still decides what is deleted. A resource the driver says
	// AWS refuses to delete is left out, as cloud-nuke's own code leaves out default groups.
	cfg := config.Config{RDSParameterGroup: config.ResourceType{IncludeRule: config.FilterRule{Tags: map[string]config.Expression{"team": {RE: *regexp.MustCompile("^a$")}}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"keep", "refused"}, ids)

	// A delete refused for a dependency is a warning, as it is through cloud-nuke's own code, so it
	// fails neither the batch nor the run.
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "keep", results[0].Identifier)
	require.NoError(t, results[0].Error)
	require.ErrorContains(t, results[1].Error, "dependencyViolation")
	require.True(t, util.IsWarningError(results[1].Error))
}

func TestAResourceAWSRefusesToDeleteIsListedAndItsDeleteFails(t *testing.T) {
	const typ = "AWS::CloudFormation::Stack"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/arn-app", Type: typ, Scope: "us-east-1", Name: "app", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/arn-prod", Type: typ, Scope: "us-east-1", Name: "prod", Tags: map[string]string{}, NotDeletableReason: "its termination protection is on"},
	}, NewCloudFormationStacks(), typ, IdentifyByName())

	// cloud-nuke's own code lists a stack with termination protection and fails its delete, so a
	// driver-backed type does too.
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"app", "prod"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.Error(t, err)
	require.NoError(t, results[0].Error)
	require.ErrorContains(t, results[1].Error, "notDeletable")
}

func TestADriverBackedTypeFiltersOnTheDriversCreationTime(t *testing.T) {
	const typ = "AWS::CloudFormation::Stack"
	cutoff := time.Now().Add(-2 * time.Hour)
	old, recent := cutoff.Add(-time.Hour), time.Now()
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/arn-old", Type: typ, Scope: "us-east-1", Name: "old", CreatedAt: &old, Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/arn-new", Type: typ, Scope: "us-east-1", Name: "new", CreatedAt: &recent, Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/arn-undated", Type: typ, Scope: "us-east-1", Name: "undated", Tags: map[string]string{}, Deletable: true},
	}, NewCloudFormationStacks(), typ, IdentifyByName())

	// --older-than 2h: a resource with no creation time never matches, as in cloud-nuke's own code.
	cfg := config.Config{CloudFormationStack: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, ids)
	require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount(), "the undated one is counted, so the scan warns")
}

// A type NativeWhen wraps passes on what a time filter left out of the chosen resource, so the scan
// warns about it as it does for cloud-nuke's own code.
func TestNativeWhenCountsWhatATimeFilterLeftOut(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	// driverBacked starts the stand-in driver the wrapped type then lists through.
	driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/app", Type: typ, Scope: "us-east-1", Name: "app", Tags: map[string]string{}, Deletable: true},
	}, NewRdsParameterGroup(), typ)
	r := NativeWhen(NewRdsParameterGroup(), func(config.Config) bool { return false }, typ)
	r.Init(aws.Config{Region: "us-east-1"}, "")
	cutoff := time.Now().Add(-time.Hour)
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{RDSParameterGroup: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}})
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount())
}

func TestADriverBackedTypeFailsWhenTheDriverCouldNotReadItsRegion(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/app", Type: typ, Scope: "us-east-1", Name: "app", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/unreadable", Type: typ, Scope: "us-east-1", Tags: map[string]string{}},
	}, NewRdsParameterGroup(), typ, SkipUndeletable())

	// The region may hold resources the driver could not see, so the type fails rather than report
	// only part of it.
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorContains(t, err, "could not read")
}

func TestADeleteTheDriverDidNotAnswerFails(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/unanswered", Type: typ, Scope: "us-east-1", Name: "unanswered", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/odd", Type: typ, Scope: "us-east-1", Name: "odd", Tags: map[string]string{}, Deletable: true},
	}, NewRdsParameterGroup(), typ, SkipUndeletable())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.Error(t, err)
	require.ErrorContains(t, results[0].Error, "did not report")
	require.ErrorContains(t, results[1].Error, "pending")
}

func TestADeleteOfAResourceAlreadyGoneOrScheduledCountsAsDeleted(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/gone", Type: typ, Scope: "us-east-1", Name: "gone", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/scheduled", Type: typ, Scope: "us-east-1", Name: "scheduled", Tags: map[string]string{}, Deletable: true},
	}, NewRdsParameterGroup(), typ, SkipUndeletable())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 2)
	for _, res := range results {
		require.NoError(t, res.Error, res.Identifier)
	}
}

func TestADriverBackedTypeKeepsItsBatchSize(t *testing.T) {
	// A type whose own batch is smaller than the default, so a lost batch size shows.
	own := NewS3ObjectLambdaAccessPoints()
	require.Less(t, own.MaxBatchSize(), DefaultBatchSize)
	r := driverBacked(t, nil, own, "AWS::S3ObjectLambda::AccessPoint")
	require.Equal(t, own.MaxBatchSize(), r.MaxBatchSize())
}

func TestADriverBackedTypeReportsAStackByItsName(t *testing.T) {
	const typ = "AWS::CloudFormation::Stack"
	const arn = "arn:aws:cloudformation:us-east-1:123456789012:stack/"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/" + arn + "app/1", Type: typ, Scope: "us-east-1", Name: "app", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + typ + "/us-east-1/" + arn + "db/2", Type: typ, Scope: "us-east-1", Name: "db", Tags: map[string]string{}, Deletable: true},
	}, NewCloudFormationStacks(), typ, IdentifyByName())

	cfg := config.Config{CloudFormationStack: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^app$")}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"app"}, ids)

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, "app", results[0].Identifier)
	require.NoError(t, results[0].Error)
}

func TestADriverBackedTypeMatchesNamesWhereCloudNukesOwnCodeDoes(t *testing.T) {
	const eigw = "AWS::EC2::EgressOnlyInternetGateway"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + eigw + "/us-east-1/eigw-1", Type: eigw, Scope: "us-east-1", Tags: map[string]string{"Name": "web"}, Deletable: true},
		{ID: "aws/" + eigw + "/us-east-1/eigw-2", Type: eigw, Scope: "us-east-1", Tags: map[string]string{"Name": "db"}, Deletable: true},
	}, NewEgressOnlyInternetGateway(), eigw, NameFromTag("Name"))
	cfg := config.Config{EgressOnlyInternetGateway: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^web$")}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"eigw-1"}, ids, "an EC2 type is named by its Name tag")

	// A type with no name of its own, such as an ElastiCache parameter group, is named by its
	// identifier, the group's name.
	const pg = "AWS::ElastiCache::ParameterGroup"
	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + pg + "/us-east-1/web", Type: pg, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + pg + "/us-east-1/db", Type: pg, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
	}, NewElasticacheParameterGroups(), pg)
	cfg = config.Config{ElastiCacheParameterGroup: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^web$")}}}
	ids, err = r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"web"}, ids)
}

func TestAGlobalDriverBackedTypeListsTheGlobalScope(t *testing.T) {
	const typ = "AWS::Route53::CidrCollection"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/global/c-1", Type: typ, Scope: "global", Name: "edge", Tags: map[string]string{}, Deletable: true},
	}, NewRoute53CidrCollections(), typ, Global())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"c-1"}, ids)
}

func TestWithoutADriverATypeRunsCloudNukesOwnCode(t *testing.T) {
	t.Setenv("CLOUD_NUKE_DRIVER_AWS", "")
	own := NewRdsParameterGroup()
	require.Same(t, own, DriverBacked(own, "AWS::RDS::DBParameterGroup"))
}

// A delete carries the uid and creation time its list read, so the driver refuses a resource that
// was replaced by another of the same name since, rather than delete what the run never selected.
func TestADeleteExpectsTheResourceItsListRead(t *testing.T) {
	const typ = "AWS::IAM::Role"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	listed := clouddriver.Resource{ID: "aws/" + typ + "/global/app", NativeID: "app", Type: typ, Scope: "global", Name: "app", UID: "AROA1", CreatedAt: &at, Deletable: true}
	clouddrivertest.Use(t, "aws", []clouddriver.Resource{listed})
	stands++
	d, err := clouddriver.Open(context.Background(), clouddriver.Path("aws"), fmt.Sprintf("%012d", stands))
	require.NoError(t, err)

	replaced := listed
	replaced.UID = "AROA0"
	results, err := d.Delete(context.Background(), []clouddriver.Resource{replaced}, clouddriver.DeleteOptions{})
	require.NoError(t, err)
	require.Equal(t, "expectMismatch", results[0].Error.Kind, "a role recreated under the same name since the list")

	older := listed
	earlier := at.Add(-time.Hour)
	older.CreatedAt = &earlier
	results, err = d.Delete(context.Background(), []clouddriver.Resource{older}, clouddriver.DeleteOptions{})
	require.NoError(t, err)
	require.Equal(t, "expectMismatch", results[0].Error.Kind, "a role created at another time than the list read")

	results, err = d.Delete(context.Background(), []clouddriver.Resource{listed}, clouddriver.DeleteOptions{})
	require.NoError(t, err)
	require.Equal(t, "deleted", results[0].Status)
}

// The options that read a resource's own description filter on it as cloud-nuke's own code does:
// a name from a property, a state the resource must hold, and one it must not.
func TestOptionsThatReadAResourcesProperties(t *testing.T) {
	const typ = "AWS::Grafana::Workspace"
	full := func(status, owner, domain string) json.RawMessage {
		return json.RawMessage(`{"Status":"` + status + `","Owner":{"Type":"` + owner + `"},"Domain":"` + domain + `"}`)
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/w1", Type: typ, Scope: "us-east-1", Name: "one", Deletable: true, Properties: full("ACTIVE", "SELF", "keep.example.com")},
		{ID: "aws/" + typ + "/us-east-1/w2", Type: typ, Scope: "us-east-1", Name: "two", Deletable: true, Properties: full("CREATING", "SELF", "keep.example.com")},
		{ID: "aws/" + typ + "/us-east-1/w3", Type: typ, Scope: "us-east-1", Name: "three", Deletable: true, Properties: full("ACTIVE", "AWS", "keep.example.com")},
		{ID: "aws/" + typ + "/us-east-1/w4", Type: typ, Scope: "us-east-1", Name: "four", Deletable: true, Properties: full("ACTIVE", "SELF", "other.example.com")},
	}, NewGrafana(), typ, OnlyWhen("Status", "ACTIVE"), SkipWhen("Owner.Type", "AWS"), NameFromProperty("Domain"))
	cfg := config.Config{Grafana: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching(`^keep\.`)}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"w1"}, ids)
}

// A type whose delete turns off a protection first lists a protected resource the driver can lift,
// even with SkipUndeletable, and its delete runs; one the driver cannot lift is still left out.
func TestLiftProtectionsDeletesWhatTheDriverCanLift(t *testing.T) {
	const typ = "AWS::RDS::DBCluster"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/liftable", Type: typ, Scope: "us-east-1", Name: "liftable", NotDeletableReason: "its deletion protection is on", Liftable: true},
		{ID: "aws/" + typ + "/us-east-1/stuck", Type: typ, Scope: "us-east-1", Name: "stuck", NotDeletableReason: "AWS manages it"},
	}, NewDBClusters(), typ, SkipUndeletable(), LiftProtections())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"liftable"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
}

// AlsoDelete deletes, through the driver and first, what references a resource being deleted, as
// cloud-nuke's own code releases an instance's Elastic IPs before it terminates the instance, and
// leaves alone what references a resource the run keeps.
func TestAlsoDeleteDeletesWhatReferencesTheResourcesFirst(t *testing.T) {
	const instance, eip = "AWS::EC2::Instance", "AWS::EC2::EIP"
	vm, kept := "aws/"+instance+"/us-east-1/i-1", "aws/"+instance+"/us-east-1/i-2"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: vm, Type: instance, Scope: "us-east-1", Tags: map[string]string{"Name": "vm"}, Deletable: true},
		{ID: kept, Type: instance, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: "aws/" + eip + "/us-east-1/1.2.3.4|eipalloc-1", Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: vm, Property: "InstanceId"}}},
		{ID: "aws/" + eip + "/us-east-1/5.6.7.8|eipalloc-2", Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: kept, Property: "InstanceId"}}},
	}, NewEC2Instances(), instance, NameFromTag("Name"), AlsoDelete(eip))
	cfg := config.Config{EC2: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^vm$")}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"i-1"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"aws/" + eip + "/us-east-1/1.2.3.4|eipalloc-1", vm}, clouddrivertest.Deleted(t))
}

// The options for identifiers, names and in-use resources match cloud-nuke's own code: a key pair is
// reported by its KeyPairId, a reserved role is left out, a firewall named by its Name tag or else
// its name, and a policy a firewall uses is left out.
func TestOptionsForIdentifiersNamesAndUse(t *testing.T) {
	const pair, policy, firewall = "AWS::EC2::KeyPair", "AWS::NetworkFirewall::FirewallPolicy", "AWS::NetworkFirewall::Firewall"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + pair + "/us-east-1/k1", Type: pair, Scope: "us-east-1", Name: "k1", Deletable: true, Properties: json.RawMessage(`{"KeyName":"k1","KeyPairId":"key-1"}`)},
		{ID: "aws/" + pair + "/us-east-1/reserved", Type: pair, Scope: "us-east-1", Name: "reserved", Deletable: true, Properties: json.RawMessage(`{"KeyName":"reserved","KeyPairId":"key-2"}`)},
	}, NewEC2KeyPairs(), pair, IdentifyByProperty("KeyPairId"), SkipWhenMatches("KeyName", "^reserved$"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"key-1"}, ids)

	used := "aws/" + policy + "/us-east-1/used"
	r = driverBacked(t, []clouddriver.Resource{
		{ID: used, Type: policy, Scope: "us-east-1", Name: "used", Deletable: true},
		{ID: "aws/" + policy + "/us-east-1/free", Type: policy, Scope: "us-east-1", Name: "free", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + policy + "/us-east-1/tagged", Type: policy, Scope: "us-east-1", Name: "tagged", Tags: map[string]string{"Name": "by-tag"}, Deletable: true},
		{ID: "aws/" + firewall + "/us-east-1/fw", Type: firewall, Scope: "us-east-1", Name: "fw", Deletable: true, References: []clouddriver.Reference{{ID: used, Property: "FirewallPolicyArn"}}},
	}, NewNetworkFirewallPolicy(), policy, IdentifyByName(), NameFromTagOrName("Name"), SkipWhenReferencedBy(firewall))
	cfg := config.Config{NetworkFirewallPolicy: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^(free|by-tag|used)$")}}}
	ids, err = r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"free", "tagged"}, ids)
}

// A type the driver cannot date is aged by its first-seen tag: a resource with the tag keeps it, and
// one without is stamped through the driver, keeping its other tags, and counts as seen now.
func TestFirstSeenAgeReadsOrStampsTheTag(t *testing.T) {
	const typ = "AWS::SNS::Topic"
	seen := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/old", Type: typ, Scope: "us-east-1", Name: "old", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(seen)}},
		{ID: "aws/" + typ + "/us-east-1/new", Type: typ, Scope: "us-east-1", Name: "new", UID: "u-new", Deletable: true, Tags: map[string]string{"team": "a"}, Properties: json.RawMessage(`{"Tags":[{"Key":"team","Value":"a"}]}`)},
	}, NewSNSTopic(), typ, FirstSeenAge())
	older := time.Now().Add(-time.Hour)
	cfg := config.Config{SNS: config.ResourceType{IncludeRule: config.FilterRule{TimeBefore: &older}}}
	// A run with --exclude-first-seen neither reads nor stamps the tag's age for an untagged resource.
	// It reads no age from a tag already there either, so a time filter keeps every topic.
	excluded := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, true)
	ids, err := r.GetAndSetIdentifiers(excluded, cfg)
	require.NoError(t, err)
	require.Empty(t, ids, "no age with --exclude-first-seen")
	require.Equal(t, []string{""}, clouddrivertest.Updated(t), "no stamp with --exclude-first-seen")
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err = r.GetAndSetIdentifiers(run, cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, ids, "only the topic first seen before the cutoff")
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/new "), updates[0])
	require.Contains(t, updates[0], `{"Key":"team","Value":"a"}`)
	require.Contains(t, updates[0], util.FirstSeenTagKey)
	// The stamp expects the topic the list read, so it changes no topic that took its place since.
	require.Contains(t, updates[0], `expect {"uid":"u-new"}`)
}

// A resource the config leaves out by name is not stamped, so the run changes nothing it keeps.
func TestARunStampsNothingTheConfigLeavesOut(t *testing.T) {
	const typ = "AWS::SNS::Topic"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/keep", Type: typ, Scope: "us-east-1", Name: "keep", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
		{ID: "aws/" + typ + "/us-east-1/gone", Type: typ, Scope: "us-east-1", Name: "gone", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	}, NewSNSTopic(), typ, FirstSeenAge())
	cfg := config.Config{SNS: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^keep$`)}}}
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"gone"}, ids)
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/gone "), updates[0])
}

// TimeFromProperty dates a resource by a time in its description, as cloud-nuke's own code dates a
// secret by its last access, and by its creation time when it has none.
func TestTimeFromPropertyDatesByThePropertyElseCreation(t *testing.T) {
	const typ = "AWS::SecretsManager::Secret"
	created := time.Now().Add(-48 * time.Hour)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/used", Type: typ, Scope: "us-east-1", Name: "used", CreatedAt: &created, Deletable: true, Properties: json.RawMessage(`{"LastAccessedDate":"` + time.Now().UTC().Format(time.RFC3339) + `"}`)},
		{ID: "aws/" + typ + "/us-east-1/idle", Type: typ, Scope: "us-east-1", Name: "idle", CreatedAt: &created, Deletable: true, Properties: json.RawMessage(`{}`)},
	}, NewSecretsManagerSecrets(), typ, TimeFromProperty("LastAccessedDate"))
	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{SecretsManager: config.ResourceType{IncludeRule: config.FilterRule{TimeBefore: &cutoff}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"idle"}, ids, "a secret accessed today is not old, though it was made two days ago")
}

// A run that sets default_only, as defaults-aws does, keeps only defaults: a VPC by its own
// IsDefault, a NAT gateway by the default VPC it names. Any other run leaves default VPCs out and
// keeps NAT gateways whatever their VPC.
func TestDefaultOnlyKeepsOnlyDefaults(t *testing.T) {
	const vpc, nat = "AWS::EC2::VPC", "AWS::EC2::NatGateway"
	def, other := "aws/"+vpc+"/us-east-1/vpc-def", "aws/"+vpc+"/us-east-1/vpc-other"
	fixtures := []clouddriver.Resource{
		{ID: def, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":true}`)},
		{ID: other, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":false}`)},
		{ID: "aws/" + vpc + "/us-east-1/vpc-unread", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{}`)},
		{ID: "aws/" + nat + "/us-east-1/nat-1", Type: nat, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: def, Property: "VpcId"}}},
		{ID: "aws/" + nat + "/us-east-1/nat-2", Type: nat, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: other, Property: "VpcId"}}},
	}
	vpcs := driverBacked(t, fixtures, NewEC2VPC(), vpc, DefaultsBy(func(c config.Config) bool { return c.VPC.DefaultOnly }, "IsDefault", true))
	ids, err := vpcs.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"vpc-other"}, ids)
	ids, err = vpcs.GetAndSetIdentifiers(context.Background(), config.Config{VPC: config.EC2ResourceType{DefaultOnly: true}})
	require.NoError(t, err)
	require.Equal(t, []string{"vpc-def"}, ids)

	nats := driverBacked(t, fixtures, NewNatGateways(), nat, DefaultsByVPC(func(c config.Config) bool { return c.NATGateway.DefaultOnly }))
	ids, err = nats.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"nat-1", "nat-2"}, ids)
	ids, err = nats.GetAndSetIdentifiers(context.Background(), config.Config{NATGateway: config.EC2ResourceType{DefaultOnly: true}})
	require.NoError(t, err)
	require.Equal(t, []string{"nat-1"}, ids)
}

// AlsoList lists several driver types as one cloud-nuke type, and deletes each through the driver.
func TestAlsoListListsSeveralDriverTypesAsOne(t *testing.T) {
	const private, http = "AWS::ServiceDiscovery::PrivateDnsNamespace", "AWS::ServiceDiscovery::HttpNamespace"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + private + "/us-east-1/ns-1", Type: private, Scope: "us-east-1", Name: "a", Deletable: true},
		{ID: "aws/" + http + "/us-east-1/ns-2", Type: http, Scope: "us-east-1", Name: "b", Deletable: true},
	}, NewCloudMapNamespaces(), private, AlsoList(http))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"ns-1", "ns-2"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.NoError(t, results[1].Error)
	require.Equal(t, []string{"aws/" + private + "/us-east-1/ns-1", "aws/" + http + "/us-east-1/ns-2"}, clouddrivertest.Deleted(t))
}

// SkipWhenSet leaves out a resource whose property holds anything, as cloud-nuke's own code leaves out
// a certificate in use.
func TestSkipWhenSetLeavesOutWhatIsInUse(t *testing.T) {
	const typ = "AWS::CertificateManager::Certificate"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/used", Type: typ, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"DomainName":"a.example.com","InUseBy":["arn:aws:elasticloadbalancing:us-east-1:1:loadbalancer/app/x/1"]}`)},
		{ID: "aws/" + typ + "/us-east-1/free", Type: typ, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"DomainName":"b.example.com","InUseBy":[]}`)},
	}, NewACM(), typ, NameFromProperty("DomainName"), SkipWhenSet("InUseBy"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"free"}, ids)
}

// JoinedIdentity reports and matches a resource by properties joined by a separator, as cloud-nuke's
// own code reports an EventBridge rule as bus|rule.
func TestJoinedIdentityReportsAndMatchesTheJoinedProperties(t *testing.T) {
	const typ = "AWS::Events::Rule"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/a", Type: typ, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"EventBusName":"default","Name":"keep-me"}`)},
		{ID: "aws/" + typ + "/us-east-1/b", Type: typ, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"EventBusName":"orders","Name":"drop-me"}`)},
	}, NewEventBridgeRule(), typ, JoinedIdentity("|", "EventBusName", "Name"))
	cfg := config.Config{}
	cfg.EventBridgeRule.IncludeRule.NamesRegExp = matching(`^orders\|`)
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"orders|drop-me"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"aws/" + typ + "/us-east-1/b"}, clouddrivertest.Deleted(t))
}

// SkipTypeWhenSet leaves out a resource of one listed type whose property holds anything, as
// cloud-nuke's own code leaves out an ElastiCache cluster its replication group holds.
func TestSkipTypeWhenSetLeavesOutWhatAGroupHolds(t *testing.T) {
	const group, cluster = "AWS::ElastiCache::ReplicationGroup", "AWS::ElastiCache::CacheCluster"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + group + "/us-east-1/rg", Type: group, Scope: "us-east-1", Name: "rg", Deletable: true, Properties: json.RawMessage(`{"ReplicationGroupId":"rg"}`)},
		{ID: "aws/" + cluster + "/us-east-1/rg-001", Type: cluster, Scope: "us-east-1", Name: "rg-001", Deletable: true, Properties: json.RawMessage(`{"ReplicationGroupId":"rg"}`)},
		{ID: "aws/" + cluster + "/us-east-1/solo", Type: cluster, Scope: "us-east-1", Name: "solo", Deletable: true, Properties: json.RawMessage(`{}`)},
	}, NewElasticaches(), group, AlsoList(cluster), SkipTypeWhenSet(cluster, "ReplicationGroupId"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"rg", "solo"}, ids)
}

// SkipWhenNamedBy leaves out a resource a default VPC names, as cloud-nuke's own code leaves out a
// DHCP options set a default VPC uses, and fails rather than guess when those VPCs cannot be read.
func TestSkipWhenNamedByLeavesOutWhatADefaultVPCUses(t *testing.T) {
	const dhcp, vpc = "AWS::EC2::DHCPOptions", "AWS::EC2::VPC"
	listed := []clouddriver.Resource{
		{ID: "aws/" + dhcp + "/us-east-1/dopt-default", NativeID: "dopt-default", Type: dhcp, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + dhcp + "/us-east-1/dopt-mine", NativeID: "dopt-mine", Type: dhcp, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + vpc + "/us-east-1/vpc-1", NativeID: "vpc-1", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":true,"DhcpOptionsId":"dopt-default"}`)},
		{ID: "aws/" + vpc + "/us-east-1/vpc-2", NativeID: "vpc-2", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":false,"DhcpOptionsId":"dopt-mine"}`)},
		// A VPC whose IsDefault the driver did not report may be a default one, so its set is kept.
		{ID: "aws/" + dhcp + "/us-east-1/dopt-unsure", NativeID: "dopt-unsure", Type: dhcp, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + vpc + "/us-east-1/vpc-3", NativeID: "vpc-3", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"DhcpOptionsId":"dopt-unsure"}`)},
	}
	r := driverBacked(t, listed, NewEC2DhcpOptions(), dhcp, SkipWhenNamedBy(vpc, "DhcpOptionsId", "IsDefault", "true"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"dopt-mine"}, ids)
}

// FirstSeenAgeFromNextRun stamps a resource it sees first and leaves it out of that run, even with no
// filters, as cloud-nuke's own code does for a new ECS cluster; a stamped one is kept by its age.
func TestFirstSeenAgeFromNextRunLeavesOutWhatItFirstSees(t *testing.T) {
	const typ = "AWS::ECS::Cluster"
	seen := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/old", Type: typ, Scope: "us-east-1", Name: "old", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(seen)}},
		{ID: "aws/" + typ + "/us-east-1/new", Type: typ, Scope: "us-east-1", Name: "new", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	}, NewECSClusters(), typ, FirstSeenAgeFromNextRun())
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, ids)
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/new "), updates[0])
}

// AlsoDelete deletes the resources that reference what it deletes in calls of at most 100, since the
// driver refuses a larger delete whole.
func TestAlsoDeleteDeletesManyReferencesInCallsOfAHundred(t *testing.T) {
	const service, instance = "AWS::ServiceDiscovery::Service", "AWS::ServiceDiscovery::Instance"
	svc := "aws/" + service + "/us-east-1/srv-1"
	listed := []clouddriver.Resource{{ID: svc, Type: service, Scope: "us-east-1", Name: "svc", Deletable: true}}
	for i := range 150 {
		listed = append(listed, clouddriver.Resource{ID: fmt.Sprintf("aws/%s/us-east-1/srv-1|i-%d", instance, i), Type: instance, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: svc, Property: "ServiceId"}}})
	}
	r := driverBacked(t, listed, NewCloudMapServices(), service, AlsoDelete(instance))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Len(t, clouddrivertest.Deleted(t), 151)
}

// NameFromProperty with a prefix matches names_regex on a property less the prefix, as cloud-nuke's
// own code matches an OIDC provider's URL without the https:// the driver reports.
func TestNameFromPropertyMatchesTheURLWithNoScheme(t *testing.T) {
	const typ = "AWS::IAM::OIDCProvider"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/global/arn:aws:iam::1:oidc-provider/token.actions.githubusercontent.com", Type: typ, Scope: "global", Deletable: true, Properties: json.RawMessage(`{"Url":"https://token.actions.githubusercontent.com"}`)},
		{ID: "aws/" + typ + "/global/arn:aws:iam::1:oidc-provider/oidc.example.com", Type: typ, Scope: "global", Deletable: true, Properties: json.RawMessage(`{"Url":"https://oidc.example.com"}`)},
	}, NewOIDCProviders(), typ, Global(), NameFromProperty("Url", "https://"))
	cfg := config.Config{OIDCProvider: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^token\.actions\.githubusercontent\.com$`)}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"arn:aws:iam::1:oidc-provider/oidc.example.com"}, ids)
}

// A VPC's delete revokes the rules of its own groups that name its default group, and leaves a rule of
// a group in a kept VPC that names it, as cloud-nuke's own code revokes only the rules of the VPC's
// groups.
func TestAVPCsDeleteLeavesTheRulesOfAKeptVPCsGroups(t *testing.T) {
	const vpc, sg, ingress = "AWS::EC2::VPC", "AWS::EC2::SecurityGroup", "AWS::EC2::SecurityGroupIngress"
	doomed, kept := "aws/"+vpc+"/us-east-1/vpc-1", "aws/"+vpc+"/us-east-1/vpc-2"
	sgX, sgY, sgZ := "aws/"+sg+"/us-east-1/sg-x", "aws/"+sg+"/us-east-1/sg-y", "aws/"+sg+"/us-east-1/sg-z"
	ruleY, ruleZ := "aws/"+ingress+"/us-east-1/sgr-y", "aws/"+ingress+"/us-east-1/sgr-z"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: doomed, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: kept, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: sgX, Type: sg, Scope: "us-east-1", NotDeletableReason: "AWS deletes a VPC's default group only with the VPC", References: []clouddriver.Reference{{ID: doomed, Property: "VpcId"}}},
		{ID: sgY, Type: sg, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: kept, Property: "VpcId"}}},
		{ID: sgZ, Type: sg, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: doomed, Property: "VpcId"}}},
		{ID: ruleY, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: sgY, Property: "GroupId"}, {ID: sgX, Property: "SourceSecurityGroupId"}}},
		{ID: ruleZ, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: sgZ, Property: "GroupId"}, {ID: sgX, Property: "SourceSecurityGroupId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDeleteNamedBy(ingress, "SourceSecurityGroupId"), AlsoDelete(sg))
	cfg := config.Config{VPC: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{ruleZ, sgZ, doomed}, clouddrivertest.Deleted(t))
}

// OneAtATime sends at most one of a type's resources for each resource being deleted in a call, as
// EKS deletes one of a cluster's Fargate profiles at a time; profiles of two clusters share a call.
func TestOneAtATimeSendsOneForEachResourceBeingDeleted(t *testing.T) {
	const cluster, profile = "AWS::EKS::Cluster", "AWS::EKS::FargateProfile"
	c1, c2 := "aws/"+cluster+"/us-east-1/c-1", "aws/"+cluster+"/us-east-1/c-2"
	p1a, p1b, p2a := "aws/"+profile+"/us-east-1/c-1|a", "aws/"+profile+"/us-east-1/c-1|b", "aws/"+profile+"/us-east-1/c-2|a"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: c1, Type: cluster, Scope: "us-east-1", Name: "c-1", Deletable: true},
		{ID: c2, Type: cluster, Scope: "us-east-1", Name: "c-2", Deletable: true},
		{ID: p1a, Type: profile, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: c1, Property: "ClusterName"}}},
		{ID: p1b, Type: profile, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: c1, Property: "ClusterName"}}},
		{ID: p2a, Type: profile, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: c2, Property: "ClusterName"}}},
	}, NewEKSClusters(), cluster, AlsoDelete(profile), OneAtATime(profile))
	_, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, [][]string{{p1a, p2a}, {p1b}, {c1, c2}}, clouddrivertest.DeleteCalls(t))
}

// AlsoDelete takes, before a VPC, what references it and what references one of those of another
// type, as an interface in its subnet, in the order the option gives; a security group in another VPC
// whose rule names a group being deleted is left.
func TestAlsoDeleteReachesThroughAnotherTypeButNotItsOwn(t *testing.T) {
	const vpc, subnet, eni, sg = "AWS::EC2::VPC", "AWS::EC2::Subnet", "AWS::EC2::NetworkInterface", "AWS::EC2::SecurityGroup"
	v, other := "aws/"+vpc+"/us-east-1/vpc-1", "aws/"+vpc+"/us-east-1/vpc-2"
	sn, inSG := "aws/"+subnet+"/us-east-1/subnet-1", "aws/"+sg+"/us-east-1/sg-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: other, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: sn, Type: subnet, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
		{ID: "aws/" + eni + "/us-east-1/eni-1", Type: eni, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: sn, Property: "SubnetId"}}},
		{ID: inSG, Type: sg, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
		{ID: "aws/" + sg + "/us-east-1/sg-2", Type: sg, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: other, Property: "VpcId"}, {ID: inSG, Property: "SecurityGroupIngress.SourceSecurityGroupId"}}},
		// The VPC's default group goes only with the VPC.
		{ID: "aws/" + sg + "/us-east-1/sg-default", Type: sg, Scope: "us-east-1", NotDeletableReason: "it is its VPC's default security group", References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(eni), AlsoDelete(sg), AlsoDelete(subnet))
	cfg := config.Config{VPC: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"vpc-1"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"aws/" + eni + "/us-east-1/eni-1", inSG, sn, v}, clouddrivertest.Deleted(t))
}

// AlsoDelete takes the internet gateway a VPC's gateway attachment names, since a gateway names no
// VPC itself; a gateway attached to another VPC is left.
func TestAlsoDeleteTakesWhatADependentNames(t *testing.T) {
	const vpc, attach, igw = "AWS::EC2::VPC", "AWS::EC2::VPCGatewayAttachment", "AWS::EC2::InternetGateway"
	v, other := "aws/"+vpc+"/us-east-1/vpc-1", "aws/"+vpc+"/us-east-1/vpc-2"
	gw, otherGW := "aws/"+igw+"/us-east-1/igw-1", "aws/"+igw+"/us-east-1/igw-2"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: other, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: gw, Type: igw, Scope: "us-east-1", Deletable: true},
		{ID: otherGW, Type: igw, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + attach + "/us-east-1/IGW|vpc-1", Type: attach, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: gw, Property: "InternetGatewayId"}, {ID: v, Property: "VpcId"}}},
		{ID: "aws/" + attach + "/us-east-1/IGW|vpc-2", Type: attach, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: otherGW, Property: "InternetGatewayId"}, {ID: other, Property: "VpcId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(attach), AlsoDelete(igw))
	cfg := config.Config{VPC: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"aws/" + attach + "/us-east-1/IGW|vpc-1", gw, v}, clouddrivertest.Deleted(t))
}

// A resource the driver could not read is left out of the run, since no filter can judge its unknown
// name and tags and the driver refuses its delete; the others are kept.
func TestAResourceTheDriverCouldNotReadIsLeftOut(t *testing.T) {
	const typ = "AWS::IAM::Role"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/global/readable", Type: typ, Scope: "global", Name: "readable", Deletable: true},
		{ID: "aws/" + typ + "/global/locked", Type: typ, Scope: "global", NotDeletableReason: "the driver could not read it", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
	}, NewIAMRoles(), typ, Global())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"readable"}, ids)
}

// AlsoDeleteNamedBy takes only the rules of other groups that name the group being deleted, by the
// property given, and leaves the group's own rules, so a group whose delete fails keeps them.
func TestAlsoDeleteNamedByLeavesTheGroupsOwnRules(t *testing.T) {
	const sg, ingress = "AWS::EC2::SecurityGroup", "AWS::EC2::SecurityGroupIngress"
	a, b := "aws/"+sg+"/us-east-1/sg-a", "aws/"+sg+"/us-east-1/sg-b"
	own, self, other := "aws/"+ingress+"/us-east-1/sgr-own", "aws/"+ingress+"/us-east-1/sgr-self", "aws/"+ingress+"/us-east-1/sgr-other"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: a, Type: sg, Scope: "us-east-1", Name: "doomed", Deletable: true},
		{ID: b, Type: sg, Scope: "us-east-1", Name: "kept", Deletable: true},
		{ID: own, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "GroupId"}}},
		// A rule of the group that names the group itself as its source is the group's own too.
		{ID: self, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "GroupId"}, {ID: a, Property: "SourceSecurityGroupId"}}},
		{ID: other, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "GroupId"}, {ID: a, Property: "SourceSecurityGroupId"}}},
	}, NewSecurityGroup(), sg, AlsoDeleteNamedBy(ingress, "SourceSecurityGroupId"))
	cfg := config.Config{SecurityGroup: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{other, a}, clouddrivertest.Deleted(t))
}

// A resource whose first-seen tag the driver cannot stamp, or whose tag does not parse, is left out,
// so an ECS cluster is never taken for an old one, nor deleted at first sight, when its age is unknown.
func TestAResourceTheRunCannotAgeIsLeftOut(t *testing.T) {
	const typ = "AWS::ECS::Cluster"
	seen := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/old", Type: typ, Scope: "us-east-1", Name: "old", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(seen)}},
		{ID: "aws/" + typ + "/us-east-1/garbled", Type: typ, Scope: "us-east-1", Name: "garbled", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: "not a time"}},
		{ID: "aws/" + typ + "/us-east-1/unstampable", Type: typ, Scope: "us-east-1", Name: "unstampable", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	}, NewECSClusters(), typ, FirstSeenAge())
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, ids)
}

// A resource of a guarding type the driver could not read fails the type in that region, since what
// it names or uses is unknown: an unreadable VPC may be a default one using a DHCP options set.
func TestAnUnreadableGuardFailsTheType(t *testing.T) {
	const dhcp, vpc = "AWS::EC2::DHCPOptions", "AWS::EC2::VPC"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + dhcp + "/us-east-1/dopt-1", NativeID: "dopt-1", Type: dhcp, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + vpc + "/us-east-1/vpc-1", NativeID: "vpc-1", Type: vpc, Scope: "us-east-1", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
	}, NewEC2DhcpOptions(), dhcp, SkipWhenNamedBy(vpc, "DhcpOptionsId", "IsDefault", "true"))
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.Error(t, err)
}

// The resources of each driver type go in a delete call of their own, the type's own first, so a
// composite alarm is deleted before the metric alarms it watches rather than beside them.
func TestEachDriverTypeIsDeletedInItsOwnCallInOrder(t *testing.T) {
	const composite, metric = "AWS::CloudWatch::CompositeAlarm", "AWS::CloudWatch::Alarm"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + metric + "/us-east-1/m", Type: metric, Scope: "us-east-1", Name: "m", Deletable: true},
		{ID: "aws/" + composite + "/us-east-1/c", Type: composite, Scope: "us-east-1", Name: "c", Deletable: true},
	}, NewCloudWatchAlarms(), composite, AlsoList(metric))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"aws/" + composite + "/us-east-1/c"}, {"aws/" + metric + "/us-east-1/m"}}, clouddrivertest.DeleteCalls(t))
}

// A type reported by one property and named by the same, as an RDS snapshot by DBSnapshotIdentifier,
// matches an anchored names_regex on that identifier rather than on the snapshot's ARN, which the
// driver gives as its native id.
func TestASnapshotIsNamedByItsIdentifierNotItsARN(t *testing.T) {
	const typ = "AWS::RDS::DBSnapshot"
	arn := "arn:aws:rds:us-east-1:1:snapshot:prod-nightly"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/" + arn, NativeID: arn, Type: typ, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"DBSnapshotIdentifier":"prod-nightly","Status":"available"}`)},
	}, NewRdsSnapshot(), typ, IdentifyByProperty("DBSnapshotIdentifier"), NameFromProperty("DBSnapshotIdentifier"))
	keep := config.Config{RDSSnapshot: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^prod-`)}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), keep)
	require.NoError(t, err)
	require.Empty(t, ids, "an anchored exclude keeps the snapshot")
}

// A VPC's delete takes a route table's subnet associations before the route table, which AWS refuses
// to delete while a subnet uses it; an association names its route table, not the VPC.
func TestAVPCsRouteTableGoesAfterItsAssociations(t *testing.T) {
	const vpc, assoc, rt, subnet = "AWS::EC2::VPC", "AWS::EC2::SubnetRouteTableAssociation", "AWS::EC2::RouteTable", "AWS::EC2::Subnet"
	v := "aws/" + vpc + "/us-east-1/vpc-1"
	table, sn := "aws/"+rt+"/us-east-1/rtb-1", "aws/"+subnet+"/us-east-1/subnet-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: table, Type: rt, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
		{ID: sn, Type: subnet, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
		{ID: "aws/" + assoc + "/us-east-1/rtbassoc-1", Type: assoc, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: table, Property: "RouteTableId"}, {ID: sn, Property: "SubnetId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(assoc), AlsoDelete(rt), AlsoDelete(subnet))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{"aws/" + assoc + "/us-east-1/rtbassoc-1", table, sn, v}, clouddrivertest.Deleted(t))
}

// A VPC's delete takes the peering connection with a kept VPC and its own route table that routes to
// it, but leaves the kept VPC's route table that routes to it, which AWS would not delete with the VPC.
func TestAVPCsDeleteLeavesAKeptVPCsRouteTable(t *testing.T) {
	const vpc, pcx, rt = "AWS::EC2::VPC", "AWS::EC2::VPCPeeringConnection", "AWS::EC2::RouteTable"
	a, b := "aws/"+vpc+"/us-east-1/vpc-a", "aws/"+vpc+"/us-east-1/vpc-b"
	peering := "aws/" + pcx + "/us-east-1/pcx-1"
	tableA, tableB := "aws/"+rt+"/us-east-1/rtb-a", "aws/"+rt+"/us-east-1/rtb-b"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: a, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: b, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: peering, Type: pcx, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "VpcId"}, {ID: b, Property: "PeerVpcId"}}},
		{ID: tableA, Type: rt, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "VpcId"}, {ID: peering, Property: "Routes.VpcPeeringConnectionId"}}},
		{ID: tableB, Type: rt, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "VpcId"}, {ID: peering, Property: "Routes.VpcPeeringConnectionId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(pcx), AlsoDelete(rt))
	cfg := config.Config{VPC: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"vpc-a"}, ids)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{peering, tableA, a}, clouddrivertest.Deleted(t))
}

// An Init that succeeds after one that failed clears the failure, so the type lists through the driver.
func TestAnInitThatSucceedsClearsAnEarlierFailure(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/app", Type: typ, Scope: "us-east-1", Name: "app", Tags: map[string]string{}, Deletable: true},
	}, NewRdsParameterGroup(), typ)
	works := driverAccount
	driverAccount = func(context.Context, aws.Config) (string, error) { return "", errors.New("no credentials") }
	r.Init(aws.Config{Region: "us-east-1"}, "")
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorContains(t, err, "no credentials")

	driverAccount = works
	r.Init(aws.Config{Region: "us-east-1"}, "")
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"app"}, ids)
}

// NamesFromReferencing names a KMS key by its aliases, each with and without alias/, as cloud-nuke's
// own code does: an exclude that matches any alias keeps the key, an include needs one alias to
// match, and a key with no alias is left out unless include_unaliased_keys is set, when the name
// rules pass it.
func TestNamesFromReferencingNamesAKeyByItsAliases(t *testing.T) {
	const key, alias = "AWS::KMS::Key", "AWS::KMS::Alias"
	k := func(id string) string { return "aws/" + key + "/us-east-1/" + id }
	aliasOf := func(name, id, property string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + alias + "/us-east-1/" + name, Type: alias, Scope: "us-east-1", Name: name, Deletable: true, Properties: json.RawMessage(`{"` + property + `":"` + id + `"}`), References: []clouddriver.Reference{{ID: k(id), Property: property}}}
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: k("k-app"), Type: key, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: k("k-prod"), Type: key, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: k("k-none"), Type: key, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: k("k-aws"), Type: key, Scope: "us-east-1", Tags: map[string]string{}, NotDeletableReason: "it is an AWS managed key"},
		aliasOf("alias/app-1", "k-app", "TargetKeyId"),
		aliasOf("alias/app-2", "k-prod", "TargetKeyId"),
		aliasOf("alias/prod", "k-prod", "TargetKeyId"),
		aliasOf("alias/aws/ebs", "k-aws", "TargetKeyId"),
		// An alias that names the key by another property is not its name.
		aliasOf("alias/elsewhere", "k-none", "Other"),
	}, NewKmsCustomerKeys(), key, NamesFromReferencing(alias, "TargetKeyId", "alias/", func(c config.Config) bool { return c.KMSCustomerKeys.IncludeUnaliasedKeys }), SkipUndeletable())
	run := func(c config.KMSCustomerKeyResourceType) []string {
		t.Helper()
		ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{KMSCustomerKeys: c})
		require.NoError(t, err)
		return ids
	}
	require.Equal(t, []string{"k-app", "k-prod"}, run(config.KMSCustomerKeyResourceType{}), "a key with no alias is left out")
	require.Equal(t, []string{"k-app", "k-prod"}, run(config.KMSCustomerKeyResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching(`^app-`)}}}),
		"an include matches an alias without alias/, and one alias is enough")
	require.Equal(t, []string{"k-app"}, run(config.KMSCustomerKeyResourceType{ResourceType: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^alias/prod$`)}}}),
		"an exclude that matches one alias keeps the key")
	require.Equal(t, []string{"k-app", "k-none"}, run(config.KMSCustomerKeyResourceType{IncludeUnaliasedKeys: true, ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching(`^app-1$`)}}}),
		"a key with no alias passes the name rules when the config includes such keys")
}

// A multi-Region replica key is listed with the keys, and named by each alias whose TargetKeyId holds
// its key ID, or an ARN that ends in it, though the driver counts that as a reference to a key of
// another type, so an exclude that matches its alias keeps it when the config includes keys with no
// alias.
func TestAReplicaKeyIsNamedByItsAliases(t *testing.T) {
	const key, replica, alias = "AWS::KMS::Key", "AWS::KMS::ReplicaKey", "AWS::KMS::Alias"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + replica + "/us-east-1/mrk-1", Type: replica, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + replica + "/us-east-1/mrk-2", Type: replica, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + alias + "/us-east-1/alias/protected", Type: alias, Scope: "us-east-1", Name: "alias/protected", Deletable: true,
			Properties: json.RawMessage(`{"TargetKeyId":"arn:aws:kms:us-east-1:111111111111:key/mrk-1"}`),
			References: []clouddriver.Reference{{ID: "aws/" + key + "/us-east-1/mrk-1", Property: "TargetKeyId"}}},
	}, NewKmsCustomerKeys(), key, AlsoList(replica), NamesFromReferencing(alias, "TargetKeyId", "alias/", func(c config.Config) bool { return c.KMSCustomerKeys.IncludeUnaliasedKeys }), SkipUndeletable())
	cfg := config.Config{KMSCustomerKeys: config.KMSCustomerKeyResourceType{IncludeUnaliasedKeys: true, ResourceType: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^protected$`)}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"mrk-2"}, ids)
}

// An alias the driver could not read may be one an exclude rule protects, so the type fails in the
// region rather than judge its key without it.
func TestNamesFromReferencingFailsOnAnUnreadableName(t *testing.T) {
	const key, alias = "AWS::KMS::Key", "AWS::KMS::Alias"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + key + "/us-east-1/k-1", Type: key, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true},
		{ID: "aws/" + alias + "/us-east-1/alias/locked", Type: alias, Scope: "us-east-1", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
	}, NewKmsCustomerKeys(), key, NamesFromReferencing(alias, "TargetKeyId", "alias/", nil))
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorContains(t, err, "could not read")
}

// Network interfaces list through the driver as cloud-nuke's own code lists them: only those of type
// interface, named by their Name tag, and, in a run that sets default_only, only those whose VpcId is
// a default VPC's. An interface's delete first releases the Elastic IPs of the instance it is attached
// to, then terminates the instance, and leaves the instance and Elastic IP of an interface the run
// keeps.
func TestAnInterfaceGoesAfterItsInstanceAndTheInstancesElasticIPs(t *testing.T) {
	const eni, instance, eip, vpc = "AWS::EC2::NetworkInterface", "AWS::EC2::Instance", "AWS::EC2::EIP", "AWS::EC2::VPC"
	seen := util.FormatTimestamp(time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC))
	named := func(name string) map[string]string {
		return map[string]string{"Name": name, util.FirstSeenTagKey: seen}
	}
	props := func(typ, vpc string) json.RawMessage {
		return json.RawMessage(`{"InterfaceType":"` + typ + `","VpcId":"` + vpc + `"}`)
	}
	web, kept := "aws/"+eni+"/us-east-1/eni-1", "aws/"+eni+"/us-east-1/eni-3"
	vm, other := "aws/"+instance+"/us-east-1/i-1", "aws/"+instance+"/us-east-1/i-2"
	address := "aws/" + eip + "/us-east-1/1.2.3.4|eipalloc-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + vpc + "/us-east-1/vpc-def", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":true}`)},
		{ID: "aws/" + vpc + "/us-east-1/vpc-mine", Type: vpc, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"IsDefault":false}`)},
		{ID: web, Type: eni, Scope: "us-east-1", Tags: named("web"), Deletable: true, Properties: props("interface", "vpc-mine")},
		{ID: "aws/" + eni + "/us-east-1/eni-2", Type: eni, Scope: "us-east-1", Tags: named("web"), Deletable: true, Properties: props("lambda", "vpc-def")},
		{ID: kept, Type: eni, Scope: "us-east-1", Tags: named("db"), Deletable: true, Properties: props("interface", "vpc-def")},
		// An interface whose VPC the driver did not report is in no default VPC.
		{ID: "aws/" + eni + "/us-east-1/eni-4", Type: eni, Scope: "us-east-1", Tags: named("db"), Deletable: true, Properties: json.RawMessage(`{"InterfaceType":"interface"}`)},
		{ID: vm, Type: instance, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: web, Property: "NetworkInterfaces.NetworkInterfaceId"}}},
		{ID: other, Type: instance, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: kept, Property: "NetworkInterfaces.NetworkInterfaceId"}}},
		{ID: address, Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: vm, Property: "InstanceId"}}},
		{ID: "aws/" + eip + "/us-east-1/5.6.7.8|eipalloc-2", Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: other, Property: "InstanceId"}}},
	}, NewNetworkInterface(), eni, NameFromTag("Name"), OnlyWhen("InterfaceType", "interface"), FirstSeenAge(),
		DefaultsByVPC(func(c config.Config) bool { return c.NetworkInterface.DefaultOnly }, "VpcId"), AlsoDelete(eip), AlsoDelete(instance))

	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{NetworkInterface: config.EC2ResourceType{DefaultOnly: true}})
	require.NoError(t, err)
	require.Equal(t, []string{"eni-3"}, ids, "default_only keeps only an interface in a default VPC")

	cfg := config.Config{NetworkInterface: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^web$")}}}}
	ids, err = r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"eni-1"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{address, vm, web}, clouddrivertest.Deleted(t))
}

// AlsoDeleteAllOf deletes every resource of another type in the region first, as cloud-nuke's own code
// removes every Macie member account before it disables Macie: a member does not name the session, so
// AlsoDelete cannot find it. A member in another region stays. The session is reported by its status,
// as cloud-nuke's own code reports it.
func TestAlsoDeleteAllOfDeletesEveryMemberBeforeTheSession(t *testing.T) {
	const session, member = "AWS::Macie::Session", "AWS::Macie::Member"
	s := "aws/" + session + "/us-east-1/111122223333"
	m := func(region, account string) string {
		return "aws/" + member + "/" + region + "/arn:aws:macie2:" + region + ":111122223333:member/" + account
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: s, Type: session, Scope: "us-east-1", Tags: map[string]string{}, Deletable: true, Properties: json.RawMessage(`{"AwsAccountId":"111122223333","Status":"ENABLED"}`)},
		{ID: m("us-east-1", "444455556666"), Type: member, Scope: "us-east-1", Deletable: true},
		{ID: m("us-east-1", "777788889999"), Type: member, Scope: "us-east-1", Deletable: true},
		{ID: m("us-west-2", "444455556666"), Type: member, Scope: "us-west-2", Deletable: true},
	}, NewMacieMember(), session, IdentifyByProperty("Status"), NoName(), AlsoDeleteAllOf(member))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"ENABLED"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{m("us-east-1", "444455556666"), m("us-east-1", "777788889999"), s}, clouddrivertest.Deleted(t))
}

// ThenDelete deletes what goes after a resource only once its delete succeeds: an AMI whose
// deregistration AWS refused keeps its snapshot.
func TestThenDeleteLeavesWhatAFailedDeleteStillUses(t *testing.T) {
	const img, snap = "AWS::EC2::Image", "AWS::EC2::Snapshot"
	ami := "aws/" + img + "/us-east-1/ami-1/refused"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: ami, Type: img, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"ImageId":"ami-1","BlockDeviceMappings":[{"Ebs":{"SnapshotId":"snap-1"}}]}`)},
		{ID: "aws/" + snap + "/us-east-1/snap-1", Type: snap, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"SnapshotId":"snap-1"}`)},
	}, NewAMIs(), img, IdentifyByProperty("ImageId"), ThenDelete(snap, "SnapshotId", "BlockDeviceMappings.Ebs.SnapshotId"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"ami-1"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Error(t, results[0].Error)
	require.Empty(t, clouddrivertest.Deleted(t))
	require.Equal(t, [][]string{{ami}}, clouddrivertest.DeleteCalls(t))
}

// Two security groups being deleted whose rules name each other are both deleted: the rule of each
// that names the other is revoked first, while a rule whose source is its own group goes with the
// group, and the groups go in calls of their own, since each references the other.
func TestTwoGroupsThatNameEachOtherAreBothDeleted(t *testing.T) {
	const sg, ingress, egress = "AWS::EC2::SecurityGroup", "AWS::EC2::SecurityGroupIngress", "AWS::EC2::SecurityGroupEgress"
	a, b := "aws/"+sg+"/us-east-1/sg-a", "aws/"+sg+"/us-east-1/sg-b"
	ab, ba := "aws/"+ingress+"/us-east-1/sgr-ab", "aws/"+egress+"/us-east-1/sgr-ba"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: a, Type: sg, Scope: "us-east-1", Name: "a", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "SecurityGroupIngress.SourceSecurityGroupId"}}},
		{ID: b, Type: sg, Scope: "us-east-1", Name: "b", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "SecurityGroupEgress.DestinationSecurityGroupId"}}},
		{ID: ab, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "GroupId"}, {ID: b, Property: "SourceSecurityGroupId"}}},
		{ID: ba, Type: egress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "GroupId"}, {ID: a, Property: "DestinationSecurityGroupId"}}},
		{ID: "aws/" + ingress + "/us-east-1/sgr-aa", Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "GroupId"}, {ID: a, Property: "SourceSecurityGroupId"}}},
	}, NewSecurityGroup(), sg, AlsoDeleteNamedBy(ingress, "SourceSecurityGroupId"), AlsoDeleteNamedBy(egress, "DestinationSecurityGroupId"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"sg-a", "sg-b"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.NoError(t, results[1].Error)
	require.Equal(t, [][]string{{ab}, {ba}, {a}, {b}}, clouddrivertest.DeleteCalls(t))
}

// A resource that one not deleted references is not sent, as the protocol asks: the second of two
// groups that name each other waits for the first. It fails, so a later round tries it again, and
// fails the run unless one deletes it, since nothing tried it: no warning hides it.
func TestAResourceThatAFailedOneReferencesIsNotSent(t *testing.T) {
	const sg = "AWS::EC2::SecurityGroup"
	a, b := "aws/"+sg+"/us-east-1/sg-a/refused", "aws/"+sg+"/us-east-1/sg-b"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: a, Type: sg, Scope: "us-east-1", Name: "a", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "SecurityGroupIngress.SourceSecurityGroupId"}}},
		{ID: b, Type: sg, Scope: "us-east-1", Name: "b", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "SecurityGroupIngress.SourceSecurityGroupId"}}},
	}, NewSecurityGroup(), sg)
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.Error(t, err, "the group not tried fails")
	require.True(t, util.IsWarningError(results[0].Error), "AWS refused the first")
	require.ErrorContains(t, results[1].Error, a+", which references "+b+", was not deleted, so its delete was not tried")
	require.False(t, util.IsWarningError(results[1].Error))
	require.Equal(t, [][]string{{a}}, clouddrivertest.DeleteCalls(t))
}

// A delete orders and holds back resources by the references the driver reads just before it, not
// those the list read: once a group's rule that names another group being deleted is revoked first,
// the two go in one call, and a failure of the first does not hold back the second.
func TestADeleteOrdersByWhatResourcesReferenceOnceWhatGoesFirstIsGone(t *testing.T) {
	const sg, ingress = "AWS::EC2::SecurityGroup", "AWS::EC2::SecurityGroupIngress"
	a, b := "aws/"+sg+"/us-east-1/sg-a/refused", "aws/"+sg+"/us-east-1/sg-b"
	ab := "aws/" + ingress + "/us-east-1/sgr-ab"
	clouddrivertest.DropsReference(t, ab, a, b)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: a, Type: sg, Scope: "us-east-1", Name: "a", UID: "sg-a", Deletable: true, References: []clouddriver.Reference{{ID: b, Property: "SecurityGroupIngress.SourceSecurityGroupId"}}},
		{ID: b, Type: sg, Scope: "us-east-1", Name: "b", UID: "sg-b", Deletable: true},
		{ID: ab, Type: ingress, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: a, Property: "GroupId"}, {ID: b, Property: "SourceSecurityGroupId"}}},
	}, NewSecurityGroup(), sg, AlsoDeleteNamedBy(ingress, "SourceSecurityGroupId"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err, "AWS refused a, which warns")
	require.True(t, util.IsWarningError(results[0].Error))
	require.NoError(t, results[1].Error)
	require.Equal(t, [][]string{{ab}, {a, b}}, clouddrivertest.DeleteCalls(t))
	require.Equal(t, []string{ab, b}, clouddrivertest.Deleted(t))
}

// Each delete call may run as long as cloud-nuke's own code waits for the type's resources to go, as
// for EKS, and at least DefaultWaitTimeout; on AWS, a delete that runs out of time is a warning, as a
// wait that runs out is, so a later round tries it again. A type cloud-nuke's own code never waits
// for, as a security group, or whose delete first empties it, as an ECR repository, has no limit.
func TestADeleteMayRunAsLongAsCloudNukesOwnCodeWaits(t *testing.T) {
	const cluster, nodegroup = "AWS::EKS::Cluster", "AWS::EKS::Nodegroup"
	c := "aws/" + cluster + "/us-east-1/c-1/refused"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: c, Type: cluster, Scope: "us-east-1", Name: "c-1", Deletable: true},
		{ID: "aws/" + nodegroup + "/us-east-1/ng-1/slow", Type: nodegroup, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: c, Property: "ClusterName"}}},
	}, NewEKSClusters(), cluster, AlsoDelete(nodegroup))
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, []int{1800, 1800}, clouddrivertest.DeleteTimeouts(t))
	require.ErrorContains(t, results[0].Error, "was not deleted: its delete was still running when its limit of 30m0s ran out: timedOut")

	const instance = "AWS::EC2::Instance"
	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + instance + "/us-east-1/i-1/slow", Type: instance, Scope: "us-east-1", Name: "i-1", Deletable: true},
	}, NewEC2Instances(), instance)
	results, err = r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err, "a delete that ran out of time warns")
	require.Equal(t, []int{300}, clouddrivertest.DeleteTimeouts(t))
	require.ErrorContains(t, results[0].Error, "exceeded max wait time of 5m0s")
	require.True(t, util.IsWarningError(results[0].Error))

	const group, repository = "AWS::EC2::SecurityGroup", "AWS::ECR::Repository"
	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + group + "/us-east-1/sg-1", Type: group, Scope: "us-east-1", Name: "sg-1", Deletable: true},
	}, NewSecurityGroup(), group)
	_, err = r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, []int{0}, clouddrivertest.DeleteTimeouts(t))
	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + repository + "/us-east-1/app", Type: repository, Scope: "us-east-1", Name: "app", Deletable: true},
	}, NewECR(), repository)
	_, err = r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, []int{0}, clouddrivertest.DeleteTimeouts(t))
}

// A delete call with a timeout holds no more resources than the driver deletes at once, so the
// timeout bounds each resource's delete rather than a queue of them; one with none holds up to 100. A
// delete the timeout ended before the driver began it fails rather than warn, since AWS never had it.
func TestATimedDeleteHoldsNoMoreThanTheDriverRunsAtOnce(t *testing.T) {
	clouddrivertest.UseMaxParallel(t, 2)
	const instance = "AWS::RDS::DBInstance"
	db := func(id string) string { return "aws/" + instance + "/us-east-1/" + id }
	r := driverBacked(t, []clouddriver.Resource{
		{ID: db("a"), Type: instance, Scope: "us-east-1", Name: "a", Deletable: true},
		{ID: db("b"), Type: instance, Scope: "us-east-1", Name: "b", Deletable: true},
		{ID: db("c/cancelled"), Type: instance, Scope: "us-east-1", Name: "c", Deletable: true},
	}, NewDBInstances(), instance)
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.Error(t, err, "a delete the driver never began fails the run")
	require.Equal(t, [][]string{{db("a"), db("b")}, {db("c/cancelled")}}, clouddrivertest.DeleteCalls(t))
	require.Equal(t, []int{600, 600}, clouddrivertest.DeleteTimeouts(t))
	i := slices.IndexFunc(results, func(res resource.NukeResult) bool { return res.Error != nil })
	require.ErrorContains(t, results[i].Error, "cancelled")
	require.False(t, util.IsWarningError(results[i].Error))

	const repository = "AWS::ECR::Repository"
	repo := func(id string) string { return "aws/" + repository + "/us-east-1/" + id }
	r = driverBacked(t, []clouddriver.Resource{
		{ID: repo("a"), Type: repository, Scope: "us-east-1", Name: "a", Deletable: true},
		{ID: repo("b"), Type: repository, Scope: "us-east-1", Name: "b", Deletable: true},
		{ID: repo("c"), Type: repository, Scope: "us-east-1", Name: "c", Deletable: true},
	}, NewECR(), repository)
	_, err = r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, [][]string{{repo("a"), repo("b"), repo("c")}}, clouddrivertest.DeleteCalls(t))
}

// A key pair's Systems Manager parameters are listed only once a key pair passes every other rule,
// and when they cannot be read, only the key pairs whose delete may take one are left out, with a
// warning, rather than the type failing.
func TestKeyPairsReadTheirParametersOnlyWhenNeeded(t *testing.T) {
	const kp, param = "AWS::EC2::KeyPair", "AWS::SSM::Parameter"
	unreadable := clouddriver.Resource{ID: "aws/" + param + "/us-east-1/app/unreadable", Type: param, Scope: "us-east-1", Name: "/app", Deletable: true}
	r := driverBacked(t, []clouddriver.Resource{unreadable}, NewEC2KeyPairs(), kp, IdentifyByProperty("KeyPairId"), SkipWhenCascadeKept(param, "/ec2/keypair/", "KeyPairId", NewSSMParameter(), "LastModifiedDate"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, []string{kp + " with properties"}, clouddrivertest.Lists(t), "no key pair, so no parameter is read")

	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + kp + "/us-east-1/doomed", Type: kp, Scope: "us-east-1", Name: "doomed", Deletable: true, Properties: json.RawMessage(`{"KeyPairId":"key-1"}`)},
		{ID: "aws/" + kp + "/us-east-1/kept", Type: kp, Scope: "us-east-1", Name: "kept", Deletable: true, Properties: json.RawMessage(`{"KeyPairId":"key-2"}`)},
		unreadable,
	}, NewEC2KeyPairs(), kp, IdentifyByProperty("KeyPairId"), SkipWhenCascadeKept(param, "/ec2/keypair/", "KeyPairId", NewSSMParameter(), "LastModifiedDate"))
	keepDoomed := config.Config{EC2KeyPairs: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}
	ids, err = r.GetAndSetIdentifiers(context.Background(), keepDoomed)
	require.NoError(t, err, "only the key pairs whose parameter is unknown are left out")
	require.Empty(t, ids)
	require.Equal(t, []string{kp + " with properties", param + " with properties"}, clouddrivertest.Lists(t))
}

// A key pair whose delete takes its Systems Manager parameter goes only when the run deletes that
// parameter too: the run selects ssm-parameter, and the parameter passes every rule of its section,
// dated by when it last changed. One with no parameter goes either way.
func TestAKeyPairGoesOnlyWhenTheRunDeletesItsParameter(t *testing.T) {
	const kp, param = "AWS::EC2::KeyPair", "AWS::SSM::Parameter"
	changed := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + kp + "/us-east-1/with-param", Type: kp, Scope: "us-east-1", Name: "with-param", Deletable: true, Properties: json.RawMessage(`{"KeyPairId":"key-1"}`)},
		{ID: "aws/" + kp + "/us-east-1/bare", Type: kp, Scope: "us-east-1", Name: "bare", Deletable: true, Properties: json.RawMessage(`{"KeyPairId":"key-2"}`)},
		{ID: "aws/" + param + "/us-east-1/ec2/keypair/key-1", Type: param, Scope: "us-east-1", Name: "/ec2/keypair/key-1", Deletable: true, Properties: json.RawMessage(`{"LastModifiedDate":"` + changed + `"}`)},
	}, NewEC2KeyPairs(), kp, IdentifyByProperty("KeyPairId"), SkipWhenCascadeKept(param, "/ec2/keypair/", "KeyPairId", NewSSMParameter(), "LastModifiedDate"))
	list := func(ctx context.Context, cfg config.Config) []string {
		t.Helper()
		ids, err := r.GetAndSetIdentifiers(ctx, cfg)
		require.NoError(t, err)
		return ids
	}
	every := WithSelection(context.Background(), func(string) bool { return true })
	notParameters := WithSelection(context.Background(), func(rt string) bool { return rt != "ssm-parameter" })
	require.Equal(t, []string{"key-2"}, list(context.Background(), config.Config{}), "a run that does not say what it deletes keeps the parameter")
	require.Equal(t, []string{"key-2"}, list(notParameters, config.Config{}), "a run that leaves out ssm-parameter keeps it")
	require.Equal(t, []string{"key-1", "key-2"}, list(every, config.Config{}))
	recent := time.Now().Add(-time.Hour)
	require.Equal(t, []string{"key-2"}, list(every, config.Config{SSMParameter: config.ResourceType{IncludeRule: config.FilterRule{TimeAfter: &recent}}}),
		"the parameter changed before the time its section takes")
	require.Equal(t, []string{"key-2"}, list(every, config.Config{SSMParameter: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: matching(`^/ec2/`)}}}),
		"its section excludes the parameter by name")
}

// What another type tells of a type's resources is listed only when a resource of the type needs
// it, so a region where the type has none reads nothing more, and an unreadable guard fails nothing.
func TestAListReadsWhatGuardsItOnlyWhenNeeded(t *testing.T) {
	const dhcp, vpc, alias = "AWS::EC2::DHCPOptions", "AWS::EC2::VPC", "AWS::KMS::Alias"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + vpc + "/us-east-1/vpc-1/unreadable", Type: vpc, Scope: "us-east-1"},
		{ID: "aws/" + alias + "/us-east-1/alias/a/unreadable", Type: alias, Scope: "us-east-1"},
	}, NewEC2DhcpOptions(), dhcp, SkipWhenNamedBy(vpc, "DhcpOptionsId", "IsDefault", "true"), SkipWhenReferencedBy(vpc),
		NamesFromReferencing(alias, "TargetKeyId", "alias/", nil), TagsFromParent(alias, "AliasName"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, []string{dhcp + " with properties"}, clouddrivertest.Lists(t))
}

// A dependent the driver says AWS deletes only with the resource being deleted, as a VPC's main route
// table, is left for AWS and named in no failure; one the driver could not read is named as such.
func TestADependentThatGoesOnlyWithItsParentIsNoCause(t *testing.T) {
	const vpc, rt = "AWS::EC2::VPC", "AWS::EC2::RouteTable"
	v := "aws/" + vpc + "/us-east-1/vpc-1/refused"
	main, unread := "aws/"+rt+"/us-east-1/rtb-main", "aws/"+rt+"/us-east-1/rtb-unread"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: main, Type: rt, Scope: "us-east-1", NotDeletableReason: "it is its VPC's main route table, which AWS deletes only with the VPC", References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
		{ID: unread, Type: rt, Scope: "us-east-1", NotDeletableReason: "the driver could not read it", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}, References: []clouddriver.Reference{{ID: v, Property: "VpcId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(rt))
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.NotContains(t, results[0].Error.Error(), main)
	require.ErrorContains(t, results[0].Error, unread+" was not deleted: the cloud driver could not read it: accessDenied: denied")
}

// A hosted zone's delete leaves the NS and SOA records at its apex, which Route 53 deletes with it,
// and names neither in a failure, and deletes its other records first.
func TestAZonesDeleteLeavesItsApexRecords(t *testing.T) {
	const zone, record = "AWS::Route53::HostedZone", "AWS::Route53::RecordSet"
	z := "aws/" + zone + "/global/Z1/refused"
	rec := func(name, typ string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + record + "/global/" + name + "-" + typ, Type: record, Scope: "global", Deletable: typ != "SOA",
			Properties: json.RawMessage(`{"HostedZoneId":"Z1","Name":"` + name + `","Type":"` + typ + `"}`)}
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: z, Type: zone, Scope: "global", Name: "example.com.", Deletable: true, Properties: json.RawMessage(`{"Id":"Z1","Name":"example.com."}`)},
		rec("example.com.", "NS"), rec("example.com.", "SOA"), rec("www.example.com.", "A"), rec("sub.example.com.", "NS"),
	}, NewRoute53HostedZone(), zone, Global(), AlsoDeleteMatching(record, "HostedZoneId", "Id", ZoneApexRecord))
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.NotContains(t, results[0].Error.Error(), "SOA")
	require.Equal(t, []string{rec("www.example.com.", "A").ID, rec("sub.example.com.", "NS").ID}, clouddrivertest.Deleted(t))
}

// A round lists each type its deletes read once, with properties when any of them reads those, even
// when one reads them and another does not.
func TestARoundListsEachTypeOnceForEveryPass(t *testing.T) {
	const snapshot, image = "AWS::EC2::Snapshot", "AWS::EC2::Image"
	s := "aws/" + snapshot + "/us-east-1/snap-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: s, Type: snapshot, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"SnapshotId":"snap-1"}`)},
		{ID: "aws/" + image + "/us-east-1/ami-1", Type: image, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: s, Property: "BlockDeviceMappings.Ebs.SnapshotId"}}},
		{ID: "aws/" + image + "/us-east-1/ami-2", Type: image, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"BlockDeviceMappings":[{"Ebs":{"SnapshotId":"snap-1"}}]}`)},
	}, NewSnapshots(), snapshot, NoName(), AlsoDelete(image), AlsoDeleteMatching(image, "BlockDeviceMappings.Ebs.SnapshotId", "SnapshotId"))
	_, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, []string{snapshot + " with properties", image + " with properties"}, clouddrivertest.Lists(t))
}

// A delete that fails after what goes with it first failed names why: a dependent the driver refused
// to delete, one it cannot delete, and a property it could not clear.
func TestAFailedDeleteNamesWhatDidNotGoFirst(t *testing.T) {
	const instance, eip = "AWS::EC2::Instance", "AWS::EC2::EIP"
	vm := "aws/" + instance + "/us-east-1/i-1/refused"
	refused, locked := "aws/"+eip+"/us-east-1/eipalloc-1/refused", "aws/"+eip+"/us-east-1/eipalloc-2"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: vm, Type: instance, Scope: "us-east-1", Name: "vm", Deletable: true},
		{ID: refused, Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: vm, Property: "InstanceId"}}},
		{ID: locked, Type: eip, Scope: "us-east-1", NotDeletableReason: "AWS keeps it", References: []clouddriver.Reference{{ID: vm, Property: "InstanceId"}}},
	}, NewEC2Instances(), instance, AlsoDelete(eip))
	ids, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.ErrorContains(t, ids[0].Error, "something still uses "+vm)
	require.ErrorContains(t, ids[0].Error, refused+" was not deleted: dependencyViolation")
	require.ErrorContains(t, ids[0].Error, locked+" was not deleted: not deletable: AWS keeps it")
	require.True(t, util.IsWarningError(ids[0].Error), "the delete's own error still decides")

	const policy, role = "AWS::IAM::ManagedPolicy", "AWS::IAM::Role"
	arn := "arn:aws:iam::111122223333:policy/boundary"
	stuck := "aws/" + role + "/global/stuck/unstampable"
	r = driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + policy + "/global/" + arn + "/refused", Type: policy, Scope: "global", Name: "boundary", Deletable: true, Properties: json.RawMessage(`{"PolicyArn":"` + arn + `"}`)},
		{ID: stuck, Type: role, Scope: "global", UID: "AROA1", Deletable: true, Properties: json.RawMessage(`{"PermissionsBoundary":"` + arn + `"}`)},
	}, NewIAMPolicies(), policy, Global(), AlsoUnset("PermissionsBoundary", "PolicyArn", role))
	ids, err = r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.ErrorContains(t, ids[0].Error, "the PermissionsBoundary of "+stuck+" was not cleared: accessDenied")
}

// listAll lists r with an empty config.
func listAll(t *testing.T, r AwsResource) []string {
	t.Helper()
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	return ids
}

// Nothing goes first for a resource the driver will refuse to delete, so its delete fails without
// taking what it uses; one whose protection the driver lifts still has its Elastic IP released.
func TestNothingGoesFirstForAResourceTheDriverWillRefuse(t *testing.T) {
	const instance, eip = "AWS::EC2::Instance", "AWS::EC2::EIP"
	locked, liftable := "aws/"+instance+"/us-east-1/i-locked", "aws/"+instance+"/us-east-1/i-liftable"
	freed := "aws/" + eip + "/us-east-1/eipalloc-2"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: locked, Type: instance, Scope: "us-east-1", Name: "locked", NotDeletableReason: "AWS manages it"},
		{ID: liftable, Type: instance, Scope: "us-east-1", Name: "liftable", NotDeletableReason: "its termination protection is on", Liftable: true},
		{ID: "aws/" + eip + "/us-east-1/eipalloc-1", Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: locked, Property: "InstanceId"}}},
		{ID: freed, Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: liftable, Property: "InstanceId"}}},
	}, NewEC2Instances(), instance, LiftProtections(), AlsoDelete(eip))
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.Error(t, err)
	require.ErrorContains(t, results[0].Error, "notDeletable")
	require.NoError(t, results[1].Error)
	require.Equal(t, []string{freed, liftable}, clouddrivertest.Deleted(t))
}

// ThenDelete deletes nothing after a delete when the driver could not read a resource of the deleted
// one's type, which may still use what would go: a snapshot an unreadable AMI may use stays.
func TestThenDeleteDeletesNothingWhenAnotherIsUnreadable(t *testing.T) {
	const img, snap = "AWS::EC2::Image", "AWS::EC2::Snapshot"
	ami := "aws/" + img + "/us-east-1/ami-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: ami, Type: img, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"ImageId":"ami-1","BlockDeviceMappings":[{"Ebs":{"SnapshotId":"snap-1"}}]}`)},
		{ID: "aws/" + img + "/us-east-1/ami-2", Type: img, Scope: "us-east-1", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
		{ID: "aws/" + snap + "/us-east-1/snap-1", Type: snap, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"SnapshotId":"snap-1"}`)},
	}, NewAMIs(), img, IdentifyByProperty("ImageId"), ThenDelete(snap, "SnapshotId", "BlockDeviceMappings.Ebs.SnapshotId"))
	ids := listAll(t, r)
	require.Equal(t, []string{"ami-1"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{ami}, clouddrivertest.Deleted(t))
}

// The batches of one round list each type of what goes with them once, and send nothing an earlier
// batch deleted; a round that sends an identifier again lists afresh.
func TestEachRoundListsWhatGoesFirstOnce(t *testing.T) {
	const instance, eip = "AWS::EC2::Instance", "AWS::EC2::EIP"
	one, two := "aws/"+instance+"/us-east-1/i-1", "aws/"+instance+"/us-east-1/i-2"
	shared := "aws/" + eip + "/us-east-1/eipalloc-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: one, Type: instance, Scope: "us-east-1", Name: "one", Deletable: true},
		{ID: two, Type: instance, Scope: "us-east-1", Name: "two", Deletable: true},
		// The stand-in keeps listing what it deleted, so a fresh list would send this again.
		{ID: shared, Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: one, Property: "InstanceId"}, {ID: two, Property: "NetworkInterfaces.InstanceId"}}},
	}, NewEC2Instances(), instance, AlsoDelete(eip))
	require.Equal(t, []string{"i-1", "i-2"}, listAll(t, r))
	for _, batch := range []string{"i-1", "i-2"} {
		_, err := r.Nuke(context.Background(), []string{batch})
		require.NoError(t, err)
	}
	require.Equal(t, []string{shared, one, two}, clouddrivertest.Deleted(t))
	_, err := r.Nuke(context.Background(), []string{"i-1"})
	require.NoError(t, err)
	require.Equal(t, []string{shared, one, two, shared, one}, clouddrivertest.Deleted(t), "a retry is a new round")
}

// A VPC's delete leaves a kept VPC's route table by the type its list read for each VPC, not by
// reading a type out of a driver ID, which the protocol says is opaque.
func TestAKeptResourceIsKnownByItsListedType(t *testing.T) {
	const vpc, pcx, rt = "AWS::EC2::VPC", "AWS::EC2::VPCPeeringConnection", "AWS::EC2::RouteTable"
	opaque := func(n string) string { return "opaque-" + n }
	r := driverBacked(t, []clouddriver.Resource{
		{ID: opaque("a"), NativeID: "vpc-a", Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "doomed"}, Deletable: true},
		{ID: opaque("b"), NativeID: "vpc-b", Type: vpc, Scope: "us-east-1", Tags: map[string]string{"Name": "kept"}, Deletable: true},
		{ID: opaque("pcx"), NativeID: "pcx-1", Type: pcx, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: opaque("a"), Property: "VpcId"}, {ID: opaque("b"), Property: "PeerVpcId"}}},
		{ID: opaque("rtb-a"), NativeID: "rtb-a", Type: rt, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: opaque("a"), Property: "VpcId"}, {ID: opaque("pcx"), Property: "Routes.VpcPeeringConnectionId"}}},
		{ID: opaque("rtb-b"), NativeID: "rtb-b", Type: rt, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: opaque("b"), Property: "VpcId"}, {ID: opaque("pcx"), Property: "Routes.VpcPeeringConnectionId"}}},
	}, NewEC2VPC(), vpc, NameFromTag("Name"), AlsoDelete(pcx), AlsoDelete(rt))
	cfg := config.Config{VPC: config.EC2ResourceType{ResourceType: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: matching("^doomed$")}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{opaque("pcx"), opaque("rtb-a"), opaque("a")}, clouddrivertest.Deleted(t))
}

// Every path that deletes what goes with a delete reads the driver's answers as the type's own
// delete does: a status the protocol does not define is a failure, and AlsoDeleteAllOf sends neither
// a resource the driver could not read nor one it cannot delete.
func TestWhatGoesFirstEndsAsTheTypesOwnDeleteDoes(t *testing.T) {
	const session, member = "AWS::Macie::Session", "AWS::Macie::Member"
	s := "aws/" + session + "/us-east-1/111122223333/refused"
	m := func(account string) string { return "aws/" + member + "/us-east-1/" + account }
	r := driverBacked(t, []clouddriver.Resource{
		{ID: s, Type: session, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"Status":"ENABLED"}`)},
		{ID: m("1/odd"), Type: member, Scope: "us-east-1", Deletable: true},
		{ID: m("2"), Type: member, Scope: "us-east-1", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
		{ID: m("3"), Type: member, Scope: "us-east-1", NotDeletableReason: "its invitation is pending"},
	}, NewMacieMember(), session, IdentifyByProperty("Status"), NoName(), AlsoDeleteAllOf(member))
	results, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.ErrorContains(t, results[0].Error, m("1/odd")+" was not deleted: the driver answered pending")
	require.ErrorContains(t, results[0].Error, m("2")+" was not deleted: the cloud driver could not read it")
	require.ErrorContains(t, results[0].Error, m("3")+" was not deleted: not deletable: its invitation is pending")
	require.Equal(t, [][]string{{m("1/odd")}, {s}}, clouddrivertest.DeleteCalls(t))
}

// SkipWhenTagged with no values leaves out a resource that carries a tag key, whatever its value, as
// cloud-nuke's own code leaves out a snapshot AWS Backup made.
func TestSkipWhenTaggedLeavesOutWhatCarriesTheKey(t *testing.T) {
	const typ = "AWS::EC2::Snapshot"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/snap-1", Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{"team": "a"}},
		{ID: "aws/" + typ + "/us-east-1/snap-2", Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{"aws:backup:source-resource": "arn:aws:ec2:us-east-1:1:volume/vol-1"}},
		{ID: "aws/" + typ + "/us-east-1/snap-3", Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{"aws:backup:source-resource": ""}},
	}, NewSnapshots(), typ, NoName(), SkipWhenTagged("aws:backup:source-resource"))
	require.Equal(t, []string{"snap-1"}, listAll(t, r))
}

// FirstSeenAgeOnly ages a resource by its first-seen tag even when the driver reports when it was
// made, as cloud-nuke's own code ages a VPC endpoint: an endpoint made long ago that the run first
// saw an hour ago is too new, and one with no tag is stamped and counts as seen now.
func TestFirstSeenAgeOnlyIgnoresTheCreationTime(t *testing.T) {
	const typ = "AWS::EC2::VPCEndpoint"
	made := time.Now().Add(-48 * time.Hour)
	seen := util.FormatTimestamp(time.Now().Add(-30 * time.Minute))
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/vpce-1", Type: typ, Scope: "us-east-1", CreatedAt: &made, Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: seen}, Properties: json.RawMessage(`{"Tags":[]}`)},
		{ID: "aws/" + typ + "/us-east-1/vpce-2", Type: typ, Scope: "us-east-1", CreatedAt: &made, Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	}, NewEC2Endpoints(), typ, FirstSeenAgeOnly())
	cutoff := time.Now().Add(-time.Hour)
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, config.Config{EC2Endpoint: config.EC2ResourceType{ResourceType: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}})
	require.NoError(t, err)
	require.Empty(t, ids)
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/vpce-2 "), updates[0])
}

// DeepestFirst deletes the resources of a type that go first by a number, the highest first, each
// depth in a call of its own, as an IPAM's pools go child before parent, though a pool names its
// source pool by no reference; one with no number goes last.
func TestDeepestFirstOrdersWhatGoesFirstByDepth(t *testing.T) {
	const ipam, pool = "AWS::EC2::IPAM", "AWS::EC2::IPAMPool"
	i := "aws/" + ipam + "/us-east-1/ipam-1"
	p := func(n string) string { return "aws/" + pool + "/us-east-1/ipam-pool-" + n }
	in := func(n, depth string) clouddriver.Resource {
		props := `{}`
		if depth != "" {
			props = `{"PoolDepth":` + depth + `}`
		}
		return clouddriver.Resource{ID: p(n), Type: pool, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: i, Property: "IpamId"}}, Properties: json.RawMessage(props)}
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: i, Type: ipam, Scope: "us-east-1", Deletable: true},
		in("top", "1"), in("bottom", "3"), in("unknown", ""), in("middle", "2"), in("other-top", "1"),
	}, NewEC2IPAM(), ipam, AlsoDelete(pool), DeepestFirst(pool, "PoolDepth"))
	_, err := r.Nuke(context.Background(), listAll(t, r))
	require.NoError(t, err)
	require.Equal(t, [][]string{{p("bottom")}, {p("middle")}, {p("top"), p("other-top")}, {p("unknown")}, {i}}, clouddrivertest.DeleteCalls(t))
}

// TagsFromParent filters a resource on the tags of the resource of another type it names, as
// cloud-nuke's own code filters a Lambda layer version on its layer's tags, by the layer's name or
// ARN; a version whose layer the driver did not list, or could not read, is left out.
func TestTagsFromParentFiltersOnTheParentsTags(t *testing.T) {
	const layer, version = "AWS::Lambda::Layer", "AWS::Lambda::LayerVersion"
	arn := func(name string) string { return "arn:aws:lambda:us-east-1:111122223333:layer:" + name }
	v := func(name, n, named string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + version + "/us-east-1/" + arn(name) + ":" + n, Type: version, Scope: "us-east-1", Deletable: true, Properties: json.RawMessage(`{"LayerName":"` + named + `"}`)}
	}
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + layer + "/us-east-1/" + arn("app"), Type: layer, Scope: "us-east-1", Name: "app", Deletable: true, Tags: map[string]string{"team": "a"}},
		{ID: "aws/" + layer + "/us-east-1/" + arn("kept"), Type: layer, Scope: "us-east-1", Name: "kept", Deletable: true, Tags: map[string]string{"team": "a", "cloud-nuke-excluded": "true"}},
		{ID: "aws/" + layer + "/us-east-1/" + arn("locked"), Type: layer, Scope: "us-east-1", ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
		v("app", "1", "app"), v("app", "2", arn("app")), v("kept", "1", "kept"), v("locked", "1", "locked"), v("gone", "1", "gone"),
	}, NewLambdaLayers(), version, NameFromProperty("LayerName"), TagsFromParent(layer, "LayerName"), SkipWhenTagged("cloud-nuke-excluded"))
	cfg := config.Config{LambdaLayer: config.ResourceType{IncludeRule: config.FilterRule{Tags: map[string]config.Expression{"team": {RE: *regexp.MustCompile("^a$")}}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{arn("app") + ":1", arn("app") + ":2"}, ids)
}

// A delete never names one driver ID twice, which the driver refuses whole: an identifier the run
// sends twice, and a resource that goes first by two options, are each sent once.
func TestADeleteNamesEachResourceOnce(t *testing.T) {
	const instance, eip = "AWS::EC2::Instance", "AWS::EC2::EIP"
	vm, address := "aws/"+instance+"/us-east-1/i-1", "aws/"+eip+"/us-east-1/eipalloc-1"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: vm, Type: instance, Scope: "us-east-1", Name: "vm", Deletable: true},
		{ID: address, Type: eip, Scope: "us-east-1", Deletable: true, References: []clouddriver.Reference{{ID: vm, Property: "InstanceId"}}},
	}, NewEC2Instances(), instance, AlsoDelete(eip), AlsoDelete(eip))
	require.Equal(t, []string{"i-1"}, listAll(t, r))
	results, err := r.Nuke(context.Background(), []string{"i-1", "i-1"})
	require.NoError(t, err)
	for _, res := range results {
		require.NoError(t, res.Error)
	}
	require.Equal(t, [][]string{{address}, {vm}}, clouddrivertest.DeleteCalls(t))
}

// FirstSeenAgeFromNextRunWhenTimed leaves out a resource the run stamps first only when the config
// sets a time filter, as cloud-nuke's own code leaves out a new OpenSearch domain: its age is then the
// run's clock, which a run that takes what is newer than an hour would otherwise take.
func TestFirstSeenAgeFromNextRunWhenTimedLeavesOutWhatItStampsUnderATimeFilter(t *testing.T) {
	const typ = "AWS::OpenSearchService::Domain"
	seen := time.Now().Add(-30 * time.Minute)
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/seen", Type: typ, Scope: "us-east-1", Name: "seen", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(seen)}},
		{ID: "aws/" + typ + "/us-east-1/new", Type: typ, Scope: "us-east-1", Name: "new", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	}, NewOpenSearchDomains(), typ, FirstSeenAgeFromNextRunWhenTimed())
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	cutoff := time.Now().Add(-time.Hour)
	ids, err := r.GetAndSetIdentifiers(run, config.Config{OpenSearchDomain: config.ResourceType{IncludeRule: config.FilterRule{TimeAfter: &cutoff}}})
	require.NoError(t, err)
	require.Equal(t, []string{"seen"}, ids, "the domain stamped this run waits for a later one")
	require.Equal(t, 0, r.(interface{ UndatedCount() int }).UndatedCount(), "its age is known")
	ids, err = r.GetAndSetIdentifiers(run, config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"seen", "new"}, ids, "without a time filter, the stamped domain is taken")
	require.Len(t, clouddrivertest.Updated(t), 2)
}

// IgnoreCreationTime dates a resource only by TimeFromProperty's property, as cloud-nuke's own code
// dates an EC2 instance only by its LaunchTime: an instance made long ago and started again now is
// new, and one with no LaunchTime has no age, rather than the age of when it was made.
func TestIgnoreCreationTimeDatesOnlyByTheProperty(t *testing.T) {
	const typ = "AWS::EC2::Instance"
	made := time.Now().Add(-48 * time.Hour)
	launched := func(at time.Time) json.RawMessage {
		return json.RawMessage(`{"LaunchTime":"` + at.UTC().Format(time.RFC3339) + `"}`)
	}
	fixtures := []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/i-restarted", Type: typ, Scope: "us-east-1", CreatedAt: &made, Deletable: true, Tags: map[string]string{}, Properties: launched(time.Now())},
		{ID: "aws/" + typ + "/us-east-1/i-old", Type: typ, Scope: "us-east-1", CreatedAt: &made, Deletable: true, Tags: map[string]string{}, Properties: launched(made)},
		{ID: "aws/" + typ + "/us-east-1/i-unknown", Type: typ, Scope: "us-east-1", CreatedAt: &made, Deletable: true, Tags: map[string]string{}, Properties: json.RawMessage(`{}`)},
	}
	cutoff := time.Now().Add(-time.Hour)
	olderThanAnHour := config.Config{EC2: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}
	r := driverBacked(t, fixtures, NewEC2Instances(), typ, TimeFromProperty("LaunchTime"), IgnoreCreationTime("v1.2.3"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), olderThanAnHour)
	require.NoError(t, err)
	require.Equal(t, []string{"i-old"}, ids)
	require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount())

	// Without it, the instance with no LaunchTime is dated by when it was made.
	r = driverBacked(t, fixtures, NewEC2Instances(), typ, TimeFromProperty("LaunchTime"))
	ids, err = r.GetAndSetIdentifiers(context.Background(), olderThanAnHour)
	require.NoError(t, err)
	require.Equal(t, []string{"i-old", "i-unknown"}, ids)
}

// A run with a time filter on a type IgnoreCreationTime dates says once, naming the driver's version,
// when the driver reported the property for none of the type's resources, since a driver release
// older than the one IgnoreCreationTime names reports none, and the filter then leaves every
// resource alone. One that reports it for some of them says nothing, and so does a run with no time
// filter.
func TestADriverThatReportsNoTimeForATypeIsToldOnce(t *testing.T) {
	const typ = "AWS::EC2::Instance"
	clouddrivertest.UseDriverVersion(t, "0.1.0-alpha.11")
	untimed.Delete("ec2")
	t.Cleanup(func() { untimed.Delete("ec2") })
	instance := func(id, props string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + id, Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: json.RawMessage(props)}
	}
	var said bytes.Buffer
	previous := pterm.Warning.Writer
	pterm.Warning.Writer = &said
	t.Cleanup(func() { pterm.Warning.Writer = previous })
	cutoff := time.Now().Add(-time.Hour)
	timed := config.Config{EC2: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}
	list := func(cfg config.Config, fixtures ...clouddriver.Resource) {
		r := driverBacked(t, fixtures, NewEC2Instances(), typ, TimeFromProperty("LaunchTime"), IgnoreCreationTime("v0.1.0-alpha.12"))
		_, err := r.GetAndSetIdentifiers(context.Background(), cfg)
		require.NoError(t, err)
	}

	list(config.Config{}, instance("i-1", `{}`))
	list(timed, instance("i-1", `{}`), instance("i-2", `{"LaunchTime":"2020-01-02T03:04:05Z"}`))
	require.Empty(t, said.String(), "a driver that reports it for some, or a run with no time filter, says nothing")

	list(timed, instance("i-1", `{}`), instance("i-2", `{}`))
	list(timed, instance("i-3", `{}`))
	require.Equal(t, 1, strings.Count(said.String(), "reported no LaunchTime"), said.String())
	require.Contains(t, said.String(), "The cloud driver 0.1.0-alpha.11 reported no LaunchTime for any of the 2 ec2 resources it listed in us-east-1")
	require.Contains(t, said.String(), "v0.1.0-alpha.12")
}

// RefuseWhenSet reads each resource again as its delete starts and fails, without sending it to the
// driver, one whose property still holds a value, with AWS's error code, as AWS refuses cloud-nuke's
// own delete of a cluster still in a global database. What an earlier delete took off since the list
// no longer counts.
func TestRefuseWhenSetFailsWhatStillHoldsTheProperty(t *testing.T) {
	const typ = "AWS::RDS::DBCluster"
	held, free := "aws/"+typ+"/us-east-1/db-1", "aws/"+typ+"/us-east-1/db-2"
	cluster := func(id, name, props string) clouddriver.Resource {
		return clouddriver.Resource{ID: id, Type: typ, Scope: "us-east-1", Name: name, UID: id, Deletable: true, Tags: map[string]string{}, Properties: json.RawMessage(props)}
	}
	r := driverBacked(t, []clouddriver.Resource{
		cluster(held, "db-1", `{"GlobalClusterIdentifier":"g-1"}`),
		cluster(free, "db-2", `{"GlobalClusterIdentifier":""}`),
	}, NewDBClusters(), typ, RefuseWhenSet("GlobalClusterIdentifier", "InvalidDBClusterStateFault"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"db-1", "db-2"}, ids, "both are listed, as cloud-nuke's own code lists them")
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err, "AWS's refusal warns, as it does for cloud-nuke's own delete")
	byID := map[string]error{}
	for _, res := range results {
		byID[res.Identifier] = res.Error
	}
	require.NoError(t, byID["db-2"])
	require.ErrorContains(t, byID["db-1"], "InvalidDBClusterStateFault")
	require.True(t, util.IsWarningError(byID["db-1"]))
	require.Equal(t, [][]string{{free}}, clouddrivertest.DeleteCalls(t), "the held cluster is never sent")

	// Detached from its global database since, so a later delete deletes it.
	require.NoError(t, r.(*driverResource).Client.Close())
	clouddrivertest.Use(t, "aws", []clouddriver.Resource{cluster(held, "db-1", `{}`)})
	r.Init(aws.Config{Region: "us-east-1"}, "")
	results, err = r.Nuke(context.Background(), []string{"db-1"})
	require.NoError(t, err)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{held}, clouddrivertest.Deleted(t))
}

// RefuseWhileHeld fails, without sending it to the driver, a resource that a resource of another type
// in any scope still names, as AWS refuses cloud-nuke's own delete of a global database that still has
// a member cluster in any region; when the driver cannot list them all, every one fails.
func TestRefuseWhileHeldFailsWhatAResourceAnywhereStillHolds(t *testing.T) {
	const global, cluster = "AWS::RDS::GlobalCluster", "AWS::RDS::DBCluster"
	g := func(name string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + global + "/global/" + name, Type: global, Scope: "global", Deletable: true, Tags: map[string]string{},
			Properties: json.RawMessage(`{"GlobalClusterIdentifier":"` + name + `"}`)}
	}
	member := clouddriver.Resource{ID: "aws/" + cluster + "/eu-west-1/db-1", Type: cluster, Scope: "eu-west-1", Deletable: true, Tags: map[string]string{},
		Properties: json.RawMessage(`{"DBClusterIdentifier":"db-1","GlobalClusterIdentifier":"g-1"}`)}
	refuse := RefuseWhileHeld("InvalidGlobalClusterStateFault", "GlobalClusterIdentifier", "GlobalClusterIdentifier", cluster)

	r := driverBacked(t, []clouddriver.Resource{g("g-1"), g("g-2"), member}, NewDBGlobalClusters(), global, Global(), refuse)
	ids := listAll(t, r)
	require.Equal(t, []string{"g-1", "g-2"}, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.Error(t, err)
	require.ErrorContains(t, results[0].Error, "InvalidGlobalClusterStateFault")
	require.ErrorContains(t, results[0].Error, "db-1 in eu-west-1")
	require.NoError(t, results[1].Error)
	require.Equal(t, []string{"aws/" + global + "/global/g-2"}, clouddrivertest.Deleted(t))

	unread := member
	unread.ID = "aws/" + cluster + "/us-west-2/db-2/unreadable"
	r = driverBacked(t, []clouddriver.Resource{g("g-2"), unread}, NewDBGlobalClusters(), global, Global(), refuse)
	results, err = r.Nuke(context.Background(), listAll(t, r))
	require.Error(t, err)
	require.ErrorContains(t, results[0].Error, "could not list "+cluster+" everywhere")
	// The driver's reason reads as an AWS error, as a failed delete's does.
	var apiErr smithy.APIError
	require.ErrorAs(t, results[0].Error, &apiErr)
	require.Equal(t, "accessDenied", apiErr.ErrorCode())
	require.Empty(t, clouddrivertest.Deleted(t))
}

// A driver's error reads as the AWS error cloud-nuke's own checks know. AWS's own code decides
// whether it warns, so a dependency AWS calls DeleteConflict or TrafficPolicyInUse fails, as it does
// through cloud-nuke's own code, and one with no code warns as DependencyViolation does. A throttle
// pauses the run. A delete the limit ended once AWS had it warns where the limit warns, as an AWS SDK
// waiter that ran out does, and fails where it fails, as cloud-nuke's own polling does; one it ended
// before it began fails.
func TestADriverErrorReadsAsTheAWSErrorCloudNukesChecksKnow(t *testing.T) {
	for _, c := range []struct {
		err              *clouddriver.Error
		limit            deleteLimit
		warns, throttles bool
	}{
		{err: &clouddriver.Error{Kind: "dependencyViolation", Message: "in use"}, warns: true},
		{err: &clouddriver.Error{Kind: "dependencyViolation", CloudCode: "DependencyViolation"}, warns: true},
		{err: &clouddriver.Error{Kind: "dependencyViolation", CloudCode: "InvalidDBParameterGroupState"}, warns: true},
		{err: &clouddriver.Error{Kind: "dependencyViolation", CloudCode: "TrafficPolicyInUse"}},
		{err: &clouddriver.Error{Kind: "dependencyViolation", CloudCode: "DeleteConflict"}},
		{err: &clouddriver.Error{Kind: "conflict", CloudCode: "ResourceConflict"}},
		{err: &clouddriver.Error{Kind: "throttled", CloudCode: "Throttling"}, throttles: true},
		{err: &clouddriver.Error{Kind: "accessDenied", CloudCode: "AccessDeniedException", Message: "with an explicit deny in a service control policy"}, warns: true},
		{err: &clouddriver.Error{Kind: "accessDenied", CloudCode: "AccessDenied", Message: "with an explicit deny in a service control policy"}},
		{err: &clouddriver.Error{Kind: "notDeletable", Message: "it is protected"}},
		{err: &clouddriver.Error{Kind: "timedOut"}, limit: warnsAfter(5 * time.Minute), warns: true},
		{err: &clouddriver.Error{Kind: "timedOut"}, limit: failsAfter(15 * time.Minute)},
		{err: &clouddriver.Error{Kind: "timedOut"}},
		{err: &clouddriver.Error{Kind: "cancelled"}, limit: warnsAfter(5 * time.Minute)},
	} {
		err := awsError(fmt.Errorf("deleting: %w", c.err), c.limit)
		require.Equal(t, c.warns, util.IsWarningError(err), "%+v warns", *c.err)
		require.Equal(t, c.throttles, util.IsThrottlingError(err), "%+v throttles", *c.err)
		var kept *clouddriver.Error
		require.ErrorAs(t, err, &kept, "the driver's own error is kept")
	}
	require.NoError(t, awsError(nil, warnsAfter(time.Minute)))
	plain := errors.New("not the driver's")
	require.Equal(t, plain, awsError(plain, warnsAfter(time.Minute)))
}

// A list's error reads as an AWS error too, so a type the run cannot list fails as cloud-nuke's own
// code fails.
func TestAListsErrorReadsAsAnAWSError(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	r := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/app/unreadable", Type: typ, Scope: "us-east-1", Name: "app", Deletable: true},
	}, NewRdsParameterGroup(), typ)
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	var apiErr smithy.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, "accessDenied", apiErr.ErrorCode())
}

// A region the driver leaves out of a list holds nothing for the run. One whose reason may hide
// resources is told to a person; one where AWS does not offer the type is not.
func TestADisabledRegionIsToldOnlyWhenItMayHoldResources(t *testing.T) {
	const typ = "AWS::RDS::DBParameterGroup"
	clouddrivertest.DisableScopes(t, map[string]string{"eu-south-2": "regionNotEnabled", "ap-east-2": "notOffered"})
	c := driverBacked(t, []clouddriver.Resource{
		{ID: "aws/" + typ + "/eu-south-2/app", Type: typ, Scope: "eu-south-2", Name: "app", Deletable: true},
	}, NewRdsParameterGroup(), typ).(*driverResource).Client
	var said bytes.Buffer
	previous := pterm.Warning.Writer
	pterm.Warning.Writer = &said
	t.Cleanup(func() { pterm.Warning.Writer = previous })
	for _, region := range []string{"eu-south-2", "ap-east-2"} {
		found, err := listIn(context.Background(), c, typ, region, false)
		require.NoError(t, err)
		require.Empty(t, found)
	}
	require.Contains(t, said.String(), "eu-south-2")
	require.NotContains(t, said.String(), "ap-east-2")
}
