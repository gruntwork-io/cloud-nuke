package resource

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/reporting"
	"github.com/gruntwork-io/cloud-nuke/telemetry"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/hashicorp/go-multierror"
)

// Target is one unit of work the engine walks: an AWS region, a GCP project, an
// Azure subscription. The engine never interprets a target beyond ordering and
// labeling it; what a target means belongs to the Provider that produced it.
type Target struct {
	// ID is the value the provider recognizes, such as "us-east-1" or a project
	// id. It is also this target's identity: the engine keys everything it holds
	// per target on it, so two targets in one run never share an ID.
	ID string

	// Label is what the user sees: the report's Region column and the "region"
	// key of the JSON output. It defaults to ID when empty. Two targets may
	// share a label, which is why the engine keys on ID rather than on this.
	Label string

	// Last defers this target until every other target has finished nuking.
	// AWS sets it on the global pseudo-region, whose resources (IAM, S3,
	// CloudFront, Route53) regional deletions still depend on.
	Last bool
}

// label returns what the user should see for this target.
func (t Target) label() string {
	if t.Label != "" {
		return t.Label
	}
	return t.ID
}

// Provider is what a cloud provider implements to be scanned and nuked. It is
// the whole provider-facing contract: everything else in a provider package is
// its own resources, its own clients and its own CLI wiring.
type Provider interface {
	// Targets returns the units of work to walk, in the order they should be
	// scanned. One per region for AWS, exactly one per project for GCP.
	Targets() ([]Target, error)

	// Prepare builds the clients for one target and returns the resources to
	// scan, in registry order, since that order is the dependency order the
	// nuke later relies on. The returned context is the one the scan passes
	// back to those resources. The nuke runs on the caller's context instead,
	// so a per-target value a nuker needs, such as an account id, belongs on
	// each resource's Scope rather than on this context.
	Prepare(ctx context.Context, target Target) (context.Context, []NukeableResource, error)

	// SkipListError reports whether a failure to list one resource type should
	// be passed over in silence rather than reported. GCP skips a disabled API;
	// AWS skips nothing. explicitlyRequested is true when the user named this
	// resource type on the command line, in which case silence would be wrong.
	SkipListError(err error, resourceType string, explicitlyRequested bool) bool

	// IsThrottle reports whether a nuke failure is the provider's rate limit,
	// which the engine answers by waiting rather than by recording a failure.
	IsThrottle(err error) bool
}

// Found holds what a scan discovered, keyed by Target.ID, with each target's
// resources left in registry order.
type Found struct {
	Targets   []Target
	Resources map[string][]NukeableResource
}

// TotalResourceCount returns how many individual resources were found.
func (f *Found) TotalResourceCount() int {
	total := 0
	for _, resources := range f.Resources {
		for _, r := range resources {
			total += len(r.ResourceIdentifiers())
		}
	}
	return total
}

// ScanRequest is what a scan needs beyond the provider itself.
type ScanRequest struct {
	// Include reports whether a resource type should be scanned at all.
	Include func(resourceType string) bool

	// ExplicitlyRequested reports whether the user named this resource type,
	// which decides whether a list failure may be skipped quietly.
	ExplicitlyRequested func(resourceType string) bool

	Config      config.Config
	Parallelism int
}

// undatedReporter is implemented by a resource that counts what its last
// listing left out only because a time filter could not read the age.
type undatedReporter interface {
	UndatedCount() int
}

// Scan walks every target the provider offers and returns what it found. One
// errgroup covers every target and every resource type, so a parallelism of N
// means at most N simultaneous API calls in total rather than N per target.
func Scan(ctx context.Context, p Provider, req ScanRequest, collector *reporting.Collector) (*Found, error) {
	targets, err := p.Targets()
	if err != nil {
		return nil, err
	}

	if err := refuseDuplicateTargets(targets); err != nil {
		return nil, err
	}

	// Azure has no first-seen tags and never sets this value.
	var excludeFirstSeen bool
	if ctx.Value(util.ExcludeFirstSeenTagKey) != nil {
		if excludeFirstSeen, err = util.GetBoolFromContext(ctx, util.ExcludeFirstSeenTagKey); err != nil {
			return nil, err
		}
	}

	ctx = context.WithValue(ctx, util.ParallelismKey, req.Parallelism)
	parallelism := util.GetParallelism(ctx)

	// Phase 1: build the clients for every target. A provider may call its
	// cloud here, as the AWS one does to read the account id, so this runs
	// under the same limit as the scan rather than all at once: without it a
	// sweep of thirty regions opens thirty calls before any limit applies, and
	// a rate limit there ends the whole sweep with nothing deleted.
	type prepared struct {
		ctx       context.Context
		resources []NukeableResource
	}
	prep := make(map[string]*prepared, len(targets))
	var prepMu sync.Mutex

	prepGroup := new(errgroup.Group)
	prepGroup.SetLimit(parallelism)
	for _, target := range targets {
		prepGroup.Go(func() error {
			targetCtx, resources, err := p.Prepare(ctx, target)
			if err != nil {
				return err
			}
			prepMu.Lock()
			prep[target.ID] = &prepared{ctx: targetCtx, resources: resources}
			prepMu.Unlock()
			return nil
		})
	}
	if err := prepGroup.Wait(); err != nil {
		return nil, err
	}

	// Phase 2: scan every included resource type on every target under one limit.
	type task struct {
		target   Target
		ctx      context.Context
		idx      int
		resource NukeableResource
	}
	var tasks []task
	for _, target := range targets {
		ready, ok := prep[target.ID]
		if !ok {
			continue
		}
		for i, r := range ready.resources {
			if req.Include != nil && !req.Include(r.ResourceName()) {
				continue
			}
			tasks = append(tasks, task{target: target, ctx: ready.ctx, idx: i, resource: r})
		}
	}

	type indexed struct {
		idx      int
		resource NukeableResource
	}
	foundByTarget := make(map[string][]indexed)
	var foundMu sync.Mutex

	// A type is scanned once per target, but what a time filter left out of it
	// is said once per scan, summed over every target.
	undatedByType := make(map[string]int)

	scanGroup := new(errgroup.Group)
	scanGroup.SetLimit(parallelism)
	for _, t := range tasks {
		scanGroup.Go(func() error {
			// A cancelled run stops listing. Without this, every task already
			// queued still calls the cloud after the caller gave up.
			if err := t.ctx.Err(); err != nil {
				return err
			}

			resourceType := t.resource.ResourceName()

			collector.Emit(reporting.ScanProgress{
				ResourceType: resourceType,
				Region:       t.target.label(),
			})

			start := time.Now()
			identifiers, err := t.resource.GetAndSetIdentifiers(t.ctx, req.Config)
			if err != nil {
				explicit := req.ExplicitlyRequested != nil && req.ExplicitlyRequested(resourceType)
				if p.SkipListError(err, resourceType, explicit) {
					logging.Debugf("Skipping %s in %s: %v", resourceType, t.target.label(), err)
					return nil
				}
				logging.Errorf("Unable to retrieve %v, %v", resourceType, err)
				telemetry.TrackEvent(telemetry.EventContext{
					EventName: fmt.Sprintf("error:GetIdentifiers:%s", resourceType),
				}, map[string]interface{}{"region": t.target.label()})
				collector.Emit(reporting.GeneralError{
					ResourceType: resourceType,
					Description:  fmt.Sprintf("Unable to retrieve %s", resourceType),
					Error:        err.Error(),
				})
				return nil
			}

			telemetry.TrackEvent(telemetry.EventContext{
				EventName: fmt.Sprintf("Done getting %s identifiers", resourceType),
			}, map[string]interface{}{
				"recordCount": len(identifiers),
				"actionTime":  time.Since(start).Seconds(),
			})

			if r, ok := t.resource.(undatedReporter); ok && r.UndatedCount() > 0 {
				foundMu.Lock()
				undatedByType[resourceType] += r.UndatedCount()
				foundMu.Unlock()
			}

			if len(identifiers) == 0 {
				return nil
			}

			logging.Infof("Found %d %s resources in %s", len(identifiers), resourceType, t.target.label())

			foundMu.Lock()
			foundByTarget[t.target.ID] = append(foundByTarget[t.target.ID], indexed{t.idx, t.resource})
			foundMu.Unlock()

			for _, id := range identifiers {
				nukable, reason := true, ""
				if _, err := t.resource.IsNukable(id); err != nil {
					nukable, reason = false, err.Error()
				}
				collector.Emit(reporting.ResourceFound{
					ResourceType: resourceType,
					Region:       t.target.label(),
					Identifier:   id,
					Nukable:      nukable,
					Reason:       reason,
				})
			}
			return nil
		})
	}
	if err := scanGroup.Wait(); err != nil {
		return nil, err
	}

	warnAboutUndated(undatedByType, excludeFirstSeen)

	// Restore registry order within each target, which is the order the nuke
	// relies on to delete a resource before whatever it depends on.
	found := &Found{Targets: targets, Resources: map[string][]NukeableResource{}}
	for id, discovered := range foundByTarget {
		slices.SortFunc(discovered, func(a, b indexed) int {
			return cmp.Compare(a.idx, b.idx)
		})
		ordered := make([]NukeableResource, len(discovered))
		for i, d := range discovered {
			ordered[i] = d.resource
		}
		found.Resources[id] = ordered
	}

	logging.Info("Done searching for resources")
	logging.Infof("Found total of %d resources", found.TotalResourceCount())

	return found, nil
}

// warnAboutUndated says, once per resource type, how many resources a time
// filter left out because it could not read their age. The count comes from
// what the filter dropped, so a type nobody marked as undated is still
// reported rather than skipped in silence.
func warnAboutUndated(undatedByType map[string]int, excludeFirstSeen bool) {
	for _, resourceType := range slices.Sorted(maps.Keys(undatedByType)) {
		message := fmt.Sprintf(
			"Leaving %d %s resources alone: their age could not be read, and a time filter cannot be applied to an age it cannot read. Remove the time filter (--older-than, --newer-than, or time_after and time_before in the config file) to include them.",
			undatedByType[resourceType], resourceType)
		if excludeFirstSeen {
			message += " If this type reads its age from the cloud-nuke-first-seen tag, --exclude-first-seen turns that tag off: drop it to include them."
		}
		logging.Warn(message)
	}
}

// refuseDuplicateTargets fails a run whose targets share an ID. The engine keys
// everything it holds per target on that ID, so a repeat would scan one target
// twice and send each identifier to the delete twice.
func refuseDuplicateTargets(targets []Target) error {
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if _, duplicate := seen[target.ID]; duplicate {
			return fmt.Errorf("%q was given twice, which would scan and delete it twice", target.ID)
		}
		seen[target.ID] = struct{}{}
	}
	return nil
}

// pause waits, and answers the cancellation instead when the caller gives up
// first. A bare sleep here means a cancelled run burns a whole throttle pause,
// which is a minute by default, and then deletes the next batch anyway.
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DefaultBatchPause is how long the engine waits between batches of one
// resource type, DefaultThrottlePause how long it waits out a rate limit, and
// DefaultRetryPause how long it waits before retrying what a round failed to
// delete.
const (
	DefaultBatchPause    = 10 * time.Second
	DefaultThrottlePause = 1 * time.Minute
	DefaultRetryPause    = 30 * time.Second
)

// NukeRequest is what a nuke needs beyond the provider and what was found. The
// pauses are settable so a test can run the engine without waiting them out.
type NukeRequest struct {
	Parallelism   int
	BatchPause    time.Duration
	ThrottlePause time.Duration
	RetryPause    time.Duration
}

// withDefaults fills in the pauses a caller left at zero.
func (r NukeRequest) withDefaults() NukeRequest {
	if r.BatchPause == 0 {
		r.BatchPause = DefaultBatchPause
	}
	if r.ThrottlePause == 0 {
		r.ThrottlePause = DefaultThrottlePause
	}
	if r.RetryPause == 0 {
		r.RetryPause = DefaultRetryPause
	}
	return r
}

// rateLimited reports whether a batch's failure holds a rate limit. Resource.Nuke
// returns one error per failed identifier in a multierror, so asking the
// provider about the aggregate answers for whichever error it unwraps first.
func rateLimited(p Provider, err error) bool {
	for _, failure := range flatten(err) {
		if p.IsThrottle(failure) {
			return true
		}
	}
	return false
}

// flatten returns the failures inside an aggregate, however deeply they are
// nested. One identifier's failure can be an aggregate of its own: an EKS
// cluster answers for its node groups and its Fargate profiles. Asking the
// provider about such a value answers for whichever error it unwraps first, so
// a rate limit beside a permanent failure would read as a rate limit, and the
// permanent failure would leave the run with the skipped batch.
func flatten(err error) []error {
	if err == nil {
		return nil
	}

	var merr *multierror.Error
	if errors.As(err, &merr) && len(merr.Errors) > 0 {
		var failures []error
		for _, e := range merr.Errors {
			failures = append(failures, flatten(e)...)
		}
		return failures
	}

	// What errors.Join builds, which a resource deleting several things for one
	// identifier may hand back.
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		if parts := joined.Unwrap(); len(parts) > 0 {
			var failures []error
			for _, e := range parts {
				failures = append(failures, flatten(e)...)
			}
			return failures
		}
	}

	return []error{err}
}

// NukeAll deletes everything a scan found, in rounds, and reports each
// identifier once, with its last result. A delete often fails only because
// something deleted later still depended on it, or because of a rate limit, so
// while a round deletes anything the next retries what it failed to delete.
// Findings under an ID that is not one of the targets fail the call before
// anything is deleted.
func NukeAll(ctx context.Context, p Provider, found *Found, req NukeRequest, collector *reporting.Collector) error {
	req = req.withDefaults()
	ctx = context.WithValue(ctx, util.ParallelismKey, req.Parallelism)
	limit := util.GetParallelism(ctx)

	// A nuke is reached directly by a library caller, so it checks what a scan
	// checks: two targets sharing an ID would delete one target's resources
	// twice over, from two goroutines holding the same resource.
	if err := refuseDuplicateTargets(found.Targets); err != nil {
		return err
	}

	// Everything the scan found belongs to a target the nuke walks. Without
	// this, a provider that reports findings under an ID it does not return
	// from Targets leaves them undeleted and says nothing.
	covered := make(map[string]struct{}, len(found.Targets))
	for _, target := range found.Targets {
		covered[target.ID] = struct{}{}
	}
	for id := range found.Resources {
		if _, ok := covered[id]; !ok {
			return fmt.Errorf("found resources in %q, which is not one of the targets to nuke", id)
		}
	}

	collector.Emit(reporting.NukeStarted{Total: found.TotalResourceCount()})
	telemetry.TrackEvent(telemetry.EventContext{
		EventName: "Begin nuking resources",
	}, map[string]interface{}{})

	work := make(map[string][]attempt, len(found.Targets))
	for _, target := range found.Targets {
		for _, r := range found.Resources[target.ID] {
			if ids := r.ResourceIdentifiers(); len(ids) > 0 {
				work[target.ID] = append(work[target.ID], attempt{resource: r, identifiers: ids})
			}
		}
	}

	var failed map[string][]failure
	var stopped error
	for round := 1; ; round++ {
		var deleted int
		deleted, failed, stopped = nukeRound(ctx, p, found.Targets, work, req, limit, collector)
		left := 0
		for _, f := range failed {
			left += len(f)
		}
		if stopped != nil || deleted == 0 || left == 0 {
			break
		}
		logging.Infof("Round %d deleted %d resources and failed to delete %d; retrying those in %s", round, deleted, left, req.RetryPause)
		if err := pause(ctx, req.RetryPause); err != nil {
			stopped = err
			break
		}
		work = retries(failed)
	}

	allErrors := reportFailures(found.Targets, failed, collector)
	if stopped != nil {
		allErrors = multierror.Append(allErrors, stopped)
	}

	collector.Emit(reporting.NukeComplete{})

	return allErrors.ErrorOrNil()
}

// attempt is the identifiers of one resource type a round tries to delete.
type attempt struct {
	resource    NukeableResource
	identifiers []string
}

// failure is one identifier a round failed to delete.
type failure struct {
	resource NukeableResource
	result   NukeResult
}

// nukeRound tries every attempt once, keyed by Target.ID, and returns how many
// identifiers it deleted and which it failed to, keyed the same way. Targets run
// concurrently up to limit, except the ones marked Last, which run after the
// rest. It reports each deletion; a failure is reported once no round retries it.
func nukeRound(ctx context.Context, p Provider, targets []Target, work map[string][]attempt, req NukeRequest, limit int, collector *reporting.Collector) (int, map[string][]failure, error) {
	var mu sync.Mutex
	deleted := 0
	failed := make(map[string][]failure)
	var stopped *multierror.Error

	nukeTarget := func(target Target) {
		n, f, err := nukeOneTarget(ctx, p, target, work[target.ID], req, collector)
		mu.Lock()
		defer mu.Unlock()
		deleted += n
		if len(f) > 0 {
			failed[target.ID] = f
		}
		if err != nil {
			stopped = multierror.Append(stopped, err)
		}

		telemetry.TrackEvent(telemetry.EventContext{
			EventName: "Done nuking target",
		}, map[string]interface{}{
			"region":        target.label(),
			"resourceCount": len(work[target.ID]),
		})
	}

	eg := new(errgroup.Group)
	eg.SetLimit(limit)
	for _, target := range targets {
		if target.Last || len(work[target.ID]) == 0 {
			continue
		}
		eg.Go(func() error {
			nukeTarget(target)
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		stopped = multierror.Append(stopped, err)
	}

	for _, target := range targets {
		if target.Last && len(work[target.ID]) > 0 {
			nukeTarget(target)
		}
	}

	return deleted, failed, stopped.ErrorOrNil()
}

// retries turns a round's failures into the next round's work, keeping each
// target's resource types in the order the round tried them.
func retries(failed map[string][]failure) map[string][]attempt {
	work := make(map[string][]attempt, len(failed))
	for id, failures := range failed {
		for _, f := range failures {
			attempts := work[id]
			if n := len(attempts); n > 0 && attempts[n-1].resource == f.resource {
				attempts[n-1].identifiers = append(attempts[n-1].identifiers, f.result.Identifier)
				continue
			}
			work[id] = append(attempts, attempt{resource: f.resource, identifiers: []string{f.result.Identifier}})
		}
	}
	return work
}

// reportFailures reports what no round deleted and returns the run's errors:
// one per target and resource type, naming each identifier that failed with
// more than a warning.
func reportFailures(targets []Target, failed map[string][]failure, collector *reporting.Collector) *multierror.Error {
	var allErrors *multierror.Error
	for _, target := range targets {
		errs := make(map[NukeableResource]*multierror.Error)
		var order []NukeableResource
		for _, f := range failed[target.ID] {
			warning := util.IsWarningError(f.result.Error)
			collector.Emit(reporting.ResourceDeleted{
				ResourceType: f.resource.ResourceName(),
				Region:       target.label(),
				Identifier:   f.result.Identifier,
				Warning:      warning,
				Error:        f.result.Error.Error(),
			})
			if warning {
				continue
			}
			if _, ok := errs[f.resource]; !ok {
				order = append(order, f.resource)
			}
			errs[f.resource] = multierror.Append(errs[f.resource], fmt.Errorf("%s: %w", f.result.Identifier, f.result.Error))
		}
		for _, r := range order {
			allErrors = multierror.Append(allErrors, fmt.Errorf("[%s] %s: %w", target.label(), r.ResourceName(), errs[r]))
			telemetry.TrackEvent(telemetry.EventContext{
				EventName: fmt.Sprintf("error:Nuke:%s", r.ResourceName()),
			}, map[string]interface{}{"region": target.label()})
		}
	}
	return allErrors
}

// nukeOneTarget tries one target's attempts in order and returns how many
// identifiers it deleted and which it failed to. Every identifier is sent,
// including one IsNukable could not confirm: most AWS verifiers answer a
// successful dry run with an error, so filtering on it would skip deletable
// resources.
func nukeOneTarget(ctx context.Context, p Provider, target Target, work []attempt, req NukeRequest, collector *reporting.Collector) (int, []failure, error) {
	deleted := 0
	var failed []failure
	for _, a := range work {
		batches := util.Split(a.identifiers, a.resource.MaxBatchSize())
		for i, batch := range batches {
			// A cancelled run stops before its next batch, even one a pause
			// woke for.
			if err := ctx.Err(); err != nil {
				return deleted, failed, fmt.Errorf("[%s] %w", target.label(), err)
			}

			n, f, err := nukeBatch(ctx, a.resource, target, batch, collector)
			deleted += n
			failed = append(failed, f...)

			wait := time.Duration(0)
			if err != nil && rateLimited(p, err) {
				logging.Debug("Request limit reached. Waiting before making new requests")
				wait = req.ThrottlePause
			}
			if i != len(batches)-1 {
				wait += req.BatchPause
			}
			if wait == 0 {
				continue
			}
			if err := pause(ctx, wait); err != nil {
				return deleted, failed, fmt.Errorf("[%s] %w", target.label(), err)
			}
		}
	}
	return deleted, failed, nil
}

// nukeBatch deletes one batch and reports each identifier it deleted. It
// returns the failures, including every identifier of a batch that failed as a
// whole, such as one whose client never initialized, and Nuke's error.
func nukeBatch(ctx context.Context, r NukeableResource, target Target, batch []string, collector *reporting.Collector) (int, []failure, error) {
	collector.Emit(reporting.NukeProgress{
		ResourceType: r.ResourceName(),
		Region:       target.label(),
		BatchSize:    len(batch),
	})

	results, err := r.Nuke(ctx, batch)

	deleted := 0
	var failed []failure
	answered := make(map[string]bool, len(results))
	for _, result := range results {
		answered[result.Identifier] = true
		if result.Error != nil {
			failed = append(failed, failure{resource: r, result: result})
			continue
		}
		deleted++
		collector.Emit(reporting.ResourceDeleted{
			ResourceType: r.ResourceName(),
			Region:       target.label(),
			Identifier:   result.Identifier,
			Success:      true,
		})
	}
	if err == nil {
		return deleted, failed, nil
	}
	for _, id := range batch {
		if !answered[id] {
			failed = append(failed, failure{resource: r, result: NukeResult{Identifier: id, Error: err}})
		}
	}
	return deleted, failed, err
}
