package aws

import (
	"context"
	"testing"
	"time"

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
