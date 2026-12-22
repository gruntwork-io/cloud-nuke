package resources

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

// ComputeDisksAPI is the part of the Compute Engine API this resource uses.
// The SDK answers a list with a paged aggregate across zones and regions and
// deletes with long-running operations, so both live in the adapter at the
// bottom of this file while filtering and routing decisions stay testable.
type ComputeDisksAPI interface {
	// ListDisks returns every zonal and regional persistent disk in the
	// project from the one aggregated call the API offers.
	ListDisks(ctx context.Context, projectID string) ([]ComputeDisk, error)

	// DeleteZonalDisk deletes one zonal persistent disk and waits for the
	// operation to finish. Deleting one that is already gone is not an error.
	DeleteZonalDisk(ctx context.Context, projectID, zone, name string) error

	// DeleteRegionalDisk deletes one regional persistent disk and waits for
	// the operation to finish. Deleting one that is already gone is not an error.
	DeleteRegionalDisk(ctx context.Context, projectID, region, name string) error
}

// ComputeDisk is what this resource needs about one persistent disk.
type ComputeDisk struct {
	Name string

	// Zone is where a zonal disk lives, such as us-central1-a. Empty for a
	// regional disk.
	Zone string

	// Region is where a regional disk lives, such as us-central1. Empty for a
	// zonal disk.
	Region string

	Created time.Time
	Labels  map[string]string

	// InUse is true when at least one VM currently attaches this disk, which
	// causes Compute Engine to refuse deletion until detached.
	InUse bool
}

// NewComputeDisks creates the Compute Engine persistent disk resource.
func NewComputeDisks() GcpResource {
	gcpCfg := &GcpConfig{}

	// Persistent disks can live in a zone or a region, and a zone is not what
	// --region names, so this lister applies the location filter itself.
	return NewGcpResourceWithLocationScope(&resource.Resource[ComputeDisksAPI]{
		ResourceTypeName: "compute-disk",
		BatchSize:        DefaultBatchSize,
		InitClient: WrapGcpInitClient(func(r *resource.Resource[ComputeDisksAPI], cfg GcpConfig) {
			*gcpCfg = cfg
			r.Scope.ProjectID = cfg.ProjectID

			service, err := compute.NewService(context.Background())
			if err != nil {
				r.InitializationError = fmt.Errorf("failed to create Compute Engine client: %w", err)
				return
			}
			r.Client = computeDisksClient{service: service, cfg: cfg}
		}),
		ConfigGetter: func(c config.Config) config.ResourceType {
			return c.GcpComputeDisk
		},
		Lister: func(ctx context.Context, client ComputeDisksAPI, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
			return listComputeDisks(ctx, client, scope, cfg, *gcpCfg)
		},
		Nuker: resource.SequentialDeleter(deleteComputeDisk),
	}, LocationAppliedByLister)
}

// listComputeDisks returns the persistent disks in the project that match the
// config filters and location filter while skipping disks currently attached to
// a VM.
func listComputeDisks(ctx context.Context, client ComputeDisksAPI, scope resource.Scope, cfg config.ResourceType, gcpCfg GcpConfig) ([]*string, error) {
	disks, err := client.ListDisks(ctx, scope.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("error listing compute disks: %w", err)
	}

	inUse := 0

	var result []*string
	for _, disk := range disks {
		if !diskMatchesLocationFilter(gcpCfg, disk) {
			continue
		}

		// Compute Engine refuses to delete a disk attached to an instance, so
		// skip in-use disks with one summary warning rather than failing per disk.
		if disk.InUse {
			logging.Debugf("Skipping compute disk %s: it is attached to an instance", disk.Name)
			inUse++
			continue
		}

		name := disk.Name
		created := disk.Created

		value := config.ResourceValue{Name: &name, Tags: disk.Labels}
		if !created.IsZero() {
			value.Time = &created
		}

		if cfg.ShouldInclude(value) {
			identifier, idErr := diskIdentifier(scope.ProjectID, disk)
			if idErr != nil {
				return nil, idErr
			}
			result = append(result, &identifier)
		}
	}

	if inUse > 0 {
		logging.Warnf("Leaving %d compute disks alone: they are attached to an instance, which Compute Engine refuses to delete while in use.", inUse)
	}

	return result, nil
}

// diskMatchesLocationFilter reports whether a zonal or regional disk survives
// the --region and --exclude-region filters.
func diskMatchesLocationFilter(cfg GcpConfig, disk ComputeDisk) bool {
	if disk.Zone != "" {
		return zoneMatchesLocationFilter(cfg, disk.Zone)
	}
	if disk.Region != "" {
		return cfg.MatchesLocationFilter(disk.Region)
	}
	return !cfg.HasLocationFilter()
}

// diskIdentifier returns the full zonal or regional resource path for a disk.
func diskIdentifier(projectID string, disk ComputeDisk) (string, error) {
	if disk.Zone != "" {
		return zonalDiskIdentifier(projectID, disk.Zone, disk.Name), nil
	}
	if disk.Region != "" {
		return regionalDiskIdentifier(projectID, disk.Region, disk.Name), nil
	}
	return "", fmt.Errorf("compute disk %q has neither zone nor region", disk.Name)
}

func zonalDiskIdentifier(projectID, zone, name string) string {
	return fmt.Sprintf("projects/%s/zones/%s/disks/%s", projectID, zone, name)
}

func regionalDiskIdentifier(projectID, region, name string) string {
	return fmt.Sprintf("projects/%s/regions/%s/disks/%s", projectID, region, name)
}

// deleteComputeDisk deletes one zonal or regional disk identified by its full path.
func deleteComputeDisk(ctx context.Context, client ComputeDisksAPI, identifier *string) error {
	projectID, scopeType, location, name, err := parseDiskIdentifier(*identifier)
	if err != nil {
		return err
	}

	var deleteErr error
	switch scopeType {
	case "zones":
		deleteErr = client.DeleteZonalDisk(ctx, projectID, location, name)
	case "regions":
		deleteErr = client.DeleteRegionalDisk(ctx, projectID, location, name)
	default:
		return fmt.Errorf("unexpected compute disk scope %q in %q", scopeType, *identifier)
	}
	if deleteErr != nil {
		return fmt.Errorf("error deleting compute disk %s: %w", *identifier, deleteErr)
	}

	logging.Debugf("Deleted compute disk: %s", *identifier)
	return nil
}

// parseDiskIdentifier extracts the project, scope kind ("zones" or "regions"),
// zone or region name, and disk name from a full compute disk resource path.
func parseDiskIdentifier(identifier string) (projectID, scopeType, location, name string, err error) {
	parts := strings.Split(identifier, "/")
	if len(parts) != 6 || parts[0] != "projects" || (parts[2] != "zones" && parts[2] != "regions") || parts[4] != "disks" ||
		parts[1] == "" || parts[3] == "" || parts[5] == "" {
		return "", "", "", "", fmt.Errorf("%q is not a compute disk path of the form projects/<project>/{zones|regions}/<location>/disks/<name>", identifier)
	}
	return parts[1], parts[2], parts[3], parts[5], nil
}

// parseDiskScope parses a Compute Engine AggregatedList scope key of the form
// "zones/<zone>" or "regions/<region>", requiring a single non-empty location
// segment.
func parseDiskScope(scope string) (scopeType, location string, ok bool) {
	scopeType, location, found := strings.Cut(scope, "/")
	if !found || (scopeType != "zones" && scopeType != "regions") {
		return "", "", false
	}
	if location == "" || strings.ContainsAny(location, "/ \t\r\n") {
		return "", "", false
	}
	return scopeType, location, true
}

// scopeMatchesLocationFilter reports whether a Compute Engine AggregatedList
// scope key ("zones/<zone>" or "regions/<region>") falls within the requested
// location filter. Malformed or unknown scope keys fail closed (return true)
// so unreachable entries and scoped warnings are never silently dropped.
func scopeMatchesLocationFilter(cfg GcpConfig, scope string) bool {
	if !cfg.HasLocationFilter() {
		return true
	}
	scopeType, location, ok := parseDiskScope(scope)
	if !ok {
		return true
	}
	if scopeType == "zones" {
		return zoneMatchesLocationFilter(cfg, location)
	}
	return cfg.MatchesLocationFilter(location)
}

// incompleteDiskList rejects AggregatedList pages that report unreachable
// scopes or incomplete-list warnings within the requested location filter so a
// partial API failure never reads as an empty project, while unrelated scope
// outages do not block a --region-scoped run.
func incompleteDiskList(page *compute.DiskAggregatedList, cfg GcpConfig) error {
	if page == nil {
		return nil
	}

	if len(page.Unreachables) > 0 {
		var unreachable []string
		for _, scope := range page.Unreachables {
			if scopeMatchesLocationFilter(cfg, scope) {
				unreachable = append(unreachable, scope)
			} else {
				logging.Debugf("Ignoring unreachable compute disk scope %s outside location filter", scope)
			}
		}
		if len(unreachable) > 0 {
			sort.Strings(unreachable)
			return fmt.Errorf("incomplete list of compute disks, unreachable scopes: %s", strings.Join(unreachable, ", "))
		}
	}

	if page.Warning != nil && isIncompleteDiskWarning(page.Warning.Code) {
		return fmt.Errorf("incomplete list of compute disks, %s: %s", page.Warning.Code, page.Warning.Message)
	}

	scopes := make([]string, 0, len(page.Items))
	for scope := range page.Items {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)

	for _, scope := range scopes {
		scoped := page.Items[scope]
		if scoped.Warning != nil && isIncompleteDiskWarning(scoped.Warning.Code) {
			if !scopeMatchesLocationFilter(cfg, scope) {
				logging.Debugf("Ignoring compute disk warning %s for %s outside location filter", scoped.Warning.Code, scope)
				continue
			}
			return fmt.Errorf("incomplete list of compute disks, %s for %s: %s", scoped.Warning.Code, scope, scoped.Warning.Message)
		}
	}

	return nil
}

func isIncompleteDiskWarning(code string) bool {
	switch code {
	case "UNREACHABLE", "PARTIAL_SUCCESS", "LIST_OVERHEAD_QUOTA_EXCEED", "REGION_UNREACHABLE", "MAX_RESULTS_EXCEEDS_LIMIT":
		return true
	default:
		return false
	}
}

// computeDisksClient drives the Compute Engine SDK for aggregated disk listing
// and zonal or regional long-running deletion.
type computeDisksClient struct {
	service *compute.Service
	cfg     GcpConfig
}

func (c computeDisksClient) ListDisks(ctx context.Context, projectID string) ([]ComputeDisk, error) {
	var found []ComputeDisk

	err := c.service.Disks.AggregatedList(projectID).Pages(ctx, func(page *compute.DiskAggregatedList) error {
		if warnErr := incompleteDiskList(page, c.cfg); warnErr != nil {
			return warnErr
		}

		scopes := make([]string, 0, len(page.Items))
		for scope := range page.Items {
			scopes = append(scopes, scope)
		}
		sort.Strings(scopes)

		for _, scope := range scopes {
			var zone, region string
			switch {
			case strings.HasPrefix(scope, "zones/"):
				zone = strings.TrimPrefix(scope, "zones/")
			case strings.HasPrefix(scope, "regions/"):
				region = strings.TrimPrefix(scope, "regions/")
			default:
				continue
			}

			scoped := page.Items[scope]
			for _, disk := range scoped.Disks {
				if disk == nil {
					continue
				}

				created, parseErr := time.Parse(time.RFC3339, disk.CreationTimestamp)
				if parseErr != nil {
					// A disk whose age cannot be read is still kept for unfiltered
					// runs; the config layer skips it when a time filter is active.
					logging.Debugf("Could not read the creation time of compute disk %s: %v", disk.Name, parseErr)
					created = time.Time{}
				}

				found = append(found, ComputeDisk{
					Name:    disk.Name,
					Zone:    zone,
					Region:  region,
					Created: created,
					Labels:  disk.Labels,
					InUse:   len(disk.Users) > 0,
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return found, nil
}

func (c computeDisksClient) DeleteZonalDisk(ctx context.Context, projectID, zone, name string) error {
	operation, err := c.service.Disks.Delete(projectID, zone, name).Context(ctx).Do()
	if err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == 404 {
			return nil
		}
		return err
	}

	return waitForComputeOperation(ctx, operation, func(waitCtx context.Context, opName string) (*compute.Operation, error) {
		return c.service.ZoneOperations.Wait(projectID, zone, opName).Context(waitCtx).Do()
	})
}

func (c computeDisksClient) DeleteRegionalDisk(ctx context.Context, projectID, region, name string) error {
	operation, err := c.service.RegionDisks.Delete(projectID, region, name).Context(ctx).Do()
	if err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == 404 {
			return nil
		}
		return err
	}

	return waitForComputeOperation(ctx, operation, func(waitCtx context.Context, opName string) (*compute.Operation, error) {
		return c.service.RegionOperations.Wait(projectID, region, opName).Context(waitCtx).Do()
	})
}

// waitForComputeOperation polls one Compute Engine zone or region operation
// until it finishes or the context is canceled.
func waitForComputeOperation(
	ctx context.Context,
	operation *compute.Operation,
	wait func(context.Context, string) (*compute.Operation, error),
) error {
	if operation == nil {
		return nil
	}

	for {
		if operation.Status == "DONE" {
			if operation.Error != nil && len(operation.Error.Errors) > 0 {
				return fmt.Errorf("%s: %s", operation.Error.Errors[0].Code, operation.Error.Errors[0].Message)
			}
			return nil
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		answer, waitErr := wait(ctx, operation.Name)
		if waitErr != nil {
			return fmt.Errorf("waiting for the delete to finish: %w", waitErr)
		}
		operation = answer
	}
}

var _ ComputeDisksAPI = computeDisksClient{}
