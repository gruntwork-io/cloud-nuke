package resources

import (
	"context"
	"os"
	"testing"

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

// runService is a Cloud Run service named name in region, which the driver can delete.
func runService(region, name string) clouddriver.Resource {
	return clouddriver.Resource{NativeID: "projects/p/locations/" + region + "/services/" + name, Scope: region, Name: name, Tags: map[string]string{}, Deletable: true}
}

// listRunServices lists, through a stand-in driver holding resources, the Cloud Run services a run
// with cfg takes, and what it told a person.
func listRunServices(t *testing.T, resources []clouddriver.Resource, cfg GcpConfig) ([]string, string, error) {
	t.Helper()
	r := driverBackedOf(t, NewCloudRunServices(), "run.googleapis.com/Service", resources, cfg)
	var ids []string
	var err error
	said := captureCloudSQLWarnings(t, func() { ids, err = r.GetAndSetIdentifiers(context.Background(), config.Config{}) })
	return ids, said, err
}

// --region keeps a zone of the region it names, but a region only by its own name: us keeps nothing in
// us-central1, as europe keeps nothing in europe-west1. A Cloud Run service lives in a region and a
// compute instance in a zone.
func TestARegionFilterKeepsAZoneOfTheRegionButNoRegionThatSharesItsPrefix(t *testing.T) {
	instance := func(zone string) clouddriver.Resource {
		return clouddriver.Resource{NativeID: "projects/p/zones/" + zone + "/instances/vm", Scope: zone, Name: "vm", Tags: map[string]string{}, Deletable: true}
	}
	for _, c := range []struct {
		cfg                 GcpConfig
		services, instances []string
	}{
		{GcpConfig{Locations: []string{"us"}}, []string{}, []string{}},
		{GcpConfig{Locations: []string{"europe"}}, []string{}, []string{}},
		{GcpConfig{Locations: []string{"us-central1"}}, []string{"projects/p/locations/us-central1/services/s"}, []string{"projects/p/zones/us-central1-a/instances/vm"}},
		{GcpConfig{ExcludeLocations: []string{"us-central1"}}, []string{"projects/p/locations/europe-west1/services/s"}, []string{"projects/p/zones/europe-west1-b/instances/vm"}},
	} {
		services, _, err := listRunServices(t, []clouddriver.Resource{runService("us-central1", "s"), runService("europe-west1", "s")}, c.cfg)
		require.NoError(t, err)
		require.Equal(t, c.services, services, "%+v", c.cfg)

		r := driverBackedOf(t, NewComputeInstances(), "compute.googleapis.com/Instance", []clouddriver.Resource{instance("us-central1-a"), instance("europe-west1-b")}, c.cfg,
			WarnProtected("deletionProtection", "compute instances", "Compute Engine"))
		instances, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.NoError(t, err)
		require.Equal(t, c.instances, instances, "%+v", c.cfg)
	}
}

// A scope the driver could not read is left with a warning, as cloud-nuke's own code leaves a Cloud
// Run region it could not list, and fails the type only when the driver read no scope --region keeps.
// One outside the filter holds nothing the run would take, so it is not warned of.
func TestAnUnreadGCPScopeIsWarnedOfAndFailsTheTypeOnlyWhenNoneWasRead(t *testing.T) {
	fixtures := func() []clouddriver.Resource {
		return []clouddriver.Resource{runService("us-central1", "s"), {NativeID: "projects/p/locations/europe-west1/services/unreadable", Scope: "europe-west1"}}
	}
	for _, c := range []struct {
		cfg  GcpConfig
		warn string
	}{
		{GcpConfig{}, "could not list run.googleapis.com/Service in 1 of 2 locations (europe-west1), so any there are left alone"},
		{GcpConfig{Locations: []string{"us-central1"}}, ""},
		{GcpConfig{ExcludeLocations: []string{"europe-west1"}}, ""},
	} {
		ids, said, err := listRunServices(t, fixtures(), c.cfg)
		require.NoError(t, err, "%+v", c.cfg)
		require.Equal(t, []string{"projects/p/locations/us-central1/services/s"}, ids, "%+v", c.cfg)
		if c.warn == "" {
			require.NotContains(t, said, "europe-west1", "%+v", c.cfg)
		} else {
			require.Contains(t, said, c.warn)
		}
	}

	_, _, err := listRunServices(t, fixtures(), GcpConfig{Locations: []string{"europe-west1"}})
	require.ErrorContains(t, err, "could not read run.googleapis.com/Service in any of the 1 locations")
}

// A disabled scope is judged against what the run asks for: one --region leaves out, and one where
// Google does not offer the type, are not warned of; any other that may hold resources is. A type
// whose API is off wherever the driver looked is an APIDisabledError, which the run reports only for a
// type the user named, as it does for cloud-nuke's own code.
func TestDisabledGCPScopesAreJudgedAgainstTheRun(t *testing.T) {
	clouddrivertest.DisableScopes(t, map[string]string{
		"europe-west1": "regionNotEnabled",
		"asia-east1":   "locationNotListed",
		"us-west1":     "notOffered",
		"us-east1":     "regionNotEnabled",
	})
	ids, said, err := listRunServices(t, []clouddriver.Resource{runService("us-central1", "s")}, GcpConfig{Locations: []string{"us-central1", "us-east1"}})
	require.NoError(t, err)
	require.Equal(t, []string{"projects/p/locations/us-central1/services/s"}, ids)
	require.Contains(t, said, "could not list run.googleapis.com/Service in us-east1 (regionNotEnabled); any there are left alone")
	for _, quiet := range []string{"europe-west1", "asia-east1", "us-west1"} {
		require.NotContains(t, said, quiet)
	}

	clouddrivertest.DisableScopes(t, map[string]string{"us-central1": "apiDisabled", "europe-west1": "apiDisabled", "us-west1": "notOffered"})
	_, _, err = listRunServices(t, nil, GcpConfig{})
	require.ErrorAs(t, err, &APIDisabledError{})

	// An API off in one scope that another was read in is a scope that may hold resources.
	clouddrivertest.DisableScopes(t, map[string]string{"europe-west1": "apiDisabled"})
	_, said, err = listRunServices(t, []clouddriver.Resource{runService("us-central1", "s")}, GcpConfig{})
	require.NoError(t, err)
	require.Contains(t, said, "could not list run.googleapis.com/Service in europe-west1 (apiDisabled)")
}

// With the Compute Engine API off, the driver names no zone, and only its scope other says why. That
// scope stands for every zone, the ones --region names among them, so a run that lists compute
// instances learns the API is off, as cloud-nuke's own code does, rather than find none, whatever
// --region or --exclude-region names.
func TestComputeInstancesWithComputeEngineOffFindTheAPIOff(t *testing.T) {
	clouddrivertest.DisableScopes(t, map[string]string{otherScope: "apiDisabled"})
	for _, cfg := range []GcpConfig{{}, {Locations: []string{"us-central1"}}, {ExcludeLocations: []string{"us-central1"}}} {
		r := driverBackedOf(t, NewComputeInstances(), "compute.googleapis.com/Instance", nil, cfg,
			WarnProtected("deletionProtection", "compute instances", "Compute Engine"))
		_, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
		require.ErrorAs(t, err, &APIDisabledError{}, "%+v", cfg)
	}
}
