package resources

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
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
	own := NewCloudRunServices()
	r := driverBackedOf(t, own, typ, []clouddriver.Resource{
		service("us-central1", "test-api", map[string]string{}, true),
		service("us-central1", "test-kept", map[string]string{"cloud-nuke-excluded": "true"}, true),
		service("us-central1", "test-deleting", map[string]string{}, false),
		service("us-central1", "prod-api", map[string]string{}, true),
		service("europe-west1", "test-elsewhere", map[string]string{}, true),
		unreadable,
	}, GcpConfig{Locations: []string{"us-central1"}})
	require.Equal(t, "cloud-run-service", r.ResourceName())
	require.Equal(t, own.MaxBatchSize(), r.MaxBatchSize())
	require.Equal(t, LocationAppliedByLister, r.LocationScope())

	// names_regex matches the short name, as cloud-nuke's own code matches it, and the identifier is
	// the relative name, which its own code reports.
	cfg := config.Config{GcpCloudRunService: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^test-")}}}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/locations/us-central1/services/test-api"}, ids)

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"//run.googleapis.com/projects/p/locations/us-central1/services/test-api"}, clouddrivertest.Deleted(t))
}

// A type with no location refuses --region through the driver as it does through cloud-nuke's own code.
func TestADriverBackedGCPTypeWithNoLocationRefusesARegion(t *testing.T) {
	r := driverBackedOf(t, NewPubSubTopics(), "pubsub.googleapis.com/Topic", nil, GcpConfig{Locations: []string{"us-central1"}})
	require.Equal(t, LocationNone, r.LocationScope())
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorAs(t, err, &LocationFilterNotApplicableError{})
}
