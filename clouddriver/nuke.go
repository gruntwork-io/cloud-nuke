package clouddriver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/gruntwork-io/cloud-nuke/logging"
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

// DeleteOptions say how a delete call runs.
type DeleteOptions struct {
	// Lift turns off first the protections the driver can lift, as liftProtections does.
	Lift bool
	// Timeout bounds how long the whole call may take, sent as timeoutSeconds, rounded up to a whole
	// second. Zero sends none, so the driver waits until the cloud finishes each resource.
	Timeout time.Duration
}

// maxTimeoutSeconds is the longest timeoutSeconds the protocol takes, a week.
const maxTimeoutSeconds = 7 * 24 * 60 * 60

// timeoutSeconds is o.Timeout as the protocol's timeoutSeconds, or 0 for none.
func (o DeleteOptions) timeoutSeconds() int {
	if o.Timeout <= 0 {
		return 0
	}
	return min(int(math.Ceil(o.Timeout.Seconds())), maxTimeoutSeconds)
}

// Nuker deletes what the run reports as each identifier through the driver, as NukerWith does, in
// calls that turn off the protections the driver can lift first when lift is set, and that wait until
// the cloud finishes.
func (ids *IDs) Nuker(lift bool, order ...string) resource.NukerFunc[*Client] {
	return ids.NukerWith(func(string) DeleteOptions { return DeleteOptions{Lift: lift} }, order...)
}

// NukerWith deletes what the run reports as each identifier through the driver, in calls that how
// sets up for each driver type. The resources of each driver type go in calls of their own, in the
// order order gives, since the driver deletes one call's items side by side: a CloudWatch composite
// alarm is deleted before the metric alarms it watches. Within a type, InRounds splits them so a
// resource and one it references never share a call, by the references the driver reads just before
// the delete, as fresh says. DeleteInTurn says how each ends.
func (ids *IDs) NukerWith(how func(driverType string) DeleteOptions, order ...string) resource.NukerFunc[*Client] {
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
		listed = fresh(ctx, c, listed)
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
		failed := DeleteInTurn(ctx, c, calls, how)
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

// fresh is listed with the references the driver reads now, through get, in place of those the list
// read, for each resource that names another of listed, since only those order or block a delete. A
// reference a change since the list removed, as one through a security group's rule revoked first,
// then holds back nothing. Everything else stays as the list read it, the uid and creation time a
// delete expects among them. One the driver no longer finds names nothing; one it cannot read, or a
// get that fails, keeps what the list read.
func fresh(ctx context.Context, c *Client, listed []Resource) []Resource {
	in := map[string]bool{}
	for _, r := range listed {
		in[r.ID] = true
	}
	var stale []string
	for _, r := range listed {
		if !slices.Contains(stale, r.ID) && slices.ContainsFunc(r.References, func(ref Reference) bool { return ref.ID != r.ID && in[ref.ID] }) {
			stale = append(stale, r.ID)
		}
	}
	refs := map[string][]Reference{}
	read := map[string]bool{}
	for batch := range slices.Chunk(stale, 100) {
		found, unread, err := c.Get(ctx, batch, false)
		if err != nil {
			logging.Debugf("[cloud driver] could not read again what %d resources being deleted reference, so the list's references order them: %v", len(batch), err)
			continue
		}
		for _, r := range found {
			if r.ReadError == nil {
				refs[r.ID], read[r.ID] = r.References, true
			}
		}
		for _, e := range unread {
			if e.Error != nil && e.Error.Kind == "notFound" {
				refs[e.ID], read[e.ID] = nil, true
			}
		}
	}
	if len(read) == 0 {
		return listed
	}
	out := slices.Clone(listed)
	for i, r := range out {
		if read[r.ID] {
			out[i].References = refs[r.ID]
		}
	}
	return out
}

// InRounds splits found into the deletes that go one after another, so a resource and one it
// references never share a call, as the protocol asks: one that another of found references waits
// for it, as a parent IPAM pool waits for its child. Where all that is left waits on another, the
// references hold a cycle, as two security groups whose rules name each other do. Each strongly
// connected component that nothing outside it references then gives its first resource to the next
// call, and the rest are split again, so a resource outside every cycle, such as one a cycle
// references, still waits for what references it.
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
			now, later = breakCycles(found)
		}
		rounds = append(rounds, now)
		found = later
	}
	return rounds
}

// breakCycles splits found, each of which another of found references, into the first resource of
// each strongly connected component no resource outside it references, which go now, and the rest.
// Each such component holds a cycle, and none of them references another, so what goes now shares a
// call.
func breakCycles(found []Resource) (now, later []Resource) {
	comps := components(found)
	compOf := map[string]int{}
	for i, comp := range comps {
		for _, id := range comp {
			compOf[id] = i
		}
	}
	referenced := make([]bool, len(comps))
	for _, r := range found {
		for _, ref := range r.References {
			if j, ok := compOf[ref.ID]; ok && j != compOf[r.ID] {
				referenced[j] = true
			}
		}
	}
	picked := map[string]bool{}
	done := make([]bool, len(comps))
	for _, r := range found {
		if i := compOf[r.ID]; !referenced[i] && !done[i] {
			done[i], picked[r.ID] = true, true
		}
	}
	for _, r := range found {
		if picked[r.ID] {
			now = append(now, r)
		} else {
			later = append(later, r)
		}
	}
	return now, later
}

// components are the strongly connected components, by Tarjan's algorithm, of the graph whose nodes
// are the driver IDs of found and whose edges are the references among them: the sets of resources
// each of which reaches every other of its set through references.
func components(found []Resource) [][]string {
	in := map[string]bool{}
	var nodes []string
	for _, r := range found {
		if !in[r.ID] {
			in[r.ID] = true
			nodes = append(nodes, r.ID)
		}
	}
	edges := map[string][]string{}
	for _, r := range found {
		for _, ref := range r.References {
			if ref.ID != r.ID && in[ref.ID] {
				edges[r.ID] = append(edges[r.ID], ref.ID)
			}
		}
	}
	index, low := map[string]int{}, map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var comps [][]string
	var visit func(v string)
	visit = func(v string) {
		n := len(index)
		index[v], low[v] = n, n
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range edges[v] {
			if _, seen := index[w]; !seen {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] != index[v] {
			return
		}
		var comp []string
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[w] = false
			comp = append(comp, w)
			if w == v {
				break
			}
		}
		comps = append(comps, comp)
	}
	for _, v := range nodes {
		if _, seen := index[v]; !seen {
			visit(v)
		}
	}
	return comps
}

// DeleteInTurn deletes each of calls in turn, each driver type's resources in calls of their own,
// as how sets them up for the type, at most 100 resources in one call, since the driver refuses a
// larger one whole. It returns why each resource was not deleted, by its driver ID, with nothing for
// one that counts as deleted: deleted, already gone, or kept restorable for a while. A status the
// protocol does not define, or a resource the driver did not answer for, is a failure. On AWS, a
// delete the call's timeout ended first is a warning, as ranOut says. A resource that one not deleted
// references is not sent, since the cloud would refuse it, and fails, though not as a warning, since
// nothing tried it: the run fails unless a later round deletes it. A resource is sent once, however
// often calls name it, since the driver refuses a call that names an ID twice.
func DeleteInTurn(ctx context.Context, c *Client, calls [][]Resource, how func(driverType string) DeleteOptions) map[string]error {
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
		var types []string
		for _, r := range call {
			if sent[r.ID] {
				continue
			}
			sent[r.ID] = true
			if i := slices.IndexFunc(referrers[r.ID], func(id string) bool { return failed[id] != nil }); i >= 0 {
				failed[r.ID] = fmt.Errorf("%s, which references %s, was not deleted, so its delete was not tried", referrers[r.ID][i], r.ID)
				continue
			}
			send = append(send, r)
			if !slices.Contains(types, r.Type) {
				types = append(types, r.Type)
			}
		}
		for _, typ := range types {
			o := how(typ)
			of := slices.DeleteFunc(slices.Clone(send), func(r Resource) bool { return r.Type != typ })
			for batch := range slices.Chunk(of, 100) {
				outcomes, err := c.Delete(ctx, batch, o)
				byID := map[string]DeleteResult{}
				for _, o := range outcomes {
					byID[o.ID] = o
				}
				for _, r := range batch {
					if err := outcome(r.ID, byID, err); err != nil {
						failed[r.ID] = c.ranOut(err, o.Timeout)
					}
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

// ranOut is err as the run reads it, for a delete whose call had timeout to finish. On AWS, a delete
// the timeout ended, timedOut while the cloud may still finish it or cancelled before the driver
// started it, reads as a wait of cloud-nuke's own code that ran out: a warning, which a later round
// tries again. That retry carries the same expect, so it deletes no other resource, and counts as
// deleted once the driver finds the first delete finished.
func (d *Client) ranOut(err error, timeout time.Duration) error {
	var e *Error
	if d.cloud != "aws" || timeout <= 0 || !errors.As(err, &e) || e.Kind != "timedOut" && e.Kind != "cancelled" {
		return err
	}
	return &timedOut{err: e, timeout: timeout}
}

// timedOut is a delete its call's timeout of timeout ended. Its message says what cloud-nuke's own
// code says of a wait that ran out, which IsWarningError reads as a warning.
type timedOut struct {
	err     *Error
	timeout time.Duration
}

func (e *timedOut) Error() string {
	return fmt.Sprintf("exceeded max wait time of %s: %v", e.timeout, e.err)
}

func (e *timedOut) Unwrap() error { return e.err }
