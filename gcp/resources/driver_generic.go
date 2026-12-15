package resources

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
)

// NewGeneric is a resource type of its own for the GCP cloud driver's type t, named as t.Names says,
// which lists and deletes t's resources through the driver. Its config section's filters match the
// name, labels and creation time the driver reports, and it leaves out what the driver says cannot be
// deleted. --region keeps the resources in the locations it names.
func NewGeneric(t clouddriver.Type) GcpResource {
	name, key := t.Names()
	scope := LocationAppliedByLister
	if t.Global() {
		scope = LocationNone
	}
	return throughDriver(name, 0, func(c config.Config) config.ResourceType { return c.Section(key) }, scope, t.Type, driverOptions{})
}

// throughDriver is a resource type named name that lists and deletes driverType's resources through
// the GCP cloud driver, in batches of batch, with the config section configGetter reads. Its filters
// match what o says, and it leaves out what the driver says cannot be deleted. --region keeps the
// resources in the locations it names.
func throughDriver(name string, batch int, configGetter func(config.Config) config.ResourceType, scope LocationScope, driverType string, o driverOptions) *GcpResourceAdapter[*clouddriver.Client] {
	var known clouddriver.IDs
	var filter GcpConfig
	// depth is how deep each resource the list found lies along o.parentProp, by its name.
	var depth map[string]int
	nuke := known.Nuker(false, driverType)
	if o.parentProp != "" {
		nuke = inRounds(nuke, func(ident string) int { return depth[known.Listed(ident).Name] })
	}
	return NewGcpResourceWithLocationScope(&resource.Resource[*clouddriver.Client]{
		ResourceTypeName: name,
		BatchSize:        batch,
		InitClient: WrapGcpInitClient(func(r *resource.Resource[*clouddriver.Client], cfg GcpConfig) {
			r.Scope.ProjectID = cfg.ProjectID
			filter = cfg
			// Each attempt sets the outcome, so a later Init that succeeds clears an earlier failure.
			r.Client, r.InitializationError = clouddriver.Open(context.Background(), clouddriver.Path("gcp"), cfg.ProjectID)
		}),
		ConfigGetter: configGetter,
		Lister: func(ctx context.Context, d *clouddriver.Client, _ resource.Scope, cfg config.ResourceType) ([]*string, error) {
			found, unread, err := d.List(ctx, driverType, "all", o.includeProperties())
			if err != nil {
				return nil, err
			}
			// A scope the location filter leaves out holds nothing the run would take, so only one it
			// keeps fails the type. A location read from a property may be in any scope.
			for _, sc := range unread {
				if o.locationProp != "" || scopeMatchesLocationFilter(filter, sc.Scope) {
					return nil, fmt.Errorf("the cloud driver could not read %s in %s: %w", driverType, sc.Scope, sc.Error)
				}
			}
			depth = o.depths(found)
			var kept []clouddriver.Resource
			for _, one := range found {
				if !deletable(one) || !o.inLocation(filter, one) {
					continue
				}
				if slices.Contains(o.skipNamed, one.Name) {
					logging.Debugf("Skipping %s: its name is one the type leaves out", one.NativeID)
					continue
				}
				at := o.timeOf(one)
				if at == nil && o.firstSeen {
					if at, err = firstSeen(ctx, d, one); err != nil {
						logging.Warnf("Skipping %s: %v", one.NativeID, err)
						continue
					}
				}
				name := o.nameOf(one)
				if !cfg.ShouldInclude(config.ResourceValue{Name: &name, Time: at, Tags: one.Tags}) {
					continue
				}
				kept = append(kept, one)
			}
			o.warnLeftBehind(found, kept)
			// The deepest go first, so no batch holds a resource that one in a later batch names.
			slices.SortStableFunc(kept, func(a, b clouddriver.Resource) int { return depth[b.Name] - depth[a.Name] })
			keep := make([]*string, len(kept))
			for i, one := range kept {
				ident := o.identOf(one)
				known.Put(ident, one)
				keep[i] = &ident
			}
			return keep, nil
		},
		Nuker: nuke,
	}, scope)
}

// zoneName matches a zone, such as us-central1-a, as opposed to a region or a multi-region such as
// us, as the GCP driver tells them apart.
var zoneName = regexp.MustCompile(`^[a-z]+(-[a-z]+)+\d+-[a-z]$`)

// scopeMatchesLocationFilter reports whether a resource in the driver's scope survives the --region
// filter. A zone matches itself or its region, as a Compute Engine instance does; a region, a
// multi-region such as us, or global matches only itself, so --region us keeps nothing in us-central1.
func scopeMatchesLocationFilter(cfg GcpConfig, scope string) bool {
	if zoneName.MatchString(scope) {
		return zoneMatchesLocationFilter(cfg, scope)
	}
	return cfg.MatchesLocationFilter(scope)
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
