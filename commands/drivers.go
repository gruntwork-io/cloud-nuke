package commands

import (
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/urfave/cli/v2"
)

// driverLevels are the protocol levels beyond read that the cloud drivers of a command need: none to
// list resource types; update for one that lists resources, to stamp a first-seen tag on a resource
// that has none, as cloud-nuke's own code stamps one in inspect and a dry run too, unless
// --exclude-first-seen is set; and update, delete and lift for a run that deletes.
func driverLevels(c *cli.Context, deletes bool) []string {
	switch {
	case c.Bool(FlagListResourceTypes):
		return nil
	case deletes && !c.Bool(FlagDryRun):
		return []string{"update", "delete", "lift"}
	case c.Bool(FlagExcludeFirstSeen):
		return nil
	}
	return []string{"update"}
}

// useDrivers lets the cloud drivers the command opens do what driverLevels says it needs, and returns
// what stops them, which the command defers.
func useDrivers(c *cli.Context, deletes bool) func() {
	clouddriver.Allow(driverLevels(c, deletes)...)
	return closeDrivers
}

// closeDrivers stops every cloud driver the command opened, and warns of one that did not exit
// cleanly.
func closeDrivers() {
	if err := clouddriver.CloseAll(); err != nil {
		logging.Warnf("[cloud driver] %v", err)
	}
}
