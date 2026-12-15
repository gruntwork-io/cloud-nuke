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
}

// includeProperties reports whether a list must ask for each resource's properties, which an option
// reads, at one more read per resource.
func (o driverOptions) includeProperties() bool { return o.timeProp != "" }

// nameOf is what the config's names_regex matches for one: the short name the driver reports, unless
// an option says otherwise.
func (o driverOptions) nameOf(one clouddriver.Resource) string {
	if o.relativeName {
		return one.NativeID
	}
	return one.Name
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
