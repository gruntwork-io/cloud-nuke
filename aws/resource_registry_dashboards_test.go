package aws

import (
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/stretchr/testify/require"
)

// CloudWatch dashboards are listed in each region, right after the alarms, by cloud-nuke's own code,
// and once for the account through the driver, so a run's regions decide them only without a driver.
func TestDashboardsAreListedWhereEachPathListsThem(t *testing.T) {
	where := func() (global, regional []string) {
		for _, r := range getRegisteredGlobalResources(nil) {
			global = append(global, r.ResourceName())
		}
		for _, r := range getRegisteredRegionalResources(nil) {
			regional = append(regional, r.ResourceName())
		}
		return global, regional
	}
	t.Setenv(clouddriver.EnvVar("aws"), "")
	global, regional := where()
	require.NotContains(t, global, "cloudwatch-dashboard")
	i := indexOf(regional, "cloudwatch-alarm")
	require.Equal(t, "cloudwatch-dashboard", regional[i+1])

	t.Setenv(clouddriver.EnvVar("aws"), "/bin/true")
	global, regional = where()
	require.Contains(t, global, "cloudwatch-dashboard")
	require.NotContains(t, regional, "cloudwatch-dashboard")
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}
