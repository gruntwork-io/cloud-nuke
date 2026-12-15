package resources

import (
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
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
}

// includeProperties reports whether a list must ask for each resource's properties, which an option
// reads, at one more read per resource.
func (o driverOptions) includeProperties() bool { return o.timeProp != "" || o.locationProp != "" }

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
