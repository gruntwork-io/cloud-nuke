package resources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeCloudRunJobs struct {
	locations    []string
	locationsErr error

	jobs      map[string][]CloudRunJob
	refuse    map[string]error
	onList    func(location string) error
	deleteErr error

	asked   []string
	deleted []string
}

func (f *fakeCloudRunJobs) ListLocations(ctx context.Context, projectID string) ([]string, error) {
	if f.locationsErr != nil {
		return nil, f.locationsErr
	}
	return f.locations, nil
}

func (f *fakeCloudRunJobs) ListJobs(ctx context.Context, projectID, location string) ([]CloudRunJob, error) {
	f.asked = append(f.asked, location)
	if f.onList != nil {
		if err := f.onList(location); err != nil {
			return nil, err
		}
	}
	if err, refused := f.refuse[location]; refused {
		return nil, err
	}
	return f.jobs[location], nil
}

func (f *fakeCloudRunJobs) DeleteJob(ctx context.Context, name string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, name)
	return nil
}

func jobIn(location, name string) CloudRunJob {
	return CloudRunJob{
		Name:     fmt.Sprintf("projects/p/locations/%s/jobs/%s", location, name),
		Location: location,
	}
}

func TestCloudRunJobs_ResourceName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "cloud-run-job", NewCloudRunJobs().ResourceName())
}

func TestListCloudRunJobsAsksOnlyTheRegionsTheFilterAllows(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		cfg   GcpConfig
		asked []string
		kept  []string
	}{
		{
			name:  "no filter asks every region",
			cfg:   GcpConfig{ProjectID: "p"},
			asked: []string{"us-central1", "europe-west4"},
			kept: []string{
				"projects/p/locations/us-central1/jobs/one",
				"projects/p/locations/europe-west4/jobs/two",
			},
		},
		{
			name:  "a region asks only its own",
			cfg:   GcpConfig{ProjectID: "p", Locations: []string{"europe-west4"}},
			asked: []string{"europe-west4"},
			kept:  []string{"projects/p/locations/europe-west4/jobs/two"},
		},
		{
			name:  "an exclusion skips its own",
			cfg:   GcpConfig{ProjectID: "p", ExcludeLocations: []string{"europe-west4"}},
			asked: []string{"us-central1"},
			kept:  []string{"projects/p/locations/us-central1/jobs/one"},
		},
		{
			name: "exclusion beats inclusion",
			cfg: GcpConfig{
				ProjectID:        "p",
				Locations:        []string{"us-central1", "europe-west4"},
				ExcludeLocations: []string{"us-central1"},
			},
			asked: []string{"europe-west4"},
			kept:  []string{"projects/p/locations/europe-west4/jobs/two"},
		},
		{
			name:  "a region is matched however it is typed",
			cfg:   GcpConfig{ProjectID: "p", Locations: []string{"EUROPE-WEST4"}},
			asked: []string{"europe-west4"},
			kept:  []string{"projects/p/locations/europe-west4/jobs/two"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeCloudRunJobs{
				locations: []string{"us-central1", "europe-west4"},
				jobs: map[string][]CloudRunJob{
					"us-central1":  {jobIn("us-central1", "one")},
					"europe-west4": {jobIn("europe-west4", "two")},
				},
			}

			identifiers, err := listCloudRunJobs(context.Background(), client,
				resource.Scope{ProjectID: "p"}, config.ResourceType{}, tc.cfg)
			require.NoError(t, err)

			kept := make([]string, 0, len(identifiers))
			for _, id := range identifiers {
				kept = append(kept, *id)
			}
			assert.ElementsMatch(t, tc.kept, kept)
			assert.ElementsMatch(t, tc.asked, client.asked)
		})
	}
}

func TestListCloudRunJobsAsksNothingWhenTheFilterRulesOutEveryRegion(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{locations: []string{"us-central1"}}

	identifiers, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{},
		GcpConfig{ProjectID: "p", Locations: []string{"asia-northeast1"}})
	require.NoError(t, err)

	assert.Empty(t, identifiers)
	assert.Empty(t, client.asked)
}

func TestListCloudRunJobsKeepsGoingWhenOneRegionRefuses(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{
		locations: []string{"us-central1", "europe-west4"},
		jobs: map[string][]CloudRunJob{
			"europe-west4": {jobIn("europe-west4", "two")},
		},
		refuse: map[string]error{"us-central1": errors.New("permission denied")},
	}

	identifiers, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)

	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/locations/europe-west4/jobs/two", *identifiers[0])
}

func TestListCloudRunJobsFailsWhenEveryRegionRefuses(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("permission denied")
	client := &fakeCloudRunJobs{
		locations: []string{"us-central1", "europe-west4"},
		refuse: map[string]error{
			"us-central1":  errors.New("region unavailable"),
			"europe-west4": sentinel,
		},
	}

	_, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.Error(t, err)
	require.ErrorIs(t, err, sentinel)
	assert.Contains(t, err.Error(), "any of the 2 regions")
}

func TestListCloudRunJobsReportsALocationFailure(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{locationsErr: errors.New("run.googleapis.com is not enabled")}

	_, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not enabled")
}

func TestListCloudRunJobsFiltersOnTheShortNameAndKeepsTheFullOne(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{
		locations: []string{"us-central1"},
		jobs: map[string][]CloudRunJob{
			"us-central1": {jobIn("us-central1", "keep-me"), jobIn("us-central1", "drop-me")},
		},
	}

	byName := config.ResourceType{IncludeRule: config.FilterRule{
		NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^keep-")}},
	}}
	identifiers, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, byName, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)

	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/locations/us-central1/jobs/keep-me", *identifiers[0])
}

func TestListCloudRunJobsFiltersOnLabelsAndTime(t *testing.T) {
	t.Parallel()

	now := time.Now()
	labelled := jobIn("us-central1", "keep-me")
	labelled.Labels = map[string]string{"env": "test"}
	labelled.Created = now
	plain := jobIn("us-central1", "drop-me")
	plain.Created = now

	client := &fakeCloudRunJobs{
		locations: []string{"us-central1"},
		jobs:      map[string][]CloudRunJob{"us-central1": {labelled, plain}},
	}

	byLabel := config.ResourceType{IncludeRule: config.FilterRule{
		Tags: map[string]config.Expression{"env": {RE: *regexp.MustCompile("^test$")}},
	}}
	identifiers, err := listCloudRunJobs(context.Background(), client,
		resource.Scope{ProjectID: "p"}, byLabel, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)
	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/locations/us-central1/jobs/keep-me", *identifiers[0])

	// Verify the eligible older job stays while both the recent job and an
	// undated job are excluded under a time filter.
	old := jobIn("us-central1", "old-one")
	old.Created = now.Add(-48 * time.Hour)
	undated := jobIn("us-central1", "no-time")
	aged := &fakeCloudRunJobs{
		locations: []string{"us-central1"},
		jobs:      map[string][]CloudRunJob{"us-central1": {labelled, old, undated}},
	}

	cutoff := now.Add(-time.Hour)
	byTime := config.ResourceType{ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}
	identifiers, err = listCloudRunJobs(context.Background(), aged,
		resource.Scope{ProjectID: "p"}, byTime, GcpConfig{ProjectID: "p"})
	require.NoError(t, err)
	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/locations/us-central1/jobs/old-one", *identifiers[0])
}

func TestListCloudRunJobsStopsOnCancellation(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{locations: []string{"us-central1", "europe-west4"}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := listCloudRunJobs(ctx, client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, client.asked)
}

func TestListCloudRunJobsReturnsCancellationOnFinalRegion(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &fakeCloudRunJobs{
		locations: []string{"us-central1", "europe-west4"},
		jobs: map[string][]CloudRunJob{
			"us-central1": {jobIn("us-central1", "one")},
		},
		onList: func(location string) error {
			if location == "europe-west4" {
				cancel()
				return ctx.Err()
			}
			return nil
		},
	}

	identifiers, err := listCloudRunJobs(ctx, client,
		resource.Scope{ProjectID: "p"}, config.ResourceType{}, GcpConfig{ProjectID: "p"})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, identifiers)
	assert.Equal(t, []string{"us-central1", "europe-west4"}, client.asked)
}

func TestNukeCloudRunJobDeletesByFullName(t *testing.T) {
	t.Parallel()

	client := &fakeCloudRunJobs{}
	name := "projects/p/locations/us-central1/jobs/one"

	require.NoError(t, deleteCloudRunJob(context.Background(), client, &name))
	assert.Equal(t, []string{name}, client.deleted)
}

func TestNukeCloudRunJobWrapsDeleteError(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("delete failed")
	client := &fakeCloudRunJobs{deleteErr: sentinel}
	name := "projects/p/locations/us-central1/jobs/one"

	err := deleteCloudRunJob(context.Background(), client, &name)
	require.ErrorIs(t, err, sentinel)
	assert.Contains(t, err.Error(), name)
}
