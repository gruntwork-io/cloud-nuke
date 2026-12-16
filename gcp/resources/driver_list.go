package resources

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/logging"
)

// zoneName matches a zone, such as us-central1-a, as opposed to a region or a multi-region such as
// us, as the GCP driver tells them apart.
var zoneName = regexp.MustCompile(`^[a-z]+(-[a-z]+)+\d+-[a-z]$`)

// scopeMatchesLocationFilter reports whether a resource in the driver's scope survives the --region
// filter. A zone matches itself or its region, as a Compute Engine instance does; a region, a
// multi-region such as us, or global matches only itself, so --region us keeps nothing in us-central1.
func scopeMatchesLocationFilter(cfg GcpConfig, scope string) bool {
	if zoneName.MatchString(scope) {
		return zoneMatchesLocationFilter(cfg, scope)
	}
	return cfg.MatchesLocationFilter(scope)
}

// otherScope is the scope a list names, with the Compute Engine API off, for every region and zone
// the driver could not learn.
const otherScope = "other"

// keepsScope reports whether a scope a list reports may hold a resource the run takes: one --region
// keeps, or any when the location is read from a property, since such a resource may be in any scope.
// The scope other may hold any location, the ones --region names among them, so every run keeps it.
func (o driverOptions) keepsScope(filter GcpConfig) func(scope string) bool {
	return func(scope string) bool {
		return scope == otherScope || o.locationProp != "" || scopeMatchesLocationFilter(filter, scope)
	}
}

// APIDisabledError is a list that found the Google API serving a type off in the project wherever the
// run looked, as cloud-nuke's own code finds it when its first call fails with SERVICE_DISABLED. The
// run passes over it unless the user named the type.
type APIDisabledError struct {
	DriverType string
}

func (e APIDisabledError) Error() string {
	return fmt.Sprintf("the Google API that serves %s is off in this project", e.DriverType)
}

// judgeScopes says how a list of typ went in the scopes keeps holds, as cloud-nuke's own code for Cloud
// Run services and Artifact Registry repositories says it of their locations. A scope the driver could
// not read is left with a warning, and fails the type only when the driver read none. A type the
// driver read in no scope and found its API off in, the scope other among them, is an
// APIDisabledError. A disabled scope that may hold resources is warned of; one where Google does not
// offer the type is not, nor any scope keeps leaves out.
func judgeScopes(typ string, scopes []clouddriver.Scope, keeps func(scope string) bool) error {
	read := 0
	var unread []clouddriver.Scope
	hidden := map[string][]string{}
	for _, sc := range scopes {
		if !keeps(sc.Scope) {
			if sc.Status != "ok" {
				logging.Debugf("[cloud driver] did not list %s in %s, which this run leaves out (%s %s)", typ, sc.Scope, sc.Status, sc.Reason)
			}
			continue
		}
		switch {
		case sc.Status == "ok":
			read++
		case sc.Unread():
			logging.Debugf("[cloud driver] could not list %s in %s: %v", typ, sc.Scope, scopeError(sc))
			unread = append(unread, sc)
		case sc.Reason == "notOffered":
			logging.Debugf("[cloud driver] did not list %s in %s (%s)", typ, sc.Scope, sc.Reason)
		default:
			hidden[sc.Reason] = append(hidden[sc.Reason], placeOf(sc.Scope))
		}
	}
	if read == 0 && len(unread) > 0 {
		last := unread[len(unread)-1]
		return fmt.Errorf("the cloud driver could not read %s in any of the %d locations this run asks for, the last failure in %s: %w", typ, len(unread), last.Scope, scopeError(last))
	}
	if read == 0 && len(hidden["apiDisabled"]) > 0 {
		return APIDisabledError{DriverType: typ}
	}
	if len(unread) > 0 {
		where := make([]string, len(unread))
		for i, sc := range unread {
			where[i] = sc.Scope
		}
		logging.Warnf("[cloud driver] could not list %s in %d of %d locations (%s), so any there are left alone", typ, len(unread), read+len(unread), strings.Join(where, ", "))
	}
	for _, reason := range slices.Sorted(maps.Keys(hidden)) {
		logging.Warnf("[cloud driver] could not list %s in %s (%s); any there are left alone", typ, strings.Join(hidden[reason], ", "), reason)
	}
	return nil
}

// placeOf names scope for a person: the scope other as the locations it stands for.
func placeOf(scope string) string {
	if scope == otherScope {
		return "other locations"
	}
	return scope
}

// scopeError is why the driver could not read sc, which a status the client does not know may not say.
func scopeError(sc clouddriver.Scope) error {
	if sc.Error == nil {
		return fmt.Errorf("its status is %s", sc.Status)
	}
	return sc.Error
}

// deletable reports whether the driver says one can be deleted, logging why not when it cannot.
func deletable(one clouddriver.Resource) bool {
	switch {
	case one.ReadError != nil:
		logging.Warnf("Skipping %s: the cloud driver could not read it: %v", one.NativeID, one.ReadError)
	case !one.Deletable:
		logging.Debugf("Skipping %s: %s", one.NativeID, one.NotDeletableReason)
	default:
		return true
	}
	return false
}
