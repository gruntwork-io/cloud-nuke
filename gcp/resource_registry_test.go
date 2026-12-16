package gcp

import (
	"os"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/gcp/resources"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

// With a driver, every GCP type lists and deletes through it, under the name it has without one.
func TestEveryGCPTypeListsAndDeletesThroughTheDriver(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("gcp"), "")
	var own []string
	for _, r := range getRegisteredResources() {
		own = append(own, r.ResourceName())
	}

	t.Setenv(clouddriver.EnvVar("gcp"), "/path/to/cloud-driver-gcp")
	var backed []string
	for _, r := range getRegisteredResources() {
		require.IsType(t, &resources.GcpResourceAdapter[*clouddriver.Client]{}, r, r.ResourceName())
		backed = append(backed, r.ResourceName())
	}
	require.Equal(t, own, backed)
}

// --list-resource-types shows the same types with a driver as without one, and starts no driver.
func TestListResourceTypesIsTheSameWithADriver(t *testing.T) {
	t.Setenv(clouddriver.EnvVar("gcp"), "")
	own := ListResourceTypes()
	clouddrivertest.Use(t, "gcp", nil)
	require.Equal(t, own, ListResourceTypes())
}
