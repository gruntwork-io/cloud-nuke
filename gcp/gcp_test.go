package gcp

import (
	"context"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/stretchr/testify/assert"
)

func TestIsNukeable_EmptyLists(t *testing.T) {
	// Empty include and exclude lists means everything is nukeable
	assert.True(t, IsNukeable("SomeResource", nil, nil))
	assert.True(t, IsNukeable("AnyResource", []string{}, []string{}))
}

func TestIsNukeable_AllKeyword(t *testing.T) {
	assert.True(t, IsNukeable("SomeResource", []string{"all"}, nil))
	assert.True(t, IsNukeable("AnotherResource", []string{"all"}, nil))
}

func TestIsNukeable_SpecificIncludeList(t *testing.T) {
	includeList := []string{"ResourceA", "ResourceB"}

	assert.True(t, IsNukeable("ResourceA", includeList, nil))
	assert.True(t, IsNukeable("ResourceB", includeList, nil))
	assert.False(t, IsNukeable("ResourceC", includeList, nil))
}

func TestIsNukeable_ExcludeList(t *testing.T) {
	excludeList := []string{"ResourceX"}

	// Excluded resource is not nukeable even with empty include list
	assert.False(t, IsNukeable("ResourceX", nil, excludeList))
	assert.False(t, IsNukeable("ResourceX", []string{}, excludeList))

	// Non-excluded resources are still nukeable
	assert.True(t, IsNukeable("ResourceY", nil, excludeList))
}

func TestIsNukeable_ExcludeOverridesInclude(t *testing.T) {
	includeList := []string{"ResourceA", "ResourceB"}
	excludeList := []string{"ResourceA"}

	// ResourceA is in both include and exclude, exclude wins
	assert.False(t, IsNukeable("ResourceA", includeList, excludeList))
	assert.True(t, IsNukeable("ResourceB", includeList, excludeList))
}

func TestIsNukeable_ExcludeOverridesAll(t *testing.T) {
	// "all" includes everything, but exclude still takes precedence
	assert.False(t, IsNukeable("Excluded", []string{"all"}, []string{"Excluded"}))
	assert.True(t, IsNukeable("Included", []string{"all"}, []string{"Excluded"}))
}

// A config section no resource type of the run reads fails the run before anything is scanned.
func TestGetAllResources_RefusesASectionNoTypeReads(t *testing.T) {
	cfg := config.Config{Generic: map[string]*config.ResourceType{"GcpComputeFirewal": {}}}
	_, err := GetAllResources(context.Background(), &Query{ProjectID: "p"}, cfg, nil)
	assert.ErrorContains(t, err, "GcpComputeFirewal")
}

// With the driver, a GCP run refuses only an unknown section shaped as a GCP generic type's key, so a
// file can hold the AWS run's generic sections too. With none, it refuses every unknown section, since
// one of AWS's shape may be a misspelled section of a GCP type of cloud-nuke's own.
func TestAGCPRunChecksTheSectionsItCouldHaveMeant(t *testing.T) {
	disk := clouddriver.Type{Type: "compute.googleapis.com/Disk", Methods: []string{"list", "delete"}, ScopeKinds: []string{"zone"}, Taggable: true}
	cfg := config.Config{Generic: map[string]*config.ResourceType{"EC2ClientVpnEndpoint": {}, "GcpComputeDisk": {}}}

	t.Setenv(clouddriver.EnvVar("gcp"), "/path/to/cloud-driver-gcp")
	assert.NoError(t, checkSections(cfg, []clouddriver.Type{disk}))
	assert.ErrorContains(t, checkSections(cfg, nil), "GcpComputeDisk")

	t.Setenv(clouddriver.EnvVar("gcp"), "")
	misspelled := config.Config{Generic: map[string]*config.ResourceType{"GCSBuckets": {}}}
	assert.ErrorContains(t, checkSections(misspelled, nil), "GCSBuckets")
}
