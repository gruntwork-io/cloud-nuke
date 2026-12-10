package gcp

import (
	"os"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

// A GCP driver type gets a generic resource type only when the driver lists and deletes it and none
// of cloud-nuke's own GCP types lists and deletes it already.
func TestGenericGCPTypesAreTheDriverTypesNoOwnTypeCovers(t *testing.T) {
	clouddrivertest.Use(t, "gcp", nil)
	both := []string{"list", "get", "delete"}
	clouddrivertest.UseTypes(t, []clouddriver.Type{
		{Type: "compute.googleapis.com/Disk", Methods: both, ScopeKinds: []string{"zone"}, Taggable: true},
		{Type: "storage.googleapis.com/Bucket", Methods: both, ScopeKinds: []string{"global"}, Taggable: true},
		{Type: "pubsub.googleapis.com/Topic", Methods: both, ScopeKinds: []string{"global"}, Taggable: true},
		{Type: "pubsub.googleapis.com/Schema", Methods: []string{"list", "get"}, ScopeKinds: []string{"global"}, Taggable: true},
	})
	types, err := genericTypes("registry-test")
	require.NoError(t, err)
	require.Equal(t, []string{"GcpComputeDisk"}, clouddriver.ConfigKeys(types))
}
