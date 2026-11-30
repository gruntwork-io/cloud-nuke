package clouddriver

import (
	"context"
	"fmt"
	"sync"

	"github.com/gruntwork-io/cloud-nuke/resource"
)

// IDs maps the identifiers a run reports, the ones cloud-nuke's own code would, to the driver's IDs
// for the same resources. A driver-backed resource type fills it as it lists, and reads it back to
// delete. It is safe for concurrent use.
type IDs struct {
	mu sync.Mutex
	m  map[string]string
}

// Put records that the run reports the resource with the driver's ID id as ident.
func (ids *IDs) Put(ident, id string) {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	if ids.m == nil {
		ids.m = map[string]string{}
	}
	ids.m[ident] = id
}

func (ids *IDs) get(ident string) string {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	return ids.m[ident]
}

// Nuker deletes what the run reports as each identifier through the driver, in one call that allows
// cascades, as cloud-nuke means to remove everything it selected. A resource already gone, or one the
// cloud keeps restorable for a while, counts as deleted.
func (ids *IDs) Nuker() resource.NukerFunc[*Client] {
	return resource.BulkResultDeleter(func(ctx context.Context, c *Client, idents []string) []resource.NukeResult {
		driverIDs := make([]string, len(idents))
		for i, ident := range idents {
			driverIDs[i] = ids.get(ident)
		}
		outcomes, err := c.Delete(ctx, driverIDs)
		byID := map[string]DeleteResult{}
		for _, o := range outcomes {
			byID[o.ID] = o
		}
		results := make([]resource.NukeResult, len(idents))
		for i, ident := range idents {
			results[i].Identifier = ident
			o, ok := byID[driverIDs[i]]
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
