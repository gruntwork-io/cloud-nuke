package resources

import (
	"context"
	"fmt"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
)

// NewGeneric is a resource type of its own for the GCP cloud driver's type t, named as t.Names says,
// which lists and deletes t's resources through the driver. Its config section's filters match the
// name, labels and creation time the driver reports, and it leaves out what the driver says cannot be
// deleted. --region keeps the resources in the regions and zones it names.
func NewGeneric(t clouddriver.Type) GcpResource {
	name, key := t.Names()
	var known clouddriver.IDs
	var filter GcpConfig
	scope := LocationAppliedByLister
	if t.Global() {
		scope = LocationNone
	}
	return NewGcpResourceWithLocationScope(&resource.Resource[*clouddriver.Client]{
		ResourceTypeName: name,
		InitClient: WrapGcpInitClient(func(r *resource.Resource[*clouddriver.Client], cfg GcpConfig) {
			r.Scope.ProjectID = cfg.ProjectID
			filter = cfg
			client, err := clouddriver.Open(context.Background(), clouddriver.Path("gcp"), cfg.ProjectID)
			if err != nil {
				r.InitializationError = err
				return
			}
			r.Client = client
		}),
		ConfigGetter: func(c config.Config) config.ResourceType { return c.Section(key) },
		Lister: func(ctx context.Context, d *clouddriver.Client, _ resource.Scope, cfg config.ResourceType) ([]*string, error) {
			found, unread, err := d.List(ctx, t.Type, "all", false)
			if err != nil {
				return nil, err
			}
			// A scope the location filter leaves out holds nothing the run would take, so only one it
			// keeps fails the type.
			for _, sc := range unread {
				if zoneMatchesLocationFilter(filter, sc.Scope) {
					return nil, fmt.Errorf("the cloud driver could not read %s in %s: %w", t.Type, sc.Scope, sc.Error)
				}
			}
			var keep []*string
			for _, one := range found {
				if !deletable(one) || !zoneMatchesLocationFilter(filter, one.Scope) {
					continue
				}
				if !cfg.ShouldInclude(config.ResourceValue{Name: &one.Name, Time: one.CreatedAt, Tags: one.Tags}) {
					continue
				}
				known.Put(one.NativeID, one)
				keep = append(keep, &one.NativeID)
			}
			return keep, nil
		},
		Nuker: known.Nuker(false, t.Type),
	}, scope)
}

// deletable reports whether the driver says one can be deleted, logging why not when it cannot.
func deletable(one clouddriver.Resource) bool {
	switch {
	case one.ReadError != nil:
		logging.Warnf("Skipping %s: the cloud driver could not read it: %v", one.NativeID, one.ReadError)
	case !one.Deletable:
		logging.Debugf("Skipping %s: %s", one.NativeID, one.NotDeletableReason)
	default:
		return true
	}
	return false
}
