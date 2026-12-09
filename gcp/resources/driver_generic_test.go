package resources

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

var projects int

// genericOf starts a stand-in GCP driver holding resources and returns the generic resource type for
// t, initialized with cfg for a project of its own, since a run starts one driver per project.
func genericOf(t *testing.T, typ clouddriver.Type, resources []clouddriver.Resource, cfg GcpConfig) GcpResource {
	t.Helper()
	for i := range resources {
		resources[i].Type = typ.Type
		resources[i].ID = "//compute.googleapis.com/" + resources[i].NativeID
	}
	clouddrivertest.Use(t, "gcp", resources)
	projects++
	cfg.ProjectID = "project-" + string(rune('a'+projects))
	r := NewGeneric(typ)
	r.Init(cfg)
	return r
}

func TestAGenericGCPTypeListsFiltersAndDeletesThroughTheDriver(t *testing.T) {
	typ := clouddriver.Type{
		Type: "compute.googleapis.com/Subnetwork", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"},
		Sources: map[string]json.RawMessage{"createdAt": json.RawMessage(`{"property":"creationTimestamp"}`)},
	}
	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	subnet := func(region, name string, at *time.Time, deletable bool) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/regions/" + region + "/subnetworks/" + name, Scope: region, Name: name, CreatedAt: at, Tags: map[string]string{}, Deletable: deletable, NotDeletableReason: map[bool]string{false: "in use"}[deletable]}
	}
	r := genericOf(t, typ, []clouddriver.Resource{
		subnet("us-central1", "test-old", &old, true),
		subnet("us-central1", "test-new", &recent, true),
		subnet("us-central1", "test-locked", &old, false),
		subnet("europe-west1", "test-elsewhere", &old, true),
		subnet("us-central1", "prod", &old, true),
	}, GcpConfig{Locations: []string{"us-central1"}})
	require.Equal(t, "gcp-compute-subnetwork", r.ResourceName())

	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{Generic: map[string]*config.ResourceType{"GcpComputeSubnetwork": {
		IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^test-")}}},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/regions/us-central1/subnetworks/test-old"}, ids)

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"//compute.googleapis.com/projects/p/regions/us-central1/subnetworks/test-old"}, clouddrivertest.Deleted(t))
}

// A type that lives in no region cannot be narrowed by --region, so it is left out of such a run
// as cloud-nuke's own types in no location are.
func TestAGlobalGenericGCPTypeHasNoLocation(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Firewall", ScopeKinds: []string{"global"}, Methods: []string{"list", "delete"}}
	r := genericOf(t, typ, []clouddriver.Resource{
		{NativeID: "projects/p/global/firewalls/allow-ssh", Scope: "global", Name: "allow-ssh", Tags: map[string]string{}, Deletable: true},
	}, GcpConfig{})
	require.Equal(t, LocationNone, r.LocationScope())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/global/firewalls/allow-ssh"}, ids)

	narrowed := genericOf(t, typ, nil, GcpConfig{Locations: []string{"us-central1"}})
	_, err = narrowed.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorAs(t, err, &LocationFilterNotApplicableError{})
}
