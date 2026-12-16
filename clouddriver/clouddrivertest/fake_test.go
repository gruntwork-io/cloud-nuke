package clouddrivertest

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/pterm/pterm"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	ServeIfAsked()
	os.Exit(m.Run())
}

const vpc = "AWS::EC2::VPC"

// open starts the stand-in for cloud holding resources, under a target of the test's own.
func open(t *testing.T, cloud string, resources []clouddriver.Resource) *clouddriver.Client {
	t.Helper()
	Use(t, cloud, resources)
	c, err := clouddriver.Open(context.Background(), clouddriver.Path(cloud), t.Name())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// warnings captures what the run tells a person while run runs.
func warnings(t *testing.T, run func()) string {
	t.Helper()
	var said bytes.Buffer
	previous := pterm.Warning.Writer
	pterm.Warning.Writer = &said
	t.Cleanup(func() { pterm.Warning.Writer = previous })
	run()
	return said.String()
}

// A disabled scope lists nothing and is not unread. One whose reason may hide resources is told to a
// person; one where the cloud does not offer the type is not.
func TestADisabledScopeListsNothing(t *testing.T) {
	resources := []clouddriver.Resource{
		{ID: "aws/vpc/us-east-1/a", Type: vpc, Scope: "us-east-1", Deletable: true},
		{ID: "aws/vpc/eu-south-2/b", Type: vpc, Scope: "eu-south-2", Deletable: true},
	}
	DisableScopes(t, map[string]string{"eu-south-2": "regionNotEnabled", "ap-east-2": "notOffered"})
	c := open(t, "aws", resources)
	for _, scopes := range []any{[]string{"us-east-1", "eu-south-2", "ap-east-2"}, "all"} {
		var found []clouddriver.Resource
		var unread []clouddriver.Scope
		said := warnings(t, func() {
			var err error
			found, unread, err = c.List(context.Background(), vpc, scopes, false)
			require.NoError(t, err)
		})
		require.Len(t, found, 1, scopes)
		require.Equal(t, "aws/vpc/us-east-1/a", found[0].ID)
		require.Empty(t, unread)
		require.Contains(t, said, "eu-south-2 (regionNotEnabled)")
		require.NotContains(t, said, "ap-east-2")
	}
}

// A delete or get of a resource in a disabled scope fails with accessDenied, as the driver's does.
func TestAResourceInADisabledScopeCannotBeReached(t *testing.T) {
	r := clouddriver.Resource{ID: "aws/vpc/eu-south-2/b", Type: vpc, Scope: "eu-south-2", Deletable: true}
	DisableScopes(t, map[string]string{"eu-south-2": "regionNotEnabled"})
	c := open(t, "aws", []clouddriver.Resource{r})
	results, err := c.Delete(context.Background(), []clouddriver.Resource{r}, clouddriver.DeleteOptions{})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "accessDenied", results[0].Error.Kind)
	_, failed, err := c.Get(context.Background(), []string{r.ID}, false)
	require.NoError(t, err)
	require.Len(t, failed, 1)
	require.Equal(t, "accessDenied", failed[0].Error.Kind)
	require.Empty(t, Deleted(t))
}

// A delete that names one ID twice fails whole, deleting nothing, as the driver's does.
func TestADeleteThatNamesAnIDTwiceIsRefused(t *testing.T) {
	r := clouddriver.Resource{ID: "aws/vpc/us-east-1/a", Type: vpc, Scope: "us-east-1", Deletable: true}
	c := open(t, "aws", []clouddriver.Resource{r})
	_, err := c.Delete(context.Background(), []clouddriver.Resource{r, r}, clouddriver.DeleteOptions{})
	var e *clouddriver.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, "invalidParams", e.Kind)
	require.Empty(t, Deleted(t))
}

// A resource replaced since the list, so its uid differs, fails its delete with expectMismatch.
func TestADeleteOfAReplacedResourceIsAnExpectMismatch(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	held := clouddriver.Resource{ID: "aws/vpc/us-east-1/a", Type: vpc, Scope: "us-east-1", UID: "new", CreatedAt: &created, Deletable: true}
	c := open(t, "aws", []clouddriver.Resource{held})
	listed := held
	listed.UID = "old"
	results, err := c.Delete(context.Background(), []clouddriver.Resource{listed}, clouddriver.DeleteOptions{})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "expectMismatch", results[0].Error.Kind)
	require.Empty(t, Deleted(t))
}

// The stand-in says which cloud it serves, so a dependency warns on AWS and fails on Google Cloud.
func TestTheStandInServesTheCloudItIsUsedFor(t *testing.T) {
	for cloud, warns := range map[string]bool{"aws": true, "gcp": false} {
		t.Run(cloud, func(t *testing.T) {
			r := clouddriver.Resource{ID: cloud + "/net/refused", Type: vpc, Scope: "global", Deletable: true}
			c := open(t, cloud, []clouddriver.Resource{r})
			results, err := c.Delete(context.Background(), []clouddriver.Resource{r}, clouddriver.DeleteOptions{})
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Equal(t, warns, util.IsWarningError(results[0].Error))
		})
	}
}
