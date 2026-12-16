package aws

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/aws/resources"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

// RDS's API serves DocumentDB and Neptune too, and cloud-nuke's own code lists and deletes their
// instances, clusters, global clusters and DB parameter groups as RDS ones, which the driver lists
// under types of their own. A default parameter group stays out, as cloud-nuke's own code leaves it.
func TestTheRDSTypesListEveryEngine(t *testing.T) {
	for name, kind := range map[string]string{
		"rds-instance":        "DBInstance",
		"rds-cluster":         "DBCluster",
		"rds-global-cluster":  "GlobalCluster",
		"rds-parameter-group": "DBParameterGroup",
	} {
		t.Run(name, func(t *testing.T) {
			scope := "us-east-1"
			if kind == "GlobalCluster" {
				scope = "global"
			}
			var fixtures []clouddriver.Resource
			var want, deleted []string
			for _, service := range []string{"RDS", "DocDB", "Neptune"} {
				// DocumentDB has cluster parameter groups only.
				if service == "DocDB" && kind == "DBParameterGroup" {
					continue
				}
				id := "aws/AWS::" + service + "::" + kind + "/" + scope + "/" + service + "-1"
				fixtures = append(fixtures, clouddriver.Resource{ID: id, Type: "AWS::" + service + "::" + kind, Scope: scope, Deletable: true, Tags: map[string]string{}})
				want, deleted = append(want, service+"-1"), append(deleted, id)
			}
			if kind == "DBParameterGroup" {
				fixtures = append(fixtures, clouddriver.Resource{ID: "aws/AWS::Neptune::DBParameterGroup/us-east-1/default.neptune1.3", Type: "AWS::Neptune::DBParameterGroup", Scope: scope,
					NotDeletableReason: "it is one of the default DB parameter groups, which AWS never lets a user delete"})
			}
			nukeAll(t, registered(t, name, fixtures), want...)
			require.Equal(t, deleted, clouddrivertest.Deleted(t))
		})
	}
}

// A Lambda layer version carries no tags, so it is filtered on its layer's, as cloud-nuke's own code
// filters a layer's versions: cloud-nuke-excluded on the layer keeps every version of it.
func TestALambdaLayerVersionIsFilteredOnItsLayersTags(t *testing.T) {
	const layer, version = "AWS::Lambda::Layer", "AWS::Lambda::LayerVersion"
	arn := func(name string) string { return "arn:aws:lambda:us-east-1:111122223333:layer:" + name }
	v := func(name, n string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + version + "/us-east-1/" + arn(name) + ":" + n, Type: version, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"LayerName": name})}
	}
	r := registered(t, "lambda-layer", []clouddriver.Resource{
		{ID: "aws/" + layer + "/us-east-1/" + arn("app"), Type: layer, Scope: "us-east-1", Name: "app", Deletable: true, Tags: map[string]string{}},
		{ID: "aws/" + layer + "/us-east-1/" + arn("kept"), Type: layer, Scope: "us-east-1", Name: "kept", Deletable: true, Tags: map[string]string{"cloud-nuke-excluded": "true"}},
		v("app", "1"), v("app", "2"), v("kept", "1"),
	})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{arn("app") + ":1", arn("app") + ":2"}, ids)
}

// An EBS snapshot AWS Backup made, which carries the tag key aws:backup:source-resource, is left
// out, as cloud-nuke's own code leaves it.
func TestAnEBSSnapshotAWSBackupMadeIsLeftOut(t *testing.T) {
	backup := snapshot("snap-2")
	backup.Tags = map[string]string{"aws:backup:source-resource": "arn:aws:ec2:us-east-1:111122223333:volume/vol-1"}
	nukeAll(t, registered(t, "ebs-snapshot", []clouddriver.Resource{snapshot("snap-1"), backup}), "snap-1")
}

// A VPC endpoint is aged by its first-seen tag, as cloud-nuke's own code ages it, though the driver
// reports when it was made: one made long ago that the run first saw half an hour ago is too new for
// a run that takes what is older than an hour.
func TestAVPCEndpointIsAgedByItsFirstSeenTag(t *testing.T) {
	const typ = "AWS::EC2::VPCEndpoint"
	endpoint := func(id string, seen time.Duration) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + id, Type: typ, Scope: "us-east-1", Deletable: true,
			Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(time.Now().Add(-seen))}, Properties: props(map[string]any{"Tags": []any{}})}
	}
	r := registered(t, "ec2-endpoint", []clouddriver.Resource{endpoint("vpce-1", 30*time.Minute), endpoint("vpce-2", 2*time.Hour)})
	cutoff := time.Now().Add(-time.Hour)
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{EC2Endpoint: config.EC2ResourceType{ResourceType: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}})
	require.NoError(t, err)
	require.Equal(t, []string{"vpce-2"}, ids)
}

// What cloud-nuke's own code leaves out by its state, where the driver reports the state, stays out:
// a schedule group that is not active, and a private CA already deleted.
func TestResourcesInAStateCloudNukesOwnCodeSkipsAreLeftOut(t *testing.T) {
	t.Run("event-bridge-schedule-group", func(t *testing.T) {
		const typ = "AWS::Scheduler::ScheduleGroup"
		group := func(name, state string) clouddriver.Resource {
			return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + name, Type: typ, Scope: "us-east-1", Name: name, Deletable: true, Properties: props(map[string]any{"Name": name, "State": state})}
		}
		r := registered(t, "event-bridge-schedule-group", []clouddriver.Resource{group("active", "ACTIVE"), group("going", "DELETING")})
		ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.NoError(t, err)
		require.Equal(t, []string{"active"}, ids)
	})
	t.Run("acmpca", func(t *testing.T) {
		const typ = "AWS::ACMPCA::CertificateAuthority"
		ca := func(id, status string) clouddriver.Resource {
			arn := "arn:aws:acm-pca:us-east-1:111122223333:certificate-authority/" + id
			return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + arn, Type: typ, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"Arn": arn, "Status": status})}
		}
		r := registered(t, "acmpca", []clouddriver.Resource{ca("1", "DISABLED"), ca("2", "DELETED")})
		ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.NoError(t, err)
		require.Equal(t, []string{"arn:aws:acm-pca:us-east-1:111122223333:certificate-authority/1"}, ids)
	})
}

// An OpenSearch domain or a DB subnet group the run stamps first is left out under a time filter, as
// cloud-nuke's own code leaves it, since its age is the run's clock, and taken without one. The
// default DB subnet group, which AWS never lets a user delete, stays out.
func TestAResourceStampedThisRunWaitsUnderATimeFilter(t *testing.T) {
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	cutoff := time.Now().Add(-time.Hour)
	newer := config.ResourceType{IncludeRule: config.FilterRule{TimeAfter: &cutoff}}
	for name, c := range map[string]struct {
		typ   string
		timed config.Config
		extra []clouddriver.Resource
	}{
		"opensearch-domain": {"AWS::OpenSearchService::Domain", config.Config{OpenSearchDomain: newer}, nil},
		"rds-subnet-group": {"AWS::RDS::DBSubnetGroup", config.Config{DBSubnetGroups: newer}, []clouddriver.Resource{{
			ID: "aws/AWS::RDS::DBSubnetGroup/us-east-1/default", NativeID: "default", Type: "AWS::RDS::DBSubnetGroup", Scope: "us-east-1", Name: "default", Tags: map[string]string{},
			NotDeletableReason: "it is RDS's default DB subnet group, which AWS never lets a user delete", Properties: props(map[string]any{"Tags": []any{}})}}},
	} {
		t.Run(name, func(t *testing.T) {
			fresh := clouddriver.Resource{ID: "aws/" + c.typ + "/us-east-1/fresh", NativeID: "fresh", Type: c.typ, Scope: "us-east-1", Name: "fresh", Deletable: true, Tags: map[string]string{}, Properties: props(map[string]any{"Tags": []any{}})}
			r := registeredUndated(t, name, append([]clouddriver.Resource{fresh}, c.extra...))
			ids, err := r.GetAndSetIdentifiers(run, c.timed)
			require.NoError(t, err)
			require.Empty(t, ids, "--newer-than 1h does not take what the run first saw")
			ids, err = r.GetAndSetIdentifiers(run, config.Config{})
			require.NoError(t, err)
			require.Equal(t, []string{"fresh"}, ids)
		})
	}
}

// What cloud-nuke's own code leaves out by a property the driver reports stays out: an Auto Scaling
// group whose deletion protection refuses a forced delete, a resource share that is not active, and a
// Systems Manager parameter under /aws/, which AWS reserves.
func TestResourcesCloudNukesOwnCodeLeavesOutByAPropertyAreLeftOut(t *testing.T) {
	one := func(typ, id string, properties map[string]any) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + id, Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: props(properties)}
	}
	const asg, share, param = "AWS::AutoScaling::AutoScalingGroup", "AWS::RAM::ResourceShare", "AWS::SSM::Parameter"
	shareARN := func(n string) string { return "arn:aws:ram:us-east-1:111122223333:resource-share/" + n }
	for name, c := range map[string]struct {
		fixtures []clouddriver.Resource
		want     []string
	}{
		"asg": {[]clouddriver.Resource{
			one(asg, "open", map[string]any{"AutoScalingGroupName": "open", "DeletionProtection": "none"}),
			one(asg, "guarded", map[string]any{"AutoScalingGroupName": "guarded", "DeletionProtection": "prevent-force-deletion"}),
		}, []string{"open"}},
		"resource-share": {[]clouddriver.Resource{
			one(share, shareARN("1"), map[string]any{"Name": "active", "Status": "ACTIVE"}),
			one(share, shareARN("2"), map[string]any{"Name": "going", "Status": "DELETING"}),
		}, []string{shareARN("1")}},
		"ssm-parameter": {[]clouddriver.Resource{
			one(param, "app", map[string]any{"Name": "app"}),
			one(param, "/aws/service/ami", map[string]any{"Name": "/aws/service/ami"}),
		}, []string{"app"}},
	} {
		t.Run(name, func(t *testing.T) {
			ids, err := registered(t, name, c.fixtures).GetAndSetIdentifiers(context.Background(), config.Config{})
			require.NoError(t, err)
			require.Equal(t, c.want, ids)
		})
	}
}

// A DataSync task or Grafana workspace with no name is matched as an empty name, as cloud-nuke's own
// code matches it, not by its identifier.
func TestAnUnnamedResourceIsMatchedAsAnEmptyName(t *testing.T) {
	for name, c := range map[string]struct {
		typ, id string
		cfg     config.Config
	}{
		"data-sync-task": {"AWS::DataSync::Task", "arn:aws:datasync:us-east-1:111122223333:task/task-1", config.Config{DataSyncTask: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^arn:")}}}}}},
		"grafana":        {"AWS::Grafana::Workspace", "g-1", config.Config{Grafana: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^g-")}}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := registered(t, name, []clouddriver.Resource{{ID: "aws/" + c.typ + "/us-east-1/" + c.id, Type: c.typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: props(map[string]any{"Status": "ACTIVE"})}})
			ids, err := r.GetAndSetIdentifiers(context.Background(), c.cfg)
			require.NoError(t, err)
			require.Equal(t, []string{c.id}, ids, "an exclude rule that matches the identifier does not match the empty name")
		})
	}
}

// An EC2 instance is aged by its LaunchTime, as cloud-nuke's own code ages it: one made long ago and
// started again now is too new for a run that takes what is older than an hour, and one whose
// LaunchTime the driver does not report has no age, rather than the age of when it was made.
func TestAnEC2InstanceIsAgedByItsLaunchTime(t *testing.T) {
	const typ = "AWS::EC2::Instance"
	instance := func(id string, launched *time.Time) clouddriver.Resource {
		properties := map[string]any{"State": map[string]any{"Name": "running"}}
		if launched != nil {
			properties["LaunchTime"] = launched.UTC().Format(time.RFC3339)
		}
		return clouddriver.Resource{ID: "aws/" + typ + "/us-east-1/" + id, Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: props(properties)}
	}
	now, old := time.Now(), time.Now().Add(-48*time.Hour)
	r := registered(t, "ec2", []clouddriver.Resource{instance("i-restarted", &now), instance("i-old", &old), instance("i-unknown", nil)})
	cutoff := time.Now().Add(-time.Hour)
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{EC2: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}})
	require.NoError(t, err)
	require.Equal(t, []string{"i-old"}, ids)
}

// A run with a time filter lists ACM certificates with cloud-nuke's own code, which never takes an
// imported certificate then, since it has no creation time for one; the driver dates an imported
// certificate by its import and reports nothing that marks it imported. Any other run lists them
// through the driver.
func TestACMCertificatesUnderATimeFilterUseCloudNukesOwnCode(t *testing.T) {
	const typ = "AWS::CertificateManager::Certificate"
	arn := "arn:aws:acm:us-east-1:111122223333:certificate/1"
	r := registered(t, "acm", []clouddriver.Resource{{ID: "aws/" + typ + "/us-east-1/" + arn, Type: typ, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: props(map[string]any{"DomainName": "example.com", "InUseBy": []any{}})}})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{arn}, ids)
	require.Len(t, clouddrivertest.Lists(t), 1)

	cutoff := time.Now().Add(-time.Hour)
	// cloud-nuke's own code asks AWS, which here is a stand-in for STS alone, so its list fails.
	_, err = r.GetAndSetIdentifiers(context.Background(), config.Config{ACM: config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}})
	require.Error(t, err)
	require.Len(t, clouddrivertest.Lists(t), 1, "the driver is not asked")
}

// registeredUndated is registered for fixtures the driver reports no creation time for, as for a type
// it does not date.
func registeredUndated(t *testing.T, name string, fixtures []clouddriver.Resource) resources.AwsResource {
	t.Helper()
	cfg, account := standIn(t, nil)
	clouddrivertest.Use(t, "aws", fixtures)
	for _, r := range getRegisteredRegionalResources(nil) {
		if r.ResourceName() == name {
			r.Init(cfg, account)
			return r
		}
	}
	t.Fatalf("no registered regional type %s", name)
	return nil
}
