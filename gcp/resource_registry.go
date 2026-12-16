package gcp

import (
	"context"
	"maps"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/gcp/resources"
)

// getRegisteredResources returns every GCP resource type, in the order they
// must be deleted. There is no global and regional split: a GCP project is
// scanned in one pass and a location is a filter each lister applies.
func getRegisteredResources() []GcpResource {
	return []GcpResource{
		// A virtual machine holds the disks and the network interfaces a later
		// resource type deletes, so it goes first.
		resources.DriverBacked(resources.NewComputeInstances(), "compute.googleapis.com/Instance", resources.WarnProtected("deletionProtection", "compute instances", "Compute Engine")),
		resources.DriverBacked(resources.NewGCSBuckets(), "storage.googleapis.com/Bucket", resources.IdentifyByName(), resources.LocationFromProperty("location"), resources.IgnoreLabels()),
		resources.DriverBacked(resources.NewCloudFunctions(), "cloudfunctions.googleapis.com/Function", resources.NameFromRelativeName(), resources.TimeFromProperty("updateTime"), resources.IgnoreLabels()),
		resources.DriverBacked(resources.NewArtifactRegistryRepositories(), "artifactregistry.googleapis.com/Repository", resources.SkipNamed("gcr.io", "us.gcr.io", "eu.gcr.io", "asia.gcr.io")),
		resources.DriverBacked(resources.NewPubSubTopics(), "pubsub.googleapis.com/Topic", resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewCloudSQLInstances(), "sqladmin.googleapis.com/Instance", resources.IdentifyByName(), resources.LocationFromProperty("region"), resources.DeleteDeepestFirst("masterInstanceName"),
			resources.WarnProtected("settings.deletionProtectionEnabled", "Cloud SQL instances", "Cloud SQL")),
		resources.DriverBacked(resources.NewCloudRunServices(), "run.googleapis.com/Service"),
	}
}

// nativeDriverTypes are the GCP cloud driver's types that cloud-nuke's own code, not the driver, lists
// and deletes for one of the types above, which no generic resource type takes as well.
var nativeDriverTypes = map[string]bool{}

// genericResources returns a generic resource type, initialized with cfg, for each generic driver
// type of cfg's project. They come after the types above, since no order is known for them: a
// delete that fails on what still depends on it succeeds on a later run.
func genericResources(cfg resources.GcpConfig) ([]GcpResource, error) {
	types, err := genericTypes(cfg.ProjectID)
	if err != nil {
		return nil, err
	}
	out := make([]GcpResource, len(types))
	for i, t := range types {
		out[i] = resources.NewGeneric(t)
		out[i].Init(cfg)
	}
	return out, nil
}

// driverDiscoveryTimeout is how long a run waits for the driver to start and describe its types, so
// a driver that never answers fails the run rather than hang it.
const driverDiscoveryTimeout = 2 * time.Minute

// genericTypes are the GCP driver's types that get a resource type of their own in project: each it
// lists and deletes, whose resources carry labels, that none of cloud-nuke's own types covers. It is
// none without a driver.
func genericTypes(projectID string) ([]clouddriver.Type, error) {
	path := clouddriver.Path("gcp")
	if path == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), driverDiscoveryTimeout)
	defer cancel()
	d, err := clouddriver.Open(ctx, path, projectID)
	if err != nil {
		return nil, err
	}
	types, err := d.Types(ctx)
	if err != nil {
		return nil, err
	}
	return generic(types), nil
}

// generic picks, of the driver's types, the ones that get a resource type of their own: none that
// one of the types above lists and deletes, through the driver or through cloud-nuke's own code.
func generic(types []clouddriver.Type) []clouddriver.Type {
	covered := maps.Clone(nativeDriverTypes)
	names := map[string]bool{}
	for _, r := range getRegisteredResources() {
		names[r.ResourceName()] = true
		if d, ok := r.(interface{ DriverTypes() []string }); ok {
			for _, t := range d.DriverTypes() {
				covered[t] = true
			}
		}
	}
	taken := func(name, key string) bool { return names[name] || config.IsField(key) }
	return clouddriver.Generic(types, covered, taken)
}

// GetAllRegisteredResources returns pointers to all registered GCP resources
// without initializing them.
func GetAllRegisteredResources() []*GcpResource {
	all := getRegisteredResources()
	result := make([]*GcpResource, len(all))
	for i := range all {
		result[i] = &all[i]
	}
	return result
}

// GetAndInitRegisteredResources returns initialized GCP resources for a project.
func GetAndInitRegisteredResources(cfg resources.GcpConfig) []*GcpResource {
	raw := getRegisteredResources()

	result := make([]*GcpResource, len(raw))
	for i := range raw {
		raw[i].Init(cfg)
		result[i] = &raw[i]
	}
	return result
}
