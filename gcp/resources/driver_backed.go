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
}

// includeProperties reports whether a list must ask for each resource's properties, which an option
// reads, at one more read per resource.
func (o driverOptions) includeProperties() bool {
	return o.timeProp != "" || o.locationProp != "" || o.parentProp != ""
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
// US-CENTRAL1, where the driver puts every bucket in global. A scope the driver could not read then
// fails the type whatever --region names. The list reads each resource once more.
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

// inRounds has nuke delete identifiers in rounds by the depth each has, the deepest first, one call
// each, so a replica is gone before its primary's delete starts.
func inRounds(nuke resource.NukerFunc[*clouddriver.Client], depth func(ident string) int) resource.NukerFunc[*clouddriver.Client] {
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
// read, or says cannot be deleted, is left out.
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
	// The driver takes at most 100 IDs in one delete and refuses a larger call whole.
	batch := min(r.MaxBatchSize(), 100)
	return &driverResource{
		GcpResourceAdapter: throughDriver(r.ResourceName(), batch, r.GetAndSetResourceConfig, scope, driverType, o),
		covers:             []string{driverType},
	}
}

// driverResource is a resource type DriverBacked made, with the driver types it lists and deletes.
type driverResource struct {
	*GcpResourceAdapter[*clouddriver.Client]
	covers []string
}

// DriverTypes are the driver types the resource type lists and deletes, which no generic resource
// type takes as well.
func (d *driverResource) DriverTypes() []string { return d.covers }
