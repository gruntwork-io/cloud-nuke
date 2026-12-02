package resources

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

var stands int

func driverBacked(t *testing.T, resources []clouddriver.Resource, r AwsResource, driverType string, opts ...DriverBackedOption) AwsResource {
	t.Helper()
	// The driver's AWS IDs end in the cloud's own identifier, which it reports as cloudId.
	for i := range resources {
		if resources[i].CloudID == "" {
			resources[i].CloudID = strings.SplitN(resources[i].ID, "/", 4)[3]
		}
	}
	clouddrivertest.Use(t, "aws", resources)
	// cloud-nuke starts one driver per account, so each stand-in gets an account of its own.
	stands++
	account := fmt.Sprintf("%012d", stands)
	driverAccount = func(context.Context, aws.Config) (string, error) { return account, nil }
	t.Cleanup(func() { driverAccount = accountOf })
	d := DriverBacked(r, driverType, opts...)
	d.Init(aws.Config{Region: "us-east-1"})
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

func TestADriverBackedTypeKeepsItsNoCreationTimeWarning(t *testing.T) {
	type ager interface{ ReportsNoCreationTime() bool }
	r := driverBacked(t, nil, NewRdsParameterGroup(), "AWS::RDS::DBParameterGroup")
	require.True(t, r.(ager).ReportsNoCreationTime())
	r = driverBacked(t, nil, NewCloudFormationStacks(), "AWS::CloudFormation::Stack", IdentifyByName())
	require.False(t, r.(ager).ReportsNoCreationTime())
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
	listed := clouddriver.Resource{ID: "aws/" + typ + "/global/app", CloudID: "app", Type: typ, Scope: "global", Name: "app", UID: "AROA1", CreatedAt: &at, Deletable: true}
	clouddrivertest.Use(t, "aws", []clouddriver.Resource{listed})
	stands++
	d, err := clouddriver.Open(context.Background(), clouddriver.Path("aws"), fmt.Sprintf("%012d", stands))
	require.NoError(t, err)

	replaced := listed
	replaced.UID = "AROA0"
	results, err := d.Delete(context.Background(), []clouddriver.Resource{replaced})
	require.NoError(t, err)
	require.Equal(t, "conflict", results[0].Error.Kind, "a role recreated under the same name since the list")

	older := listed
	earlier := at.Add(-time.Hour)
	older.CreatedAt = &earlier
	results, err = d.Delete(context.Background(), []clouddriver.Resource{older})
	require.NoError(t, err)
	require.Equal(t, "conflict", results[0].Error.Kind, "a role created at another time than the list read")

	results, err = d.Delete(context.Background(), []clouddriver.Resource{listed})
	require.NoError(t, err)
	require.Equal(t, "deleted", results[0].Status)
}
