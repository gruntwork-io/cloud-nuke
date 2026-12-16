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
func (ids *IDs) Listed(ident string) Resource {
	r, _ := ids.get(ident)
	return r
}

// get is the resource the run reports as ident, and whether a list recorded one.
func (ids *IDs) get(ident string) (Resource, bool) {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	r, ok := ids.m[ident]
	return r, ok
}

// Nuker deletes what the run reports as each identifier through the driver, in calls that allow
// cascades, as cloud-nuke means to remove everything it selected, and that turn off the protections
// the driver can lift first when lift is set. The resources of each driver type go in calls of their
// own, in the order order gives, since the driver deletes one call's items side by side: a CloudWatch
// composite alarm is deleted before the metric alarms it watches. Within a type, InRounds splits them
// so a resource and one it references never share a call. DeleteInTurn says how each ends.
func (ids *IDs) Nuker(lift bool, order ...string) resource.NukerFunc[*Client] {
	return resource.BulkResultDeleter(func(ctx context.Context, c *Client, idents []string) []resource.NukeResult {
		var listed []Resource
		driverIDs := make([]string, len(idents))
		unlisted := make([]bool, len(idents))
		for i, ident := range idents {
			r, ok := ids.get(ident)
			if !ok {
				unlisted[i] = true
				continue
			}
			listed = append(listed, r)
			driverIDs[i] = r.ID
		}
		types := slices.Clone(order)
		for _, r := range listed {
			if !slices.Contains(types, r.Type) {
				types = append(types, r.Type)
			}
		}
		var calls [][]Resource
		for _, typ := range types {
			var batch []Resource
			for _, r := range listed {
				if r.Type == typ {
					batch = append(batch, r)
				}
			}
			calls = append(calls, InRounds(batch)...)
		}
		failed := DeleteInTurn(ctx, c, calls, lift)
		results := make([]resource.NukeResult, len(idents))
		for i, ident := range idents {
			results[i].Identifier = ident
			if unlisted[i] {
				results[i].Error = fmt.Errorf("%s was not listed, so it is not deleted", ident)
				continue
			}
			results[i].Error = failed[driverIDs[i]]
		}
		return results
	})
}

// InRounds splits found into the deletes that go one after another, so a resource and one it
// references never share a call, as the protocol asks: one that another of found references waits
// for it, as a parent IPAM pool waits for its child. Where those left only wait for each other, as two
// security groups whose rules name each other, the first goes alone, and the rest are split again.
func InRounds(found []Resource) [][]Resource {
	var rounds [][]Resource
	for len(found) > 0 {
		in := map[string]bool{}
		for _, r := range found {
			in[r.ID] = true
		}
		awaited := map[string]bool{}
		for _, r := range found {
			for _, ref := range r.References {
				if ref.ID != r.ID && in[ref.ID] {
					awaited[ref.ID] = true
				}
			}
		}
		var now, later []Resource
		for _, r := range found {
			if awaited[r.ID] {
				later = append(later, r)
			} else {
				now = append(now, r)
			}
		}
		if len(now) == 0 {
			now, later = found[:1], found[1:]
		}
		rounds = append(rounds, now)
		found = later
	}
	return rounds
}

// DeleteInTurn deletes each of calls in turn, at most 100 resources in one call, since the driver
// refuses a larger one whole, and returns why each resource was not deleted, by its driver ID, with
// nothing for one that counts as deleted: deleted, already gone, or kept restorable for a while. A
// status the protocol does not define, or a resource the driver did not answer for, is a failure. A
// resource that one not deleted references is not sent, since the cloud would refuse it, and fails
// as a dependency, as the cloud would answer, so on AWS a later round tries it again. A resource is
// sent once, however often calls name it, since the driver refuses a call that names an ID twice.
func DeleteInTurn(ctx context.Context, c *Client, calls [][]Resource, lift bool) map[string]error {
	referrers := map[string][]string{}
	for _, call := range calls {
		for _, r := range call {
			for _, ref := range r.References {
				if ref.ID != r.ID && !slices.Contains(referrers[ref.ID], r.ID) {
					referrers[ref.ID] = append(referrers[ref.ID], r.ID)
				}
			}
		}
	}
	failed := map[string]error{}
	sent := map[string]bool{}
	for _, call := range calls {
		var send []Resource
		for _, r := range call {
			if sent[r.ID] {
				continue
			}
			sent[r.ID] = true
			if i := slices.IndexFunc(referrers[r.ID], func(id string) bool { return failed[id] != nil }); i >= 0 {
				failed[r.ID] = &Error{Kind: "dependencyViolation", Message: fmt.Sprintf("%s, which references %s, was not deleted", referrers[r.ID][i], r.ID), cloud: c.cloud}
				continue
			}
			send = append(send, r)
		}
		for batch := range slices.Chunk(send, 100) {
			outcomes, err := c.Delete(ctx, batch, lift)
			byID := map[string]DeleteResult{}
			for _, o := range outcomes {
				byID[o.ID] = o
			}
			for _, r := range batch {
				if err := outcome(r.ID, byID, err); err != nil {
					failed[r.ID] = err
				}
			}
		}
	}
	return failed
}

// outcome is why the delete of id, which a call answered with byID or failed with err, did not
// delete it, or nil when it counts as deleted.
func outcome(id string, byID map[string]DeleteResult, err error) error {
	o, ok := byID[id]
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("the driver did not report %s", id)
	case o.Error != nil:
		return o.Error
	case o.Status != "deleted" && o.Status != "alreadyGone" && o.Status != "scheduled":
		return fmt.Errorf("the driver answered %s for %s", o.Status, id)
	}
	return nil
}
