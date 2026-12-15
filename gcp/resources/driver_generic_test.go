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
		Type: "compute.googleapis.com/Address", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true,
		Sources: map[string]json.RawMessage{"createdAt": json.RawMessage(`{"property":"creationTimestamp"}`)},
	}
	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	address := func(region, name string, at *time.Time, deletable bool) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/regions/" + region + "/addresses/" + name, Scope: region, Name: name, CreatedAt: at, Tags: map[string]string{}, Deletable: deletable, NotDeletableReason: map[bool]string{false: "in use"}[deletable]}
	}
	r := genericOf(t, typ, []clouddriver.Resource{
		address("us-central1", "test-old", &old, true),
		address("us-central1", "test-new", &recent, true),
		address("us-central1", "test-locked", &old, false),
		address("europe-west1", "test-elsewhere", &old, true),
		address("us-central1", "prod", &old, true),
	}, GcpConfig{Locations: []string{"us-central1"}})
	require.Equal(t, "gcp-compute-address", r.ResourceName())

	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{Generic: map[string]*config.ResourceType{"GcpComputeAddress": {
		IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^test-")}}},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/regions/us-central1/addresses/test-old"}, ids)

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{"//compute.googleapis.com/projects/p/regions/us-central1/addresses/test-old"}, clouddrivertest.Deleted(t))
}

// A type that lives in no region cannot be narrowed by --region, so it is left out of such a run
// as cloud-nuke's own types in no location are.
func TestAGlobalGenericGCPTypeHasNoLocation(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Image", ScopeKinds: []string{"global"}, Methods: []string{"list", "delete"}, Taggable: true}
	r := genericOf(t, typ, []clouddriver.Resource{
		{NativeID: "projects/p/global/images/base", Scope: "global", Name: "base", Tags: map[string]string{}, Deletable: true},
	}, GcpConfig{})
	require.Equal(t, LocationNone, r.LocationScope())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/global/images/base"}, ids)

	narrowed := genericOf(t, typ, nil, GcpConfig{Locations: []string{"us-central1"}})
	_, err = narrowed.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorAs(t, err, &LocationFilterNotApplicableError{})
}

// --region keeps a zone of the region it names, but a region or a multi-region only by its own name:
// us keeps the multi-region us and nothing in us-central1, as europe keeps nothing in europe-west1.
func TestARegionFilterKeepsAZoneOfTheRegionButNoRegionThatSharesItsPrefix(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Disk", ScopeKinds: []string{"region", "zone"}, Methods: []string{"list", "delete"}, Taggable: true}
	fixtures := func() []clouddriver.Resource {
		var out []clouddriver.Resource
		for _, scope := range []string{"us", "us-central1", "us-central1-a", "europe-west1"} {
			out = append(out, clouddriver.Resource{NativeID: "projects/p/" + scope + "/disks/d", Scope: scope, Name: "d", Tags: map[string]string{}, Deletable: true})
		}
		return out
	}
	for _, c := range []struct {
		cfg  GcpConfig
		want []string
	}{
		{GcpConfig{Locations: []string{"us"}}, []string{"projects/p/us/disks/d"}},
		{GcpConfig{Locations: []string{"europe"}}, []string{}},
		{GcpConfig{Locations: []string{"us-central1"}}, []string{"projects/p/us-central1/disks/d", "projects/p/us-central1-a/disks/d"}},
		{GcpConfig{ExcludeLocations: []string{"us"}}, []string{"projects/p/us-central1/disks/d", "projects/p/us-central1-a/disks/d", "projects/p/europe-west1/disks/d"}},
	} {
		r := genericOf(t, typ, fixtures(), c.cfg)
		ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.NoError(t, err)
		require.Equal(t, c.want, ids, "%+v", c.cfg)
	}
}

// A scope the driver could not read fails the type only when --region keeps it: one outside the
// filter holds nothing the run would take, so the rest of the type is still listed.
func TestAGenericGCPTypeFailsOnlyForAnUnreadScopeTheFilterKeeps(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Address", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true}
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{
			{NativeID: "projects/p/regions/us-central1/addresses/a", Scope: "us-central1", Name: "a", Tags: map[string]string{}, Deletable: true},
			{NativeID: "projects/p/regions/europe-west1/addresses/unreadable", Scope: "europe-west1"},
		}
	}
	r := genericOf(t, typ, fixtures(), GcpConfig{Locations: []string{"us-central1"}})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/regions/us-central1/addresses/a"}, ids)

	for _, cfg := range []GcpConfig{{Locations: []string{"europe-west1"}}, {}} {
		r = genericOf(t, typ, fixtures(), cfg)
		_, err = r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.ErrorContains(t, err, "could not read", "%+v", cfg)
	}
}
