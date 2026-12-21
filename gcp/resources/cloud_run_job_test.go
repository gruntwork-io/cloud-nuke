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
	locations []string
	jobs      map[string][]CloudRunJob
	onList    func(location string) error
	deleteErr error

	asked   []string
	deleted []string
}

func (f *fakeCloudRunJobs) ListLocations(ctx context.Context, projectID string) ([]string, error) {
	return f.locations, nil
}

func (f *fakeCloudRunJobs) ListJobs(ctx context.Context, projectID, location string) ([]CloudRunJob, error) {
	f.asked = append(f.asked, location)
	if f.onList != nil {
		if err := f.onList(location); err != nil {
			return nil, err
		}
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
		Name: fmt.Sprintf("projects/p/locations/%s/jobs/%s", location, name),
	}
}

func TestCloudRunJobs_ResourceName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "cloud-run-job", NewCloudRunJobs().ResourceName())
}

// listCloudRunResources scenarios are covered in cloud_run_test.go; this test
// checks that listCloudRunJobs wires locations, jobs, and each CloudRunJob
// field (name, labels, creation time) into the shared helper.
func TestListCloudRunJobsWiresRegionNameLabelAndTimeFilters(t *testing.T) {
	t.Parallel()

	now := time.Now()
	old := now.Add(-48 * time.Hour)

	keep := jobIn("us-central1", "keep-old")
	keep.Labels = map[string]string{"env": "test"}
	keep.Created = old

	wrongName := jobIn("us-central1", "drop-old")
	wrongName.Labels = map[string]string{"env": "test"}
	wrongName.Created = old

	wrongLabel := jobIn("us-central1", "keep-prod")
	wrongLabel.Labels = map[string]string{"env": "prod"}
	wrongLabel.Created = old

	tooNew := jobIn("us-central1", "keep-new")
	tooNew.Labels = map[string]string{"env": "test"}
	tooNew.Created = now

	undated := jobIn("us-central1", "keep-undated")
	undated.Labels = map[string]string{"env": "test"}

	otherRegion := jobIn("europe-west4", "keep-other")
	otherRegion.Labels = map[string]string{"env": "test"}
	otherRegion.Created = old

	client := &fakeCloudRunJobs{
		locations: []string{"us-central1", "europe-west4"},
		jobs: map[string][]CloudRunJob{
			"us-central1":  {keep, wrongName, wrongLabel, tooNew, undated},
			"europe-west4": {otherRegion},
		},
	}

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

	identifiers, err := listCloudRunJobs(
		context.Background(),
		client,
		resource.Scope{ProjectID: "p"},
		filter,
		GcpConfig{ProjectID: "p", Locations: []string{"us-central1"}},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"us-central1"}, client.asked)
	require.Len(t, identifiers, 1)
	assert.Equal(t, "projects/p/locations/us-central1/jobs/keep-old", *identifiers[0])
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
