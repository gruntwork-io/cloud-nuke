package resources

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	compute "google.golang.org/api/compute/v1"
)

type fakeComputeDisks struct {
	disks        []ComputeDisk
	listErr      error
	zonalErr     error
	regionalErr  error
	deletedZonal []string
	deletedReg   []string
}

func (f *fakeComputeDisks) ListDisks(ctx context.Context, projectID string) ([]ComputeDisk, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.disks, nil
}

func (f *fakeComputeDisks) DeleteZonalDisk(ctx context.Context, projectID, zone, name string) error {
	if f.zonalErr != nil {
		return f.zonalErr
	}
	f.deletedZonal = append(f.deletedZonal, projectID+"/"+zone+"/"+name)
	return nil
}

func (f *fakeComputeDisks) DeleteRegionalDisk(ctx context.Context, projectID, region, name string) error {
	if f.regionalErr != nil {
		return f.regionalErr
	}
	f.deletedReg = append(f.deletedReg, projectID+"/"+region+"/"+name)
	return nil
}

func TestComputeDisks_ResourceName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "compute-disk", NewComputeDisks().ResourceName())
}

func TestListComputeDisksMatchesZonalAndRegionalLocations(t *testing.T) {
	t.Parallel()

	client := &fakeComputeDisks{disks: []ComputeDisk{
		{Name: "zonal-a", Zone: "us-central1-a"},
		{Name: "zonal-b", Zone: "us-central1-b"},
		{Name: "regional-central", Region: "us-central1"},
		{Name: "zonal-eu", Zone: "europe-west4-a"},
		{Name: "regional-eu", Region: "europe-west4"},
	}}

	for _, tc := range []struct {
		name     string
		cfg      GcpConfig
		expected []string
	}{
		{
			name:     "no filter keeps every disk",
			cfg:      GcpConfig{ProjectID: "p"},
			expected: []string{"zonal-a", "zonal-b", "regional-central", "zonal-eu", "regional-eu"},
		},
		{
			name:     "a region keeps its zones and regional disks",
			cfg:      GcpConfig{ProjectID: "p", Locations: []string{"us-central1"}},
			expected: []string{"zonal-a", "zonal-b", "regional-central"},
		},
		{
			name:     "a zone keeps only disks in that zone",
			cfg:      GcpConfig{ProjectID: "p", Locations: []string{"us-central1-a"}},
			expected: []string{"zonal-a"},
		},
		{
			name:     "excluding a region drops its zones and regional disks",
			cfg:      GcpConfig{ProjectID: "p", ExcludeLocations: []string{"us-central1"}},
			expected: []string{"zonal-eu", "regional-eu"},
		},
		{
			name:     "excluding a zone leaves sibling zones and regional disks",
			cfg:      GcpConfig{ProjectID: "p", Locations: []string{"us-central1"}, ExcludeLocations: []string{"us-central1-a"}},
			expected: []string{"zonal-b", "regional-central"},
		},
		{
			name:     "location matching is case insensitive",
			cfg:      GcpConfig{ProjectID: "p", Locations: []string{"US-CENTRAL1"}},
			expected: []string{"zonal-a", "zonal-b", "regional-central"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			identifiers, err := listComputeDisks(context.Background(), client,
				resource.Scope{ProjectID: "p"}, config.ResourceType{}, tc.cfg)
			require.NoError(t, err)

			kept := make([]string, 0, len(identifiers))
			for _, id := range identifiers {
				_, _, _, name, parseErr := parseDiskIdentifier(*id)
				require.NoError(t, parseErr)
				kept = append(kept, name)
			}
			assert.ElementsMatch(t, tc.expected, kept)
		})
	}
}

func TestListComputeDisksSkipsAttachedDisks(t *testing.T) {
	t.Parallel()

	client := &fakeComputeDisks{disks: []ComputeDisk{
		{Name: "attached-zonal", Zone: "us-central1-a", InUse: true},
		{Name: "attached-regional", Region: "us-central1", InUse: true},
		{Name: "free-zonal", Zone: "us-central1-a"},
		{Name: "free-regional", Region: "us-central1"},
	}}

	identifiers, err := listComputeDisks(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)

	got := make([]string, 0, len(identifiers))
	for _, id := range identifiers {
		got = append(got, *id)
	}
	assert.ElementsMatch(t, []string{
		"projects/p/zones/us-central1-a/disks/free-zonal",
		"projects/p/regions/us-central1/disks/free-regional",
	}, got)
}

func TestListComputeDisksFiltersOnNameLabelsAndTime(t *testing.T) {
	t.Parallel()

	now := time.Now()
	old := now.Add(-48 * time.Hour)

	client := &fakeComputeDisks{disks: []ComputeDisk{
		{Name: "keep-old", Zone: "us-central1-a", Created: old, Labels: map[string]string{"env": "test"}},
		{Name: "drop-old", Zone: "us-central1-a", Created: old, Labels: map[string]string{"env": "test"}},
		{Name: "keep-prod", Zone: "us-central1-a", Created: old, Labels: map[string]string{"env": "prod"}},
		{Name: "keep-new", Zone: "us-central1-a", Created: now, Labels: map[string]string{"env": "test"}},
		{Name: "keep-undated", Region: "us-central1", Labels: map[string]string{"env": "test"}},
	}}

	cutoff := now.Add(-time.Hour)
	filter := config.ResourceType{
		IncludeRule: config.FilterRule{
			NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^keep-")}},
			Tags:        map[string]config.Expression{"env": {RE: *regexp.MustCompile("^test$")}},
		},
		ExcludeRule: config.FilterRule{
			TimeAfter: &cutoff,
		},
	}

	identifiers, err := listComputeDisks(context.Background(), client,
		resource.Scope{ProjectID: "p"}, filter, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)
	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/zones/us-central1-a/disks/keep-old", *identifiers[0])
}

func TestListComputeDisksReportsAListFailure(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("permission denied")
	client := &fakeComputeDisks{listErr: sentinel}

	_, err := listComputeDisks(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.ErrorIs(t, err, sentinel)
}

func TestDiskIdentifiersRoundTrip(t *testing.T) {
	t.Parallel()

	zonal := zonalDiskIdentifier("my-project", "us-central1-a", "data-1")
	assert.Equal(t, "projects/my-project/zones/us-central1-a/disks/data-1", zonal)
	projectID, scopeType, loc, name, err := parseDiskIdentifier(zonal)
	require.NoError(t, err)
	assert.Equal(t, []string{"my-project", "zones", "us-central1-a", "data-1"}, []string{projectID, scopeType, loc, name})

	regional := regionalDiskIdentifier("my-project", "us-central1", "rep-1")
	assert.Equal(t, "projects/my-project/regions/us-central1/disks/rep-1", regional)
	projectID, scopeType, loc, name, err = parseDiskIdentifier(regional)
	require.NoError(t, err)
	assert.Equal(t, []string{"my-project", "regions", "us-central1", "rep-1"}, []string{projectID, scopeType, loc, name})

	for _, wrong := range []string{
		"data-1",
		"projects/p/locations/us-central1/disks/data-1",
		"projects/p/zones/us-central1-a/instances/data-1",
		"projects/p/zones/us-central1-a/disks",
		"projects//zones/us-central1-a/disks/data-1",
	} {
		_, _, _, _, parseErr := parseDiskIdentifier(wrong)
		assert.Error(t, parseErr, wrong)
	}
}

func TestNukeComputeDiskDispatchesZonalAndRegionalDeletes(t *testing.T) {
	t.Parallel()

	client := &fakeComputeDisks{}
	zonalID := zonalDiskIdentifier("my-project", "us-central1-a", "data-1")
	regionalID := regionalDiskIdentifier("my-project", "us-central1", "rep-1")

	require.NoError(t, deleteComputeDisk(context.Background(), client, &zonalID))
	require.NoError(t, deleteComputeDisk(context.Background(), client, &regionalID))
	assert.Equal(t, []string{"my-project/us-central1-a/data-1"}, client.deletedZonal)
	assert.Equal(t, []string{"my-project/us-central1/rep-1"}, client.deletedReg)

	wrong := "data-1"
	require.Error(t, deleteComputeDisk(context.Background(), client, &wrong))
	assert.Len(t, client.deletedZonal, 1)
	assert.Len(t, client.deletedReg, 1)

	sentinel := errors.New("delete failed")
	failClient := &fakeComputeDisks{zonalErr: sentinel, regionalErr: sentinel}
	require.ErrorIs(t, deleteComputeDisk(context.Background(), failClient, &zonalID), sentinel)
	require.ErrorIs(t, deleteComputeDisk(context.Background(), failClient, &regionalID), sentinel)
}

func TestIncompleteDiskListDetectsUnreachableScopesAndWarnings(t *testing.T) {
	t.Parallel()

	unfiltered := GcpConfig{ProjectID: "p"}
	usCentral := GcpConfig{ProjectID: "p", Locations: []string{"us-central1"}}

	benign := &compute.DiskAggregatedList{
		Items: map[string]compute.DisksScopedList{
			"zones/us-central1-a": {
				Warning: &compute.DisksScopedListWarning{
					Code:    "NO_RESULTS_ON_PAGE",
					Message: "There are no results for scope 'zones/us-central1-a' on this page.",
				},
			},
		},
	}
	require.NoError(t, incompleteDiskList(benign, unfiltered))

	unreachable := &compute.DiskAggregatedList{
		Unreachables: []string{"zones/us-east1-b"},
	}
	err := incompleteDiskList(unreachable, unfiltered)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zones/us-east1-b")

	// Unrelated unreachable scopes do not block a --region-scoped run.
	require.NoError(t, incompleteDiskList(unreachable, usCentral))

	// In-scope unreachable zones and regions are still rejected.
	inScopeZone := &compute.DiskAggregatedList{
		Unreachables: []string{"zones/us-central1-b"},
	}
	err = incompleteDiskList(inScopeZone, usCentral)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zones/us-central1-b")

	inScopeRegion := &compute.DiskAggregatedList{
		Unreachables: []string{"regions/us-central1"},
	}
	err = incompleteDiskList(inScopeRegion, usCentral)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "regions/us-central1")

	// Malformed or unknown scope keys fail closed in both unreachable lists
	// and scoped warnings even under a location filter.
	for _, malformed := range []string{
		"global",
		"zones/",
		"regions/",
		"zones/us-east1-c/extra",
		"regions/europe-west4/extra",
		"zones/ ",
	} {
		unparseable := &compute.DiskAggregatedList{
			Unreachables: []string{malformed},
		}
		err = incompleteDiskList(unparseable, usCentral)
		require.Error(t, err, "unreachable scope %q", malformed)
		assert.Contains(t, err.Error(), malformed)

		malformedWarn := &compute.DiskAggregatedList{
			Items: map[string]compute.DisksScopedList{
				malformed: {
					Warning: &compute.DisksScopedListWarning{
						Code:    "UNREACHABLE",
						Message: "Scope is unreachable",
					},
				},
			},
		}
		err = incompleteDiskList(malformedWarn, usCentral)
		require.Error(t, err, "scoped warning %q", malformed)
		assert.Contains(t, err.Error(), malformed)
	}

	scopedWarn := &compute.DiskAggregatedList{
		Items: map[string]compute.DisksScopedList{
			"regions/europe-west4": {
				Warning: &compute.DisksScopedListWarning{
					Code:    "UNREACHABLE",
					Message: "Scope is unreachable",
				},
			},
		},
	}
	err = incompleteDiskList(scopedWarn, unfiltered)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "regions/europe-west4")
	require.NoError(t, incompleteDiskList(scopedWarn, usCentral))

	inScopeWarn := &compute.DiskAggregatedList{
		Items: map[string]compute.DisksScopedList{
			"zones/us-central1-a": {
				Warning: &compute.DisksScopedListWarning{
					Code:    "UNREACHABLE",
					Message: "Scope is unreachable",
				},
			},
		},
	}
	err = incompleteDiskList(inScopeWarn, usCentral)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zones/us-central1-a")

	// Project-wide page warnings have no scope and always fail.
	pageWarn := &compute.DiskAggregatedList{
		Warning: &compute.DiskAggregatedListWarning{
			Code:    "PARTIAL_SUCCESS",
			Message: "Partial results",
		},
	}
	err = incompleteDiskList(pageWarn, usCentral)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PARTIAL_SUCCESS")
}
