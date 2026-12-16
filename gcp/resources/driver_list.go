package resources

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
)

// throughDriver is a resource type named name that lists and deletes driverType's resources through
// the GCP cloud driver, in batches of batch, with the config section configGetter reads. Its filters
// match what o says, and it leaves out what the driver says cannot be deleted. --region keeps the
// resources in the locations it names. A location the driver could not read is left with a warning,
// as judgeScopes says.
func throughDriver(name string, batch int, configGetter func(config.Config) config.ResourceType, scope LocationScope, driverType string, o driverOptions) GcpResource {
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
			found, scopes, err := d.ListEveryScope(ctx, driverType, "all", o.includeProperties())
			if err != nil {
				return nil, err
			}
			regionsShown := func() bool { return showsRegions(ctx, d) }
			if err = judgeScopes(driverType, scopes, o.keepsScope(filter, livesInZones(ctx, d, driverType)), regionsShown); err != nil {
				return nil, err
			}
			depth = o.depths(found)
			var kept, notDeletable []clouddriver.Resource
			for _, one := range found {
				if !o.inLocation(filter, one) {
					continue
				}
				if !deletable(one) {
					notDeletable = append(notDeletable, one)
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
				if !cfg.ShouldInclude(config.ResourceValue{Name: &name, Time: at, Tags: o.labelsOf(one)}) {
					continue
				}
				kept = append(kept, one)
			}
			o.warnProtected(ctx, d, notDeletable)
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

// otherScope is the scope a list names for every location of the type it names no scope for: each
// location Google may serve a type whose API publishes no list of its locations, or, with the Compute
// Engine API off, each region and zone the driver could not learn.
const otherScope = "other"

// keepsScope reports whether a scope a list reports may hold a resource the run takes: one --region
// keeps, or any when the location is read from a property, since such a resource may be in any scope.
// The scope other may hold any location, the ones --region names among them, so every run keeps it. A
// zone holds none of a type that never lives in one, whatever the driver says of it.
func (o driverOptions) keepsScope(filter GcpConfig, zonal bool) func(scope string) bool {
	return func(scope string) bool {
		switch {
		case scope == otherScope:
			return true
		case !zonal && zoneName.MatchString(scope):
			return false
		}
		return o.locationProp != "" || scopeMatchesLocationFilter(filter, scope)
	}
}

// showsRegions reports whether the project's scopes, as the driver lists them, hold the regions and
// zones Compute Engine lists, which they lack when the Compute Engine API is off. It is false when the
// driver cannot say.
func showsRegions(ctx context.Context, d *clouddriver.Client) bool {
	scopes, err := d.Scopes(ctx)
	if err != nil {
		logging.Debugf("[cloud driver] %v", err)
		return false
	}
	return slices.ContainsFunc(scopes, func(sc clouddriver.Scope) bool { return sc.Scope != "global" })
}

// livesInZones reports whether the driver says driverType's resources may live in a zone, or true when
// it cannot tell.
func livesInZones(ctx context.Context, d *clouddriver.Client, driverType string) bool {
	types, err := d.Types(ctx)
	if err != nil {
		return true
	}
	for _, t := range types {
		if t.Type == driverType {
			return slices.Contains(t.ScopeKinds, "zone")
		}
	}
	return true
}

// APIDisabledError is a list that found the Google API serving a type off in the project wherever the
// run looked, as cloud-nuke's own code finds it when its first call fails with SERVICE_DISABLED. The
// run passes over it unless the user named the type.
type APIDisabledError struct {
	DriverType string
}

func (e APIDisabledError) Error() string {
	return fmt.Sprintf("the Google API that serves %s is off in this project", e.DriverType)
}

// judgeScopes says how a list of typ went in the scopes keeps holds, as cloud-nuke's own code for Cloud
// Run services and Artifact Registry repositories says it of their locations. A scope the driver could
// not read is left with a warning, and fails the type only when the driver read none. A type the
// driver read in no scope and found its API off in, the scope other among them, is an
// APIDisabledError. A disabled scope that may hold resources is warned of; one where Google does not
// offer the type is not, nor any scope keeps leaves out. The scope other, where the driver names no
// location, is warned of once when regionsShown finds the project's scopes lack Compute Engine's
// regions, since resources may then be anywhere the list did not name; with them, it stands only for
// locations Google may serve beyond them, and is not.
func judgeScopes(typ string, scopes []clouddriver.Scope, keeps func(scope string) bool, regionsShown func() bool) error {
	read := 0
	var unread []clouddriver.Scope
	hidden := map[string][]string{}
	// unnamed says the scope other may hold resources the driver names no location for.
	unnamed := false
	named := 0
	for _, sc := range scopes {
		if sc.Scope != otherScope {
			named++
		}
		if !keeps(sc.Scope) {
			if sc.Status != "ok" {
				logging.Debugf("[cloud driver] did not list %s in %s, which this run leaves out (%s %s)", typ, sc.Scope, sc.Status, sc.Reason)
			}
			continue
		}
		switch {
		case sc.Status == "ok":
			read++
		case sc.Unread():
			logging.Debugf("[cloud driver] could not list %s in %s: %v", typ, sc.Scope, scopeError(sc))
			unread = append(unread, sc)
		case sc.Reason == "notOffered", sc.Scope == otherScope && sc.Reason == "locationNotListed" && regionsShown():
			logging.Debugf("[cloud driver] did not list %s in %s (%s)", typ, sc.Scope, sc.Reason)
		case sc.Scope == otherScope && sc.Reason == "locationNotListed":
			unnamed = true
		default:
			hidden[sc.Reason] = append(hidden[sc.Reason], placeOf(sc.Scope))
		}
	}
	if read == 0 && len(unread) > 0 {
		last := unread[len(unread)-1]
		return fmt.Errorf("the cloud driver could not read %s in any of the %d locations this run asks for, the last failure in %s: %w", typ, len(unread), last.Scope, scopeError(last))
	}
	if read == 0 && len(hidden["apiDisabled"]) > 0 {
		return APIDisabledError{DriverType: typ}
	}
	if len(unread) > 0 {
		where := make([]string, len(unread))
		for i, sc := range unread {
			where[i] = sc.Scope
		}
		logging.Warnf("[cloud driver] could not list %s in %d of %d locations (%s), so any there are left alone", typ, len(unread), read+len(unread), strings.Join(where, ", "))
	}
	for _, reason := range slices.Sorted(maps.Keys(hidden)) {
		logging.Warnf("[cloud driver] could not list %s in %s (%s); any there are left alone", typ, strings.Join(hidden[reason], ", "), reason)
	}
	if unnamed {
		where := fmt.Sprintf("the %d locations", named)
		if named == 1 {
			where = "the 1 location"
		}
		logging.Warnf("[cloud driver] listed %s only in %s the driver names, as the project shows no Compute Engine regions; any in other locations are left alone (locationNotListed)", typ, where)
	}
	return nil
}

// placeOf names scope for a person: the scope other as the locations it stands for.
func placeOf(scope string) string {
	if scope == otherScope {
		return "other locations"
	}
	return scope
}

// scopeError is why the driver could not read sc, which a status the client does not know may not say.
func scopeError(sc clouddriver.Scope) error {
	if sc.Error == nil {
		return fmt.Errorf("its status is %s", sc.Status)
	}
	return sc.Error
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
