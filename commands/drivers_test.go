package commands

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

// A command's drivers may only read to list resource types, also update to list resources, which
// stamps first-seen tags unless --exclude-first-seen is set, and also delete and lift only in a run
// that deletes.
func TestEachCommandAsksForTheLevelsItNeeds(t *testing.T) {
	for _, c := range []struct {
		flags   []string
		deletes bool
		want    []string
	}{
		{[]string{"--" + FlagListResourceTypes}, true, nil},
		{nil, false, []string{"update"}},
		{[]string{"--" + FlagExcludeFirstSeen}, false, nil},
		{[]string{"--" + FlagDryRun}, true, []string{"update"}},
		{[]string{"--" + FlagDryRun, "--" + FlagExcludeFirstSeen}, true, nil},
		{nil, true, []string{"update", "delete", "lift"}},
		{[]string{"--" + FlagExcludeFirstSeen}, true, []string{"update", "delete", "lift"}},
	} {
		set := flag.NewFlagSet("test", flag.ContinueOnError)
		for _, name := range []string{FlagListResourceTypes, FlagExcludeFirstSeen, FlagDryRun} {
			set.Bool(name, false, "")
		}
		require.NoError(t, set.Parse(c.flags))
		require.Equal(t, c.want, driverLevels(cli.NewContext(cli.NewApp(), set, nil), c.deletes), "%v, deletes %v", c.flags, c.deletes)
	}
}

// A command stops the cloud drivers it opened before it exits. It writes JSON to a file, since the
// table output's spinner races with the scan it reports on.
func TestAGCPCommandStopsItsDrivers(t *testing.T) {
	t.Setenv("DISABLE_TELEMETRY", "true")
	clouddrivertest.Use(t, "gcp", nil)
	app := CreateCli("test")
	output := filepath.Join(t.TempDir(), "report.json")
	require.NoError(t, app.Run([]string{"cloud-nuke", "inspect-gcp", "--project-id", "commands-test", "--resource-type", "gcp-pubsub-topic",
		"--" + FlagOutputFormat, "json", "--" + FlagOutputFile, output}))
	require.Equal(t, 1, clouddrivertest.Stopped(t))
}
