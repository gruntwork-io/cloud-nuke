package resources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"google.golang.org/api/googleapi"
	runv1 "google.golang.org/api/run/v1"
	runv2 "google.golang.org/api/run/v2"
)

// CloudRunJobsAPI is the part of the Cloud Run Admin API this resource uses.
// Like services, the v2 jobs list call refuses the "-" wildcard for a location,
// so a run asks each region in turn. Those listing decisions live here while
// the SDK clients and long-running delete stay in the adapter below.
type CloudRunJobsAPI interface {
	// ListLocations returns the regions where this project can run Cloud Run.
	ListLocations(ctx context.Context, projectID string) ([]string, error)

	// ListJobs returns the jobs in one region.
	ListJobs(ctx context.Context, projectID, location string) ([]CloudRunJob, error)

	// DeleteJob deletes one job by its full name and waits for the operation
	// to finish. Deleting one that is already gone is not an error.
	DeleteJob(ctx context.Context, name string) error
}

// CloudRunJob is what this resource needs about one job.
type CloudRunJob struct {
	// Name is the full resource name,
	// projects/{project}/locations/{location}/jobs/{job}, which is what the
	// delete call takes.
	Name string

	// Location is the region the job lives in.
	Location string

	Created time.Time
	Labels  map[string]string
}

// NewCloudRunJobs creates the Cloud Run job resource.
func NewCloudRunJobs() GcpResource {
	gcpCfg := &GcpConfig{}

	// The lister asks one region at a time, so it reads the location filter
	// itself rather than letting the adapter drop answers afterwards.
	return NewGcpResourceWithLocationScope(&resource.Resource[CloudRunJobsAPI]{
		ResourceTypeName: "cloud-run-job",
		BatchSize:        DefaultBatchSize,
		InitClient: WrapGcpInitClient(func(r *resource.Resource[CloudRunJobsAPI], cfg GcpConfig) {
			*gcpCfg = cfg
			r.Scope.ProjectID = cfg.ProjectID

			locations, err := runv1.NewService(context.Background())
			if err != nil {
				r.InitializationError = fmt.Errorf("failed to create Cloud Run location client: %w", err)
				return
			}
			jobs, jobsErr := runv2.NewService(context.Background())
			if jobsErr != nil {
				r.InitializationError = fmt.Errorf("failed to create Cloud Run client: %w", jobsErr)
				return
			}
			r.Client = cloudRunJobsClient{locations: locations, jobs: jobs}
		}),
		ConfigGetter: func(c config.Config) config.ResourceType {
			return c.GcpCloudRunJob
		},
		Lister: func(ctx context.Context, client CloudRunJobsAPI, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
			return listCloudRunJobs(ctx, client, scope, cfg, *gcpCfg)
		},
		Nuker: resource.SequentialDeleter(deleteCloudRunJob),
	}, LocationAppliedByLister)
}

// listCloudRunJobs returns the jobs in the regions the location filter allows
// and the config filters keep.
func listCloudRunJobs(ctx context.Context, client CloudRunJobsAPI, scope resource.Scope, cfg config.ResourceType, gcpCfg GcpConfig) ([]*string, error) {
	locations, err := client.ListLocations(ctx, scope.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("error listing Cloud Run locations: %w", err)
	}

	var asked []string
	for _, location := range locations {
		if gcpCfg.MatchesLocationFilter(location) {
			asked = append(asked, location)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}

	var result []*string
	var refused []string
	var lastErr error

	for _, location := range asked {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		jobs, listErr := client.ListJobs(ctx, scope.ProjectID, location)
		if listErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			logging.Debugf("Could not list Cloud Run jobs in %s: %v", location, listErr)
			refused = append(refused, location)
			lastErr = listErr
			continue
		}

		for _, job := range jobs {
			name := job.Name
			created := job.Created

			short := shortResourceName(name)
			value := config.ResourceValue{Name: &short, Tags: job.Labels}
			if !created.IsZero() {
				value.Time = &created
			}

			if cfg.ShouldInclude(value) {
				result = append(result, &name)
			}
		}
	}

	// Every region refusing means nothing was read; returning an empty list
	// would falsely report the project clean.
	if len(refused) == len(asked) {
		return nil, fmt.Errorf("could not list Cloud Run jobs in any of the %d regions asked for, the last failure in %s: %w", len(asked), refused[len(refused)-1], lastErr)
	}

	if len(refused) > 0 {
		logging.Warnf("Could not list Cloud Run jobs in %d of %d regions (%s), so any job there is left alone.", len(refused), len(asked), strings.Join(refused, ", "))
	}

	return result, nil
}

// deleteCloudRunJob deletes one job by its full name.
func deleteCloudRunJob(ctx context.Context, client CloudRunJobsAPI, name *string) error {
	if err := client.DeleteJob(ctx, *name); err != nil {
		return fmt.Errorf("error deleting Cloud Run job %s: %w", *name, err)
	}

	logging.Debugf("Deleted Cloud Run job: %s", *name)
	return nil
}

// cloudRunJobsClient drives the SDK for Cloud Run v1 location discovery and v2
// job listing and deletion.
type cloudRunJobsClient struct {
	locations *runv1.APIService
	jobs      *runv2.Service
}

func (c cloudRunJobsClient) ListLocations(ctx context.Context, projectID string) ([]string, error) {
	return listCloudRunLocations(ctx, c.locations, projectID)
}

func (c cloudRunJobsClient) ListJobs(ctx context.Context, projectID, location string) ([]CloudRunJob, error) {
	var found []CloudRunJob

	parent := fmt.Sprintf("projects/%s/locations/%s", projectID, location)
	call := c.jobs.Projects.Locations.Jobs.List(parent)
	if err := call.Pages(ctx, func(page *runv2.GoogleCloudRunV2ListJobsResponse) error {
		for _, job := range page.Jobs {
			if job == nil {
				continue
			}

			created, parseErr := time.Parse(time.RFC3339, job.CreateTime)
			if parseErr != nil {
				// A job whose age cannot be read is still kept for unfiltered
				// runs; the config layer skips it when a time filter is active.
				logging.Debugf("Could not read the creation time of Cloud Run job %s: %v", job.Name, parseErr)
				created = time.Time{}
			}

			found = append(found, CloudRunJob{
				Name:     job.Name,
				Location: location,
				Created:  created,
				Labels:   job.Labels,
			})
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return found, nil
}

func (c cloudRunJobsClient) DeleteJob(ctx context.Context, name string) error {
	operation, err := c.jobs.Projects.Locations.Jobs.Delete(name).Context(ctx).Do()
	if err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == 404 {
			return nil
		}
		return err
	}

	return waitForCloudRunOperation(ctx, c.jobs, operation)
}

var _ CloudRunJobsAPI = cloudRunJobsClient{}
