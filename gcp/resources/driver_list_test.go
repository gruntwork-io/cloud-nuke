package resources

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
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

// listerOf starts a stand-in GCP driver holding resources and returns a resource type that lists and
// deletes typ through it, with section as its config section, initialized with cfg for a project of
// its own, since a run starts one driver per project. A type that lives only in global has no
// location, as Pub/Sub topics have none.
func listerOf(t *testing.T, typ clouddriver.Type, resources []clouddriver.Resource, cfg GcpConfig, section config.ResourceType) GcpResource {
	t.Helper()
	for i := range resources {
		resources[i].Type = typ.Type
		resources[i].ID = "//compute.googleapis.com/" + resources[i].NativeID
	}
	clouddrivertest.Use(t, "gcp", resources)
	projects++
	cfg.ProjectID = "project-" + string(rune('a'+projects))
	scope := LocationAppliedByLister
	if len(typ.ScopeKinds) == 1 && typ.ScopeKinds[0] == "global" {
		scope = LocationNone
	}
	r := throughDriver("test-type", 0, func(config.Config) config.ResourceType { return section }, scope, typ.Type, driverOptions{})
	r.Init(cfg)
	return r
}

func TestAGCPTypeListsFiltersAndDeletesThroughTheDriver(t *testing.T) {
	typ := clouddriver.Type{
		Type: "compute.googleapis.com/Address", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true,
		Sources: map[string]json.RawMessage{"createdAt": json.RawMessage(`{"property":"creationTimestamp"}`)},
	}
	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	address := func(region, name string, at *time.Time, deletable bool) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/regions/" + region + "/addresses/" + name, Scope: region, Name: name, CreatedAt: at, Tags: map[string]string{}, Deletable: deletable, NotDeletableReason: map[bool]string{false: "in use"}[deletable]}
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	section := config.ResourceType{
		IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^test-")}}},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}
	r := listerOf(t, typ, []clouddriver.Resource{
		address("us-central1", "test-old", &old, true),
		address("us-central1", "test-new", &recent, true),
		address("us-central1", "test-locked", &old, false),
		address("europe-west1", "test-elsewhere", &old, true),
		address("us-central1", "prod", &old, true),
	}, GcpConfig{Locations: []string{"us-central1"}}, section)
	require.Equal(t, "test-type", r.ResourceName())

	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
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
func TestAGlobalGCPTypeHasNoLocation(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Image", ScopeKinds: []string{"global"}, Methods: []string{"list", "delete"}, Taggable: true}
	r := listerOf(t, typ, []clouddriver.Resource{
		{NativeID: "projects/p/global/images/base", Scope: "global", Name: "base", Tags: map[string]string{}, Deletable: true},
	}, GcpConfig{}, config.ResourceType{})
	require.Equal(t, LocationNone, r.LocationScope())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/global/images/base"}, ids)

	narrowed := listerOf(t, typ, nil, GcpConfig{Locations: []string{"us-central1"}}, config.ResourceType{})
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
		r := listerOf(t, typ, fixtures(), c.cfg, config.ResourceType{})
		ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.NoError(t, err)
		require.Equal(t, c.want, ids, "%+v", c.cfg)
	}
}

// A scope the driver could not read is left with a warning, as cloud-nuke's own code leaves a Cloud
// Run region it could not list, and fails the type only when the driver read no scope --region keeps.
// One outside the filter holds nothing the run would take, so it is not warned of.
func TestAnUnreadGCPScopeIsWarnedOfAndFailsTheTypeOnlyWhenNoneWasRead(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Address", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true}
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{
			{NativeID: "projects/p/regions/us-central1/addresses/a", Scope: "us-central1", Name: "a", Tags: map[string]string{}, Deletable: true},
			{NativeID: "projects/p/regions/europe-west1/addresses/unreadable", Scope: "europe-west1"},
		}
	}
	for _, c := range []struct {
		cfg  GcpConfig
		warn string
	}{
		{GcpConfig{}, "could not list compute.googleapis.com/Address in 1 of 2 locations (europe-west1), so any there are left alone"},
		{GcpConfig{Locations: []string{"us-central1"}}, ""},
		{GcpConfig{ExcludeLocations: []string{"europe-west1"}}, ""},
	} {
		r := listerOf(t, typ, fixtures(), c.cfg, config.ResourceType{})
		var ids []string
		var err error
		said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
		require.NoError(t, err, "%+v", c.cfg)
		require.Equal(t, []string{"projects/p/regions/us-central1/addresses/a"}, ids, "%+v", c.cfg)
		if c.warn == "" {
			require.NotContains(t, said, "europe-west1", "%+v", c.cfg)
		} else {
			require.Contains(t, said, c.warn)
		}
	}

	r := listerOf(t, typ, fixtures(), GcpConfig{Locations: []string{"europe-west1"}}, config.ResourceType{})
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorContains(t, err, "could not read compute.googleapis.com/Address in any of the 1 locations")
}

// A zone holds nothing of a type that never lives in one, so a zone the driver could not read is
// neither warned of nor counted for such a type, though --region keeps it.
func TestAnUnreadZoneIsIgnoredForATypeThatNeverLivesInOne(t *testing.T) {
	typ := clouddriver.Type{Type: "compute.googleapis.com/Address", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true}
	clouddrivertest.UseTypes(t, []clouddriver.Type{typ})
	r := listerOf(t, typ, []clouddriver.Resource{
		{NativeID: "projects/p/regions/us-central1/addresses/a", Scope: "us-central1", Name: "a", Tags: map[string]string{}, Deletable: true},
		{NativeID: "projects/p/zones/us-central1-b/addresses/unreadable", Scope: "us-central1-b"},
	}, GcpConfig{Locations: []string{"us-central1"}}, config.ResourceType{})
	var ids []string
	var err error
	said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/regions/us-central1/addresses/a"}, ids)
	require.NotContains(t, said, "us-central1-b")
}

// A disabled scope is judged against what the run asks for: one --region leaves out, one where Google
// does not offer the type, and the scope other in a project whose scopes show Compute Engine's
// regions, where it stands only for locations Google may serve beyond them, are not warned of; any
// other that may hold resources is. A type whose API is off wherever the driver looked is an
// APIDisabledError, which the run reports only for a type the user named, as it does for cloud-nuke's
// own code.
func TestDisabledGCPScopesAreJudgedAgainstTheRun(t *testing.T) {
	disabled := func(scope, reason string) clouddriver.Scope {
		return clouddriver.Scope{Scope: scope, Status: "disabled", Reason: reason}
	}
	ok := func(scope string) clouddriver.Scope { return clouddriver.Scope{Scope: scope, Status: "ok"} }
	keeps := driverOptions{}.keepsScope(GcpConfig{Locations: []string{"us-central1", "us-east1"}}, true)
	shown := func() bool { return true }

	var err error
	said := captureCloudSQLWarnings(t, func() {
		err = judgeScopes("run.googleapis.com/Service", []clouddriver.Scope{
			ok("us-central1"),
			disabled("europe-west1", "regionNotEnabled"),
			disabled("asia-east1", "locationNotListed"),
			disabled("other", "locationNotListed"),
			disabled("us-west1", "notOffered"),
			disabled("us-east1", "regionNotEnabled"),
		}, keeps, shown)
	})
	require.NoError(t, err)
	require.Contains(t, said, "could not list run.googleapis.com/Service in us-east1 (regionNotEnabled); any there are left alone")
	for _, quiet := range []string{"europe-west1", "asia-east1", "other", "us-west1"} {
		require.NotContains(t, said, quiet)
	}

	all := driverOptions{}.keepsScope(GcpConfig{}, true)
	err = judgeScopes("run.googleapis.com/Service", []clouddriver.Scope{disabled("us-central1", "apiDisabled"), disabled("europe-west1", "apiDisabled"), disabled("us-west1", "notOffered")}, all, shown)
	require.ErrorAs(t, err, &APIDisabledError{})

	// An API off in one scope that another was read in is a scope that may hold resources.
	said = captureCloudSQLWarnings(t, func() {
		err = judgeScopes("run.googleapis.com/Service", []clouddriver.Scope{ok("us-central1"), disabled("europe-west1", "apiDisabled")}, all, shown)
	})
	require.NoError(t, err)
	require.Contains(t, said, "could not list run.googleapis.com/Service in europe-west1 (apiDisabled)")
}

// The scope other stands for every location the driver names no scope for, the ones --region names
// among them, so --region and --exclude-region keep it whatever they name.
func TestEveryRunKeepsTheScopeOther(t *testing.T) {
	for _, filter := range []GcpConfig{{}, {Locations: []string{"us-central1"}}, {ExcludeLocations: []string{"us-central1"}}} {
		for _, zonal := range []bool{true, false} {
			require.True(t, driverOptions{}.keepsScope(filter, zonal)(otherScope), "%+v", filter)
		}
	}
}

// The scope other, where the driver names no location, is warned of once when the project's scopes
// show no Compute Engine regions, since resources may then be in any location the list did not name,
// and not when they show them. With its reason apiDisabled and nothing read, the type's API is off.
func TestTheScopeOtherIsJudgedByWhetherTheProjectShowsRegions(t *testing.T) {
	disabled := func(scope, reason string) clouddriver.Scope {
		return clouddriver.Scope{Scope: scope, Status: "disabled", Reason: reason}
	}
	ok := func(scope string) clouddriver.Scope { return clouddriver.Scope{Scope: scope, Status: "ok"} }
	keeps := driverOptions{}.keepsScope(GcpConfig{Locations: []string{"us-central1"}}, false)
	scopes := []clouddriver.Scope{ok("us-central1"), ok("europe-west1"), disabled(otherScope, "locationNotListed")}
	for shown, warns := range map[bool]bool{true: false, false: true} {
		var err error
		said := captureCloudSQLWarnings(t, func() {
			err = judgeScopes("cloudtasks.googleapis.com/Queue", scopes, keeps, func() bool { return shown })
		})
		require.NoError(t, err)
		warning := "listed cloudtasks.googleapis.com/Queue only in the 2 locations the driver names"
		if warns {
			require.Equal(t, 1, strings.Count(said, warning), said)
		} else {
			require.NotContains(t, said, "cloudtasks")
		}
	}

	err := judgeScopes("compute.googleapis.com/Instance", []clouddriver.Scope{disabled(otherScope, "apiDisabled")}, keeps, func() bool { return false })
	require.ErrorAs(t, err, &APIDisabledError{})
}

// The run that lists compute instances in one region of a project with the Compute Engine API off
// learns the API is off, as cloud-nuke's own code does, rather than find none: the driver names no
// region, and only its scope other says why.
func TestComputeInstancesInARegionWithComputeEngineOffFindTheAPIOff(t *testing.T) {
	clouddrivertest.DisableScopes(t, map[string]string{otherScope: "apiDisabled"})
	clouddrivertest.UseScopes(t, "global")
	r := driverBackedOf(t, NewComputeInstances(), "compute.googleapis.com/Instance", nil, GcpConfig{Locations: []string{"us-central1"}},
		WarnProtected("deletionProtection", "compute instances", "Compute Engine"))
	_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.ErrorAs(t, err, &APIDisabledError{})
}

// Through the driver, a type whose list has the scope other is warned of only in a project whose
// scopes show no Compute Engine regions.
func TestAListsScopeOtherIsWarnedOfOnlyWithoutComputeRegions(t *testing.T) {
	typ := clouddriver.Type{Type: "run.googleapis.com/Service", ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true}
	service := []clouddriver.Resource{{NativeID: "projects/p/locations/us-central1/services/s", Scope: "us-central1", Name: "s", Tags: map[string]string{}, Deletable: true}}
	clouddrivertest.DisableScopes(t, map[string]string{otherScope: "locationNotListed"})
	for regions, warns := range map[bool]bool{true: false, false: true} {
		if regions {
			clouddrivertest.UseScopes(t, "global", "us-central1", "us-central1-a")
		} else {
			clouddrivertest.UseScopes(t, "global")
		}
		r := listerOf(t, typ, service, GcpConfig{Locations: []string{"us-central1"}}, config.ResourceType{})
		var ids []string
		var err error
		said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
		require.NoError(t, err)
		require.Equal(t, []string{"projects/p/locations/us-central1/services/s"}, ids)
		require.Equal(t, warns, strings.Contains(said, "only in the 1 location the driver names"), said)
	}
}
