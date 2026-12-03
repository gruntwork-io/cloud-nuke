package clouddriver

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/gruntwork-io/cloud-nuke/resource"
)

// IDs maps the identifiers a run reports, the ones cloud-nuke's own code would, to the resources the
// driver listed under them. A driver-backed resource type fills it as it lists, and reads it back to
// delete. It is safe for concurrent use.
type IDs struct {
	mu sync.Mutex
	m  map[string]Resource
}

// Put records that the run reports the listed resource r as ident.
func (ids *IDs) Put(ident string, r Resource) {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	if ids.m == nil {
		ids.m = map[string]Resource{}
	}
	ids.m[ident] = r
}

// Listed is the resource the run reports as ident.
func (ids *IDs) Listed(ident string) Resource { return ids.get(ident) }

func (ids *IDs) get(ident string) Resource {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	return ids.m[ident]
}

// Nuker deletes what the run reports as each identifier through the driver, in calls that allow
// cascades, as cloud-nuke means to remove everything it selected, and that turn off the protections
// the driver can lift first when lift is set. The resources of each driver type go in a call of their
// own, in the order order gives, since the driver deletes one call's items side by side: a CloudWatch
// composite alarm is deleted before the metric alarms it watches. A resource already gone, or one the
// cloud keeps restorable for a while, counts as deleted.
func (ids *IDs) Nuker(lift bool, order ...string) resource.NukerFunc[*Client] {
	return resource.BulkResultDeleter(func(ctx context.Context, c *Client, idents []string) []resource.NukeResult {
		listed := make([]Resource, len(idents))
		driverIDs := make([]string, len(idents))
		for i, ident := range idents {
			listed[i] = ids.get(ident)
			driverIDs[i] = listed[i].ID
		}
		types := slices.Clone(order)
		for _, r := range listed {
			if !slices.Contains(types, r.Type) {
				types = append(types, r.Type)
			}
		}
		byID := map[string]DeleteResult{}
		failed := map[string]error{}
		for _, typ := range types {
			var batch []Resource
			for _, r := range listed {
				if r.Type == typ {
					batch = append(batch, r)
				}
			}
			if len(batch) == 0 {
				continue
			}
			outcomes, err := c.Delete(ctx, batch, lift)
			for _, r := range batch {
				if err != nil {
					failed[r.ID] = err
				}
			}
			for _, o := range outcomes {
				byID[o.ID] = o
			}
		}
		results := make([]resource.NukeResult, len(idents))
		for i, ident := range idents {
			results[i].Identifier = ident
			o, ok := byID[driverIDs[i]]
			err := failed[driverIDs[i]]
			switch {
			case err != nil:
				results[i].Error = err
			case !ok:
				results[i].Error = fmt.Errorf("the driver did not report %s", ident)
			case o.Error != nil:
				results[i].Error = o.Error
			case o.Status != "deleted" && o.Status != "alreadyGone" && o.Status != "scheduled":
				results[i].Error = fmt.Errorf("the driver answered %s for %s", o.Status, ident)
			}
		}
		return results
	})
}
