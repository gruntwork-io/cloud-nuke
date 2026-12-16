package resources

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
)

// DriverBackedOption changes how a driver-backed GCP resource type matches cloud-nuke's own code for it.
type DriverBackedOption func(*driverOptions)

type driverOptions struct {
	// relativeName has names_regex match a resource's relative name rather than its short name.
	relativeName bool
	// timeProp is the property whose time dates a resource, when it holds one.
	timeProp string
	// byName reports a resource by its short name rather than its relative name.
	byName bool
	// locationProp is the property whose location --region matches, rather than the driver's scope.
	locationProp string
	// skipNamed are the short names of the resources the type leaves out.
	skipNamed []string
	// firstSeen dates a resource the driver reports no creation time for by its first-seen label.
	firstSeen bool
	// parentProp is the property by which a resource names another of its type, which goes after it.
	parentProp string
	// noLabels has the config's filters see no labels, as for a type whose labels cloud-nuke's own code
	// never reads.
	noLabels bool
	// protection is the deletion protection the list warns of, when the type has one.
	protection *protection
}

// protection is a type's deletion protection: the property that is true when it is on, and the noun
// and product a warning names.
type protection struct {
	path, noun, product string
}

// includeProperties reports whether a list must ask for each resource's properties, which an option
// reads, at one more read per resource.
func (o driverOptions) includeProperties() bool {
	return o.timeProp != "" || o.locationProp != "" || o.parentProp != ""
}

// labelsOf is what the config's tag filters match for one: its labels, or nil, which the filters take
// for a resource without labels, under IgnoreLabels.
func (o driverOptions) labelsOf(one clouddriver.Resource) map[string]string {
	if o.noLabels {
		return nil
	}
	return one.Tags
}

// nameOf is what the config's names_regex matches for one: the short name the driver reports, unless
// an option says otherwise.
func (o driverOptions) nameOf(one clouddriver.Resource) string {
	if o.relativeName {
		return one.NativeID
	}
	return one.Name
}

// identOf is what the report shows for one: its relative name, or its short name with IdentifyByName.
func (o driverOptions) identOf(one clouddriver.Resource) string {
	if o.byName {
		return one.Name
	}
	return one.NativeID
}

// inLocation reports whether one survives the --region filter: by the location at o.locationProp in
// any case when it is set, else by the driver's scope.
func (o driverOptions) inLocation(filter GcpConfig, one clouddriver.Resource) bool {
	if o.locationProp == "" {
		return scopeMatchesLocationFilter(filter, one.Scope)
	}
	v, _ := one.Property(o.locationProp).(string)
	return filter.MatchesLocationFilter(v)
}

// timeOf is what the config's time filters match for one: the time at o.timeProp when it holds one,
// else the creation time the driver reports.
func (o driverOptions) timeOf(one clouddriver.Resource) *time.Time {
	if o.timeProp == "" {
		return one.CreatedAt
	}
	v, _ := one.Property(o.timeProp).(string)
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return &t
	}
	return one.CreatedAt
}

// NameFromRelativeName has the config's names_regex match each resource's relative name, such as
// projects/p/locations/l/functions/f, rather than its short name, as cloud-nuke's own code matches a
// Cloud Function.
func NameFromRelativeName() DriverBackedOption {
	return func(o *driverOptions) { o.relativeName = true }
}

// TimeFromProperty dates a resource by the RFC 3339 time at path in its properties when it holds one,
// else by its creation time, as cloud-nuke's own code dates a Cloud Function by its updateTime, which
// a first-generation function has where it has no createTime. The list then reads each resource once
// more for its properties.
func TimeFromProperty(path string) DriverBackedOption {
	return func(o *driverOptions) { o.timeProp = path }
}

// IdentifyByName has the report show each resource by its short name, as cloud-nuke's own code shows
// a Cloud Storage bucket. The delete still goes to the driver's ID.
func IdentifyByName() DriverBackedOption {
	return func(o *driverOptions) { o.byName = true }
}

// LocationFromProperty has --region match the location at path in each resource's properties, in any
// case, rather than the driver's scope, as cloud-nuke's own code matches a bucket's location, such as
// US-CENTRAL1, where the driver puts every bucket in global. Every scope then may hold a resource the
// run takes, whatever --region names, so each one the driver could not read is warned of. The list
// reads each resource once more.
func LocationFromProperty(path string) DriverBackedOption {
	return func(o *driverOptions) { o.locationProp = path }
}

// SkipNamed leaves out each resource whose short name is one of names, as cloud-nuke's own code leaves
// out the Artifact Registry repositories gcr.io serves images from.
func SkipNamed(names ...string) DriverBackedOption {
	return func(o *driverOptions) { o.skipNamed = append(o.skipNamed, names...) }
}

// FirstSeenAge dates a resource the driver reports no creation time for by its cloud-nuke-first-seen
// label, as cloud-nuke's own code dates a Pub/Sub topic. The first run that sees the resource stamps
// the label through the driver's update of its labels, and counts the resource as seen then.
// --exclude-first-seen turns the label off, which leaves the resource with no age.
func FirstSeenAge() DriverBackedOption {
	return func(o *driverOptions) { o.firstSeen = true }
}

// firstSeen is when a run first saw one, by its first-seen label, in seconds since 1970, the form
// cloud-nuke's own code writes, since a label value cannot hold an RFC 3339 time. A resource with no
// such label is stamped now through the driver. A label that will not parse, or a stamp that fails, is
// an error, so the run never takes a resource it cannot age for a new one.
func firstSeen(ctx context.Context, d *clouddriver.Client, one clouddriver.Resource) (*time.Time, error) {
	// A run that never set --exclude-first-seen, as a test may not, stamps as one that did not ask.
	if exclude, _ := util.GetBoolFromContext(ctx, util.ExcludeFirstSeenTagKey); exclude {
		return nil, nil
	}
	if v, ok := one.Tags[util.FirstSeenTagKey]; ok {
		secs, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("its first-seen label %q does not parse: %w", v, err)
		}
		t := time.Unix(secs, 0).UTC()
		return &t, nil
	}
	now := time.Now().UTC()
	stamp := map[string]any{"labels": map[string]string{util.FirstSeenTagKey: strconv.FormatInt(now.Unix(), 10)}}
	if err := d.Update(ctx, one, stamp); err != nil {
		return nil, fmt.Errorf("the cloud driver could not stamp its first-seen label: %w", err)
	}
	return &now, nil
}

// IgnoreLabels has the config's filters match no labels, cloud-nuke-excluded among them, as
// cloud-nuke's own code matches a Cloud Storage bucket or a Cloud Function: an exclusion label leaves
// nothing out, and an include tag rule takes nothing.
func IgnoreLabels() DriverBackedOption {
	return func(o *driverOptions) { o.noLabels = true }
}

// WarnProtected warns once, as cloud-nuke's own code does, of how many of the resources the run leaves
// out because the driver says they cannot be deleted have their deletion protection on: the boolean
// property at path, which product refuses to delete through. noun names the resources, as compute
// instances. A list that does not ask for properties reads only those resources once more.
func WarnProtected(path, noun, product string) DriverBackedOption {
	return func(o *driverOptions) { o.protection = &protection{path: path, noun: noun, product: product} }
}

// warnProtected warns of the resources of notDeletable whose deletion protection is on, as
// WarnProtected says, reading them again when the list left out their properties.
func (o driverOptions) warnProtected(ctx context.Context, d *clouddriver.Client, notDeletable []clouddriver.Resource) {
	p := o.protection
	// A resource the driver could not read was warned of already.
	notDeletable = slices.DeleteFunc(notDeletable, func(one clouddriver.Resource) bool { return one.ReadError != nil })
	if p == nil || len(notDeletable) == 0 {
		return
	}
	if !o.includeProperties() {
		read, err := withProperties(ctx, d, notDeletable)
		if err != nil {
			logging.Warnf("Leaving %d %s alone: the cloud driver says they cannot be deleted, and could not say why: %v", len(notDeletable), p.noun, err)
			return
		}
		notDeletable = read
	}
	protected := 0
	for _, one := range notDeletable {
		if on, _ := one.Property(p.path).(bool); on {
			protected++
		}
	}
	if protected > 0 {
		logging.Warnf("Leaving %d %s alone: they carry deletion protection, which %s refuses to delete through.", protected, p.noun, p.product)
	}
}

// withProperties reads ones again with their properties, at most 100 to a get, as the driver takes.
// One deleted since the list is left out.
func withProperties(ctx context.Context, d *clouddriver.Client, ones []clouddriver.Resource) ([]clouddriver.Resource, error) {
	var read []clouddriver.Resource
	for batch := range slices.Chunk(ones, 100) {
		ids := make([]string, len(batch))
		for i, one := range batch {
			ids[i] = one.ID
		}
		got, _, err := d.Get(ctx, ids, true)
		if err != nil {
			return nil, err
		}
		read = append(read, got...)
	}
	return read, nil
}

// DeleteDeepestFirst deletes the resources a run takes in rounds, one driver delete call each, the
// deepest first. A resource's depth is how many resources of its type it reaches through the property
// at path, which names another by its name, after any prefix that ends in ":". Cloud SQL refuses to
// delete an instance that still has a replica, and a replica names its primary in masterInstanceName,
// as project:name or name, so replicas go before their primary, as cloud-nuke's own code deletes them.
// The list reads each resource once more, and warns when the run leaves out one that names a resource
// it takes.
func DeleteDeepestFirst(path string) DriverBackedOption {
	return func(o *driverOptions) { o.parentProp = path }
}

// parentOf is the name of the resource one names at o.parentProp, or "" when it names none.
func (o driverOptions) parentOf(one clouddriver.Resource) string {
	v, _ := one.Property(o.parentProp).(string)
	return v[strings.LastIndex(v, ":")+1:]
}

// depths is how many resources each of found, by name, reaches through o.parentProp. It counts every
// resource the driver listed, so one the run leaves out still lies between two it takes.
func (o driverOptions) depths(found []clouddriver.Resource) map[string]int {
	if o.parentProp == "" {
		return nil
	}
	parent := map[string]string{}
	for _, one := range found {
		if p := o.parentOf(one); p != "" {
			parent[one.Name] = p
		}
	}
	depth := map[string]int{}
	for name := range parent {
		// A cycle, which the cloud never reports, stops once it has walked every link.
		for p := parent[name]; p != "" && depth[name] < len(parent); p = parent[p] {
			depth[name]++
		}
	}
	return depth
}

// warnLeftBehind warns of each resource of found that names one of kept at o.parentProp and is not
// itself kept, since its parent's delete may then fail.
func (o driverOptions) warnLeftBehind(found, kept []clouddriver.Resource) {
	if o.parentProp == "" {
		return
	}
	taken := map[string]bool{}
	for _, one := range kept {
		taken[one.Name] = true
	}
	for _, one := range found {
		if p := o.parentOf(one); taken[p] && !taken[one.Name] {
			logging.Warnf("%s may fail to delete: %s, which this run leaves alone, names it in %s", p, one.NativeID, o.parentProp)
		}
	}
}

// deepestFirst has nuke delete identifiers in rounds by the depth each has, the deepest first, one call
// each, so a replica is gone before its primary's delete starts.
func deepestFirst(nuke resource.NukerFunc[*clouddriver.Client], depth func(ident string) int) resource.NukerFunc[*clouddriver.Client] {
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, typ string, identifiers []*string) []resource.NukeResult {
		rounds := map[int][]*string{}
		for _, ident := range identifiers {
			n := depth(*ident)
			rounds[n] = append(rounds[n], ident)
		}
		var results []resource.NukeResult
		for _, n := range slices.Backward(slices.Sorted(maps.Keys(rounds))) {
			results = append(results, nuke(ctx, d, scope, typ, rounds[n])...)
		}
		return results
	}
}

// DriverBacked returns r, or, when CLOUD_NUKE_DRIVER_GCP names a cloud driver, a resource of r's
// name, batch size and config section that lists and deletes driverType through the driver, in the
// project Init names. The report shows each resource by its relative name, such as
// projects/p/locations/l/services/s, and the config's filters match the short name, creation time and
// labels the driver reports, unless an option says otherwise. --region keeps the resources in the
// locations it names, and a type with no location still refuses it. A resource the driver could not
// read, or says cannot be deleted, is left out, and a location it could not read is left with a
// warning, as judgeScopes says.
func DriverBacked(r GcpResource, driverType string, opts ...DriverBackedOption) GcpResource {
	if clouddriver.Path("gcp") == "" {
		return r
	}
	var o driverOptions
	for _, opt := range opts {
		opt(&o)
	}
	scope := LocationAppliedByLister
	if r.LocationScope() == LocationNone {
		scope = LocationNone
	}
	var known clouddriver.IDs
	var filter GcpConfig
	// depth is how deep each resource the list found lies along o.parentProp, by its name.
	var depth map[string]int
	nuke := known.NukerWith(func(string) clouddriver.DeleteOptions { return clouddriver.DeleteOptions{} }, driverType)
	if o.parentProp != "" {
		nuke = deepestFirst(nuke, func(ident string) int { return depth[known.Listed(ident).Name] })
	}
	return NewGcpResourceWithLocationScope(&resource.Resource[*clouddriver.Client]{
		ResourceTypeName: r.ResourceName(),
		// The driver takes at most 100 IDs in one delete and refuses a larger call whole.
		BatchSize: min(r.MaxBatchSize(), 100),
		InitClient: WrapGcpInitClient(func(res *resource.Resource[*clouddriver.Client], cfg GcpConfig) {
			res.Scope.ProjectID = cfg.ProjectID
			filter = cfg
			// Each attempt sets the outcome, so a later Init that succeeds clears an earlier failure.
			res.Client, res.InitializationError = clouddriver.Open(context.Background(), clouddriver.Path("gcp"), cfg.ProjectID)
		}),
		ConfigGetter: r.GetAndSetResourceConfig,
		Lister: func(ctx context.Context, d *clouddriver.Client, _ resource.Scope, cfg config.ResourceType) ([]*string, error) {
			found, scopes, err := d.List(ctx, driverType, "all", o.includeProperties())
			if err != nil {
				return nil, err
			}
			if err = judgeScopes(driverType, scopes, o.keepsScope(filter)); err != nil {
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
