package resources

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

// driverBackedOf starts a stand-in GCP driver holding resources of driverType and returns own backed
// by it, initialized with cfg for a project of its own, since a run starts one driver per project.
func driverBackedOf(t *testing.T, own GcpResource, driverType string, resources []clouddriver.Resource, cfg GcpConfig, opts ...DriverBackedOption) GcpResource {
	t.Helper()
	host, _, _ := strings.Cut(driverType, "/")
	for i := range resources {
		resources[i].Type = driverType
		resources[i].ID = "//" + host + "/" + resources[i].NativeID
	}
	clouddrivertest.Use(t, "gcp", resources)
	projects++
	cfg.ProjectID = "project-" + string(rune('a'+projects))
	r := DriverBacked(own, driverType, opts...)
	r.Init(cfg)
	return r
}

func TestWithoutADriverAGCPTypeRunsCloudNukesOwnCode(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("gcp"), "")
	own := NewCloudRunServices()
	require.Same(t, own, DriverBacked(own, "run.googleapis.com/Service"))
}

// A driver-backed type keeps its name, batch size and config section, reports each resource by the
// relative name cloud-nuke's own code reports, and deletes it through the driver.
func TestADriverBackedGCPTypeIsTheSameTypeToAUser(t *testing.T) {
	const typ = "run.googleapis.com/Service"
	old := time.Now().Add(-48 * time.Hour)
	service := func(location, name string, labels map[string]string, deletable bool) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/locations/" + location + "/services/" + name, Scope: location, Name: name, CreatedAt: &old, Tags: labels, Deletable: deletable, NotDeletableReason: map[bool]string{false: "it is being deleted"}[deletable]}
	}
	unreadable := service("us-central1", "test-unreadable", nil, true)
	unreadable.ReadError = &clouddriver.Error{Kind: "accessDenied", Message: "not allowed"}
	recent := service("us-central1", "test-new", map[string]string{}, true)
	now := time.Now()
	recent.CreatedAt = &now
	own := NewCloudRunServices()
	r := driverBackedOf(t, own, typ, []clouddriver.Resource{
		service("us-central1", "test-api", map[string]string{}, true),
		recent,
		service("us-central1", "test-kept", map[string]string{"cloud-nuke-excluded": "true"}, true),
		service("us-central1", "test-deleting", map[string]string{}, false),
		service("us-central1", "prod-api", map[string]string{}, true),
		service("europe-west1", "test-elsewhere", map[string]string{}, true),
		unreadable,
	}, GcpConfig{Locations: []string{"us-central1"}})
	require.Equal(t, "cloud-run-service", r.ResourceName())
	require.Equal(t, own.MaxBatchSize(), r.MaxBatchSize())
	require.Equal(t, LocationAppliedByLister, r.LocationScope())

	// names_regex matches the short name and the time filters the creation time, as cloud-nuke's own
	// code matches them, and the identifier is the relative name, which its own code reports.
	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{GcpCloudRunService: config.ResourceType{
		IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^test-")}}},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/locations/us-central1/services/test-api"}, ids)

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"//run.googleapis.com/projects/p/locations/us-central1/services/test-api"}, clouddrivertest.Deleted(t))
}

// A Cloud Function is matched by its relative name and dated by its updateTime, as cloud-nuke's own
// code does, so a first-generation one, which has no createTime, still has an age, and its labels do
// not count.
func TestCloudFunctionsMatchTheRelativeNameAndTheUpdateTime(t *testing.T) {
	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	function := func(name string, created *time.Time, updated time.Time) clouddriver.Resource {
		return clouddriver.Resource{
			NativeID: "projects/p/locations/us-central1/functions/" + name, Scope: "us-central1", Name: name, CreatedAt: created, Tags: map[string]string{}, Deletable: true,
			Properties: json.RawMessage(`{"updateTime":"` + updated.UTC().Format(time.RFC3339Nano) + `"}`),
		}
	}
	labelled := function("test-labelled", &old, old)
	labelled.Tags = map[string]string{"cloud-nuke-excluded": "true"}
	r := driverBackedOf(t, NewCloudFunctions(), "cloudfunctions.googleapis.com/Function", []clouddriver.Resource{
		function("test-gen1", nil, old),
		function("test-updated", &old, recent),
		function("other", &old, old),
		labelled,
	}, GcpConfig{}, NameFromRelativeName(), TimeFromProperty("updateTime"), IgnoreLabels())

	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{CloudFunction: config.ResourceType{
		IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^projects/p/locations/us-central1/functions/test-")}}},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	// Its labels do not count, as they do not for cloud-nuke's own code.
	require.Equal(t, []string{"projects/p/locations/us-central1/functions/test-gen1", "projects/p/locations/us-central1/functions/test-labelled"}, ids)
}

// A bucket is reported by its bare name and kept by --region on its location, in any case, as
// cloud-nuke's own code does, though the driver puts every bucket in global. Its labels do not count,
// as they do not for cloud-nuke's own code, so cloud-nuke-excluded leaves no bucket out.
func TestGCSBucketsAreReportedByNameAndKeptByTheirLocation(t *testing.T) {
	const typ = "storage.googleapis.com/Bucket"
	bucket := func(name, location string, labels map[string]string) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "b/" + name, Scope: "global", Name: name, Tags: labels, Deletable: true, Properties: json.RawMessage(`{"location":"` + location + `"}`)}
	}
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{
			bucket("test-central", "US-CENTRAL1", map[string]string{}),
			bucket("test-kept", "US-CENTRAL1", map[string]string{"cloud-nuke-excluded": "true"}),
			bucket("test-us", "US", map[string]string{}),
			bucket("test-europe", "EUROPE-WEST1", map[string]string{}),
		}
	}
	opts := []DriverBackedOption{IdentifyByName(), LocationFromProperty("location"), IgnoreLabels()}
	r := driverBackedOf(t, NewGCSBuckets(), typ, fixtures(), GcpConfig{Locations: []string{"us-central1"}}, opts...)
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"test-central", "test-kept"}, ids)

	results, err := r.Nuke(context.Background(), ids[:1])
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"//storage.googleapis.com/b/test-central"}, clouddrivertest.Deleted(t))

	// An include tag rule takes no bucket, as it takes none through cloud-nuke's own code.
	byTag := config.Config{GCSBucket: config.ResourceType{IncludeRule: config.FilterRule{Tags: map[string]config.Expression{"team": {RE: *regexp.MustCompile(".*")}}}}}
	r = driverBackedOf(t, NewGCSBuckets(), typ, fixtures(), GcpConfig{}, opts...)
	ids, err = r.GetAndSetIdentifiers(context.Background(), byTag)
	require.NoError(t, err)
	require.Empty(t, ids)

	// Any bucket may be in global, so an unread global fails the type whatever --region names.
	unread := append(fixtures(), clouddriver.Resource{NativeID: "b/unreadable", Scope: "global"})
	r = driverBackedOf(t, NewGCSBuckets(), typ, unread, GcpConfig{Locations: []string{"us-central1"}}, opts...)
	_, err = r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorContains(t, err, "could not read")
}

// The Artifact Registry repositories gcr.io serves images from are left out, as cloud-nuke's own code
// leaves them out, in every location, multi-regions included.
func TestArtifactRegistryLeavesOutTheGCRRepositories(t *testing.T) {
	repository := func(location, name string) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/locations/" + location + "/repositories/" + name, Scope: location, Name: name, Tags: map[string]string{}, Deletable: true}
	}
	r := driverBackedOf(t, NewArtifactRegistryRepositories(), "artifactregistry.googleapis.com/Repository", []clouddriver.Resource{
		repository("us", "gcr.io"),
		repository("us", "us.gcr.io"),
		repository("europe", "eu.gcr.io"),
		repository("asia", "asia.gcr.io"),
		repository("us", "images"),
		repository("us-central1", "gcr.io-copy"),
	}, GcpConfig{}, SkipNamed("gcr.io", "us.gcr.io", "eu.gcr.io", "asia.gcr.io"))
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/locations/us/repositories/images", "projects/p/locations/us-central1/repositories/gcr.io-copy"}, ids)
}

// A Pub/Sub topic, which has no creation time, is dated by its first-seen label in seconds since 1970,
// as cloud-nuke's own code writes it, and the first run that sees one stamps it through the driver.
func TestPubSubTopicsAreDatedByTheirFirstSeenLabel(t *testing.T) {
	const typ = "pubsub.googleapis.com/Topic"
	threeDaysAgo := strconv.FormatInt(time.Now().Add(-72*time.Hour).Unix(), 10)
	topic := func(name string, labels map[string]string) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/topics/" + name, Scope: "global", Name: name, Tags: labels, Deletable: true}
	}
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{
			topic("old", map[string]string{"cloud-nuke-first-seen": threeDaysAgo}),
			topic("new", map[string]string{}),
			topic("corrupt", map[string]string{"cloud-nuke-first-seen": "not-a-number"}),
			topic("unstampable", map[string]string{}),
		}
	}
	list := func(ctx context.Context, cfg config.ResourceType) []string {
		r := driverBackedOf(t, NewPubSubTopics(), typ, fixtures(), GcpConfig{}, FirstSeenAge())
		ids, err := r.GetAndSetIdentifiers(ctx, config.Config{GcpPubSubTopic: cfg})
		require.NoError(t, err)
		return ids
	}

	// A topic whose label does not parse, or that cannot be stamped, is left out.
	before := time.Now().Unix()
	require.Equal(t, []string{"projects/p/topics/old", "projects/p/topics/new"}, list(context.Background(), config.ResourceType{}))
	stamped := regexp.MustCompile(`^//pubsub.googleapis.com/projects/p/topics/new \{"labels":\{"cloud-nuke-first-seen":"(\d+)"\}\}$`).FindStringSubmatch(strings.Join(clouddrivertest.Updated(t), "\n"))
	require.NotNil(t, stamped, "only the new topic is stamped, in seconds since 1970")
	at, _ := strconv.ParseInt(stamped[1], 10, 64)
	require.InDelta(t, before, at, 5)

	// A topic stamped this run counts as seen now, so --older-than keeps it.
	yesterday := time.Now().Add(-24 * time.Hour)
	olderThanADay := config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &yesterday}}
	require.Equal(t, []string{"projects/p/topics/old"}, list(context.Background(), olderThanADay))

	// --exclude-first-seen reads and stamps no label, so a time filter keeps no topic.
	excluded := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, true)
	require.Empty(t, list(excluded, olderThanADay))
	require.Equal(t, []string{""}, clouddrivertest.Updated(t), "no stamp with --exclude-first-seen")
}

// A Cloud SQL instance is reported by its bare name and kept by --region on its region, as cloud-nuke's
// own code does, and replicas are deleted before their primary: a round per depth along
// masterInstanceName, which names the primary as project:name or name, the deepest first.
func TestCloudSQLDeletesReplicasBeforeTheirPrimary(t *testing.T) {
	const typ = "sqladmin.googleapis.com/Instance"
	instance := func(name, region, master string, deletable bool) clouddriver.Resource {
		return clouddriver.Resource{
			NativeID: "projects/p/instances/" + name, Scope: "global", Name: name, Tags: map[string]string{}, Deletable: deletable,
			Properties: json.RawMessage(`{"region":"` + region + `","masterInstanceName":"` + master + `"}`),
		}
	}
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{
			instance("primary", "us-central1", "", true),
			instance("replica", "us-central1", "primary", true),
			instance("cascade", "us-central1", "p:replica", true),
			instance("other", "europe-west1", "", true),
			instance("protected", "us-central1", "", false),
		}
	}
	protect := func(rs []clouddriver.Resource) []clouddriver.Resource {
		for i := range rs {
			if rs[i].Name == "protected" {
				rs[i].Properties = json.RawMessage(`{"region":"us-central1","settings":{"deletionProtectionEnabled":true}}`)
			}
		}
		return rs
	}
	opts := []DriverBackedOption{IdentifyByName(), LocationFromProperty("region"), DeleteDeepestFirst("masterInstanceName"), WarnProtected("settings.deletionProtectionEnabled", "Cloud SQL instances", "Cloud SQL")}
	id := func(name string) string { return "//sqladmin.googleapis.com/projects/p/instances/" + name }

	r := driverBackedOf(t, NewCloudSQLInstances(), typ, protect(fixtures()), GcpConfig{}, opts...)
	var ids []string
	var err error
	said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
	require.NoError(t, err)
	require.Equal(t, []string{"cascade", "replica", "primary", "other"}, ids)
	require.Contains(t, said, "Leaving 1 Cloud SQL instances alone: they carry deletion protection, which Cloud SQL refuses to delete through.")
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 4)
	require.Equal(t, [][]string{{id("cascade")}, {id("replica")}, {id("primary"), id("other")}}, clouddrivertest.DeleteCalls(t))

	// A replica the run leaves out still counts, so the replica it holds goes first, and the run warns
	// that the primary may fail to delete.
	cfg := config.Config{GcpCloudSQLInstance: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^replica$")}}}}}
	r = driverBackedOf(t, NewCloudSQLInstances(), typ, fixtures(), GcpConfig{Locations: []string{"us-central1"}}, opts...)
	said = captureCloudSQLWarnings(t, func() {
		ids, err = r.GetAndSetIdentifiers(context.Background(), cfg)
	})
	require.NoError(t, err)
	require.Equal(t, []string{"cascade", "primary"}, ids)
	require.Contains(t, said, "primary may fail to delete: projects/p/instances/replica")
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, [][]string{{id("cascade")}, {id("primary")}}, clouddrivertest.DeleteCalls(t))
}

// A compute instance whose deletion protection is on is left out with one warning for the type, as
// cloud-nuke's own code warns, and one the driver cannot delete for another reason, such as a managed
// instance group's, is not counted. The list asks for no properties, so only those it leaves out are
// read again for theirs.
func TestProtectedComputeInstancesAreWarnedOfOnce(t *testing.T) {
	instance := func(zone, name string, deletable, protected bool) clouddriver.Resource {
		return clouddriver.Resource{
			NativeID: "projects/p/zones/" + zone + "/instances/" + name, Scope: zone, Name: name, Tags: map[string]string{}, Deletable: deletable,
			NotDeletableReason: map[bool]string{false: "not deletable"}[deletable],
			Properties:         json.RawMessage(`{"deletionProtection":` + strconv.FormatBool(protected) + `}`),
		}
	}
	r := driverBackedOf(t, NewComputeInstances(), "compute.googleapis.com/Instance", []clouddriver.Resource{
		instance("us-central1-a", "vm", true, false),
		instance("us-central1-a", "locked-1", false, true),
		instance("us-central1-b", "locked-2", false, true),
		instance("us-central1-a", "group-member", false, false),
		instance("europe-west1-b", "locked-elsewhere", false, true),
	}, GcpConfig{Locations: []string{"us-central1"}}, WarnProtected("deletionProtection", "compute instances", "Compute Engine"))
	var ids []string
	var err error
	said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/zones/us-central1-a/instances/vm"}, ids)
	require.Equal(t, 1, strings.Count(said, "Leaving"), said)
	require.Contains(t, said, "Leaving 2 compute instances alone: they carry deletion protection, which Compute Engine refuses to delete through.")
}

// A type with no location, as Pub/Sub topics have none, lists what the driver puts in global, and
// refuses --region through the driver as it does through cloud-nuke's own code.
func TestADriverBackedGCPTypeWithNoLocationRefusesARegion(t *testing.T) {
	const typ = "pubsub.googleapis.com/Topic"
	topic := clouddriver.Resource{NativeID: "projects/p/topics/t", Scope: "global", Name: "t", Tags: map[string]string{}, Deletable: true}
	r := driverBackedOf(t, NewPubSubTopics(), typ, []clouddriver.Resource{topic}, GcpConfig{}, FirstSeenAge())
	require.Equal(t, LocationNone, r.LocationScope())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/topics/t"}, ids)

	r = driverBackedOf(t, NewPubSubTopics(), typ, nil, GcpConfig{Locations: []string{"us-central1"}}, FirstSeenAge())
	_, err = r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorAs(t, err, &LocationFilterNotApplicableError{})
}
