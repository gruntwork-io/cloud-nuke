package gcp

import (
	"os"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

// A GCP driver type gets a generic resource type only when the driver lists and deletes it and none
// of cloud-nuke's own GCP types lists and deletes it already, through the driver or its own code.
func TestGenericGCPTypesAreTheDriverTypesNoOwnTypeCovers(t *testing.T) {
	clouddrivertest.Use(t, "gcp", nil)
	both := []string{"list", "get", "delete"}
	clouddrivertest.UseTypes(t, []clouddriver.Type{
		{Type: "compute.googleapis.com/Disk", Methods: both, ScopeKinds: []string{"zone"}, Taggable: true},
		{Type: "storage.googleapis.com/Bucket", Methods: both, ScopeKinds: []string{"global"}, Taggable: true},
		{Type: "pubsub.googleapis.com/Topic", Methods: both, ScopeKinds: []string{"global"}, Taggable: true},
		{Type: "run.googleapis.com/Service", Methods: both, ScopeKinds: []string{"region"}, Taggable: true},
		{Type: "pubsub.googleapis.com/Schema", Methods: []string{"list", "get"}, ScopeKinds: []string{"global"}, Taggable: true},
	})
	types, err := genericTypes("registry-test")
	require.NoError(t, err)
	require.Equal(t, []string{"GcpComputeDisk"}, clouddriver.ConfigKeys(types))
}

// With a driver, a type moved to it lists and deletes its driver type through it, so no generic type
// takes it though nativeDriverTypes no longer names it.
func TestAMovedGCPTypeListsAndDeletesThroughTheDriver(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("gcp"), "/bin/true")
	covers := map[string][]string{}
	for _, r := range getRegisteredResources() {
		if d, ok := r.(interface{ DriverTypes() []string }); ok {
			covers[r.ResourceName()] = d.DriverTypes()
		}
	}
	assert.Equal(t, []string{"run.googleapis.com/Service"}, covers["cloud-run-service"])
	assert.NotContains(t, nativeDriverTypes, "run.googleapis.com/Service")
	assert.Equal(t, []string{"compute.googleapis.com/Instance"}, covers["compute-instance"])
	assert.NotContains(t, nativeDriverTypes, "compute.googleapis.com/Instance")
	assert.Equal(t, []string{"cloudfunctions.googleapis.com/Function"}, covers["cloud-function"])
	assert.NotContains(t, nativeDriverTypes, "cloudfunctions.googleapis.com/Function")
	assert.Equal(t, []string{"storage.googleapis.com/Bucket"}, covers["gcs-bucket"])
	assert.NotContains(t, nativeDriverTypes, "storage.googleapis.com/Bucket")
	assert.Equal(t, []string{"artifactregistry.googleapis.com/Repository"}, covers["artifact-registry"])
	assert.NotContains(t, nativeDriverTypes, "artifactregistry.googleapis.com/Repository")
	assert.Equal(t, []string{"pubsub.googleapis.com/Topic"}, covers["gcp-pubsub-topic"])
	assert.NotContains(t, nativeDriverTypes, "pubsub.googleapis.com/Topic")
	assert.Equal(t, []string{"sqladmin.googleapis.com/Instance"}, covers["cloud-sql-instance"])
	assert.Empty(t, nativeDriverTypes, "every GCP type lists and deletes through the driver")
}

// --list-resource-types shows the generic types the driver gives the project beside cloud-nuke's own,
// and only cloud-nuke's own without a driver.
func TestListResourceTypesInAProjectHasItsGenericTypes(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("gcp"), "")
	own, err := ListResourceTypesIn("list-test")
	require.NoError(t, err)
	require.Equal(t, ListResourceTypes(), own)

	clouddrivertest.Use(t, "gcp", nil)
	clouddrivertest.UseTypes(t, []clouddriver.Type{
		{Type: "compute.googleapis.com/Disk", Methods: []string{"list", "delete"}, ScopeKinds: []string{"zone"}, Taggable: true},
	})
	withGeneric, err := ListResourceTypesIn("list-test")
	require.NoError(t, err)
	require.Contains(t, withGeneric, "gcp-compute-disk")
	require.Subset(t, withGeneric, own)
	require.Len(t, withGeneric, len(own)+1)
	require.IsNonDecreasing(t, withGeneric)
}
