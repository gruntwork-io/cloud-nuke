// Package clouddrivertest runs a stand-in cloud driver for tests: the test binary itself, started
// again as the driver, answers configure, list, get, update and delete from resources the test gives
// it.
package clouddrivertest

import (
	"bufio"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
)

const (
	fixtureEnv = "CLOUDDRIVERTEST_RESOURCES"
	// deletedEnv names a file the stand-in appends each ID it deletes to, one per line.
	deletedEnv = "CLOUDDRIVERTEST_DELETED"
	// updatedEnv names a file the stand-in appends each update to, as the ID, a space and the patch.
	updatedEnv = "CLOUDDRIVERTEST_UPDATED"
	// callsEnv names a file the stand-in appends each delete call to, as the IDs it asked for, one call
	// per line.
	callsEnv = "CLOUDDRIVERTEST_DELETE_CALLS"
	// typesEnv holds the types the stand-in describes, as JSON.
	typesEnv = "CLOUDDRIVERTEST_TYPES"
	// cloudEnv holds the cloud the stand-in says it serves.
	cloudEnv = "CLOUDDRIVERTEST_CLOUD"
	// disabledEnv holds the scopes the stand-in cannot list, each with its reason, as JSON.
	disabledEnv = "CLOUDDRIVERTEST_DISABLED"
	// scopesEnv holds the target's scopes the stand-in's scopes method lists, as JSON.
	scopesEnv = "CLOUDDRIVERTEST_SCOPES"
	// stoppedEnv names a file the stand-in appends a line to when its input closes.
	stoppedEnv = "CLOUDDRIVERTEST_STOPPED"
)

// UseScopes has the stand-in Use started list scopes as the target's, as the driver's scopes method
// does: on Google Cloud, global and the regions and zones Compute Engine lists, or global alone with
// the Compute Engine API off. Without it, the stand-in lists global and the scope of each resource it
// holds and each scope DisableScopes names, but other.
func UseScopes(t *testing.T, scopes ...string) {
	t.Helper()
	raw, err := json.Marshal(scopes)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(scopesEnv, string(raw))
}

// Stopped returns how many of the stand-ins started in the test stopped because their input closed.
func Stopped(t *testing.T) int {
	t.Helper()
	b, _ := os.ReadFile(os.Getenv(stoppedEnv))
	return len(strings.Fields(string(b)))
}

// DisableScopes has the stand-in Use started report each scope in reasons as disabled, for its reason,
// such as regionNotEnabled or notOffered, as the driver does a scope it cannot list a type in. A list
// sends nothing from such a scope, and a delete or get of a resource there fails with accessDenied. A
// list of "all" scopes covers these too.
func DisableScopes(t *testing.T, reasons map[string]string) {
	t.Helper()
	raw, err := json.Marshal(reasons)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(disabledEnv, string(raw))
}

// UseTypes has the stand-in Use started describe types when asked for its types.
func UseTypes(t *testing.T, types []clouddriver.Type) {
	t.Helper()
	raw, err := json.Marshal(types)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(typesEnv, string(raw))
}

// DeleteCalls returns the IDs each delete call asked for so far in the test, one call each, in order.
func DeleteCalls(t *testing.T) [][]string {
	t.Helper()
	b, _ := os.ReadFile(os.Getenv(callsEnv))
	var calls [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line != "" {
			calls = append(calls, strings.Fields(line))
		}
	}
	return calls
}

// Updated returns each update the stand-in took so far in the test, as the ID, a space and the patch.
func Updated(t *testing.T) []string {
	t.Helper()
	b, _ := os.ReadFile(os.Getenv(updatedEnv))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// Deleted returns the IDs the stand-in deleted so far in the test, in the order it deleted them.
func Deleted(t *testing.T) []string {
	t.Helper()
	b, _ := os.ReadFile(os.Getenv(deletedEnv))
	return strings.Fields(string(b))
}

// ServeIfAsked makes the test binary the stand-in driver when a test started it as one, and exits
// once its input closes. Call it first in TestMain.
func ServeIfAsked() {
	raw, ok := os.LookupEnv(fixtureEnv)
	if !ok {
		return
	}
	var resources []clouddriver.Resource
	_ = json.Unmarshal([]byte(raw), &resources)
	serve(resources)
	os.Exit(0)
}

// Use points cloud-nuke's driver for cloud at the stand-in, holding resources, for the test. Its
// configure says it serves cloud. A list answers the resources of its type in the scopes it names, and
// a get those with the IDs it names. A delete that names one ID twice fails whole with invalidParams,
// as the driver's does. Otherwise it fails every ID unless it allows cascades, which cloud-nuke always
// does, fails one whose expect differs from the resource's uid or creation time with expectMismatch,
// and fails a resource that is not deletable with notDeletable, as the driver does. It also fails an
// ID it does not hold, where the driver would answer alreadyGone, so a test sees the client send only
// IDs it listed. The end of a resource's ID picks other answers:
//
//   - "/unreadable" makes its scope one the list could not read, and is not listed;
//   - "/refused" fails its delete with dependencyViolation;
//   - "/gone" and "/scheduled" are answered alreadyGone and scheduled;
//   - "/unanswered" is left out of the delete's results;
//   - "/odd" is answered with a status the protocol does not define.
func Use(t *testing.T, cloud string, resources []clouddriver.Resource) {
	t.Helper()
	raw, err := json.Marshal(resources)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fixtureEnv, string(raw))
	t.Setenv(deletedEnv, filepath.Join(t.TempDir(), "deleted"))
	t.Setenv(updatedEnv, filepath.Join(t.TempDir(), "updated"))
	t.Setenv(callsEnv, filepath.Join(t.TempDir(), "calls"))
	t.Setenv(stoppedEnv, filepath.Join(t.TempDir(), "stopped"))
	t.Setenv(cloudEnv, cloud)
	t.Setenv(clouddriver.EnvVar(cloud), os.Args[0])
}

func serve(resources []clouddriver.Resource) {
	var disabled map[string]string
	_ = json.Unmarshal([]byte(os.Getenv(disabledEnv)), &disabled)
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil {
			continue
		}
		answer := func(result any) {
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "configure":
			answer(map[string]any{"cloud": os.Getenv(cloudEnv)})
		case "scopes":
			var names []string
			if json.Unmarshal([]byte(os.Getenv(scopesEnv)), &names) != nil {
				names = []string{"global"}
				for _, sc := range scopesOf(json.RawMessage(`"all"`), resources, disabled) {
					if sc != "global" && sc != "other" {
						names = append(names, sc)
					}
				}
			}
			scopes := []any{}
			for _, sc := range names {
				scopes = append(scopes, map[string]any{"scope": sc, "status": "ok"})
			}
			answer(map[string]any{"scopes": scopes})
		case "types":
			var types []clouddriver.Type
			_ = json.Unmarshal([]byte(os.Getenv(typesEnv)), &types)
			answer(map[string]any{"types": types})
		case "list":
			var p struct {
				Type              string          `json:"type"`
				Scopes            json.RawMessage `json:"scopes"`
				IncludeProperties bool            `json:"includeProperties"`
			}
			_ = json.Unmarshal(req.Params, &p)
			scopes := scopesOf(p.Scopes, resources, disabled)
			n := 0
			unread := map[string]bool{}
			for _, r := range resources {
				if r.Type != p.Type || !slices.Contains(scopes, r.Scope) || disabled[r.Scope] != "" {
					continue
				}
				if strings.HasSuffix(r.ID, "/unreadable") {
					unread[r.Scope] = true
					continue
				}
				n++
				// A resource carries its properties only when the list asks for them, as the driver's does.
				if !p.IncludeProperties {
					r.Properties = nil
				}
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "list.item", "params": map[string]any{"requestId": req.ID, "resource": r}})
			}
			var statuses []any
			for _, sc := range scopes {
				if reason := disabled[sc]; reason != "" {
					statuses = append(statuses, map[string]any{"scope": sc, "status": "disabled", "reason": reason})
					continue
				}
				if unread[sc] {
					statuses = append(statuses, map[string]any{"scope": sc, "status": "unknown", "error": map[string]any{"kind": "accessDenied", "message": "not authorized to list " + sc}})
					continue
				}
				statuses = append(statuses, map[string]any{"scope": sc, "status": "ok"})
			}
			answer(map[string]any{"count": n, "scopes": statuses})
		case "delete":
			var p struct {
				IDs             []json.RawMessage `json:"ids"`
				AllowCascade    bool              `json:"allowCascade"`
				LiftProtections bool              `json:"liftProtections"`
			}
			_ = json.Unmarshal(req.Params, &p)
			// The driver refuses a delete of more than 100 IDs whole.
			if len(p.IDs) > 100 {
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "a delete takes at most 100 ids"}})
				continue
			}
			byID := map[string]clouddriver.Resource{}
			for _, r := range resources {
				byID[r.ID] = r
			}
			fail := func(id, kind, message string) map[string]any {
				return map[string]any{"id": id, "status": "error", "error": map[string]any{"kind": kind, "message": message}}
			}
			// An entry is a bare id, or an id with what the tool expects of it.
			type entry struct {
				ID     string           `json:"id"`
				Expect *json.RawMessage `json:"expect"`
			}
			items := make([]entry, len(p.IDs))
			var asked []string
			for i, raw := range p.IDs {
				if json.Unmarshal(raw, &items[i].ID) != nil {
					_ = json.Unmarshal(raw, &items[i])
				}
				asked = append(asked, items[i].ID)
			}
			if f, err := os.OpenFile(os.Getenv(callsEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(strings.Join(asked, " ") + "\n")
				_ = f.Close()
			}
			// The driver refuses a delete that names one ID twice whole, before it deletes any.
			if twice := repeated(asked); twice != "" {
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": twice + " is given twice", "data": map[string]any{"kind": "invalidParams"}}})
				continue
			}
			var results []any
			for _, item := range items {
				id := item.ID
				r, held := byID[id]
				expect, empty := expectIn(item.Expect)
				switch {
				case empty:
					results = append(results, fail(id, "invalidParams", "an expect must name uid or createdAt"))
				case held && disabled[r.Scope] != "":
					results = append(results, fail(id, "accessDenied", "the driver cannot reach "+r.Scope))
				case !p.AllowCascade:
					results = append(results, fail(id, "cascadeNotAllowed", "deleting "+id+" takes its children"))
				case !held:
					results = append(results, fail(id, "invalidParams", "the stand-in holds no resource "+id))
				case !expect.matches(r):
					results = append(results, fail(id, "expectMismatch", id+" is another resource than the one expected"))
				case !r.Deletable && (!p.LiftProtections || !r.Liftable):
					results = append(results, fail(id, "notDeletable", id+" cannot be deleted"))
				case strings.HasSuffix(id, "/refused"):
					results = append(results, fail(id, "dependencyViolation", "something still uses "+id))
				case strings.HasSuffix(id, "/gone"):
					results = append(results, map[string]any{"id": id, "status": "alreadyGone"})
				case strings.HasSuffix(id, "/scheduled"):
					results = append(results, map[string]any{"id": id, "status": "scheduled"})
				case strings.HasSuffix(id, "/unanswered"):
				case strings.HasSuffix(id, "/odd"):
					results = append(results, map[string]any{"id": id, "status": "pending"})
				default:
					results = append(results, map[string]any{"id": id, "status": "deleted"})
					if f, err := os.OpenFile(os.Getenv(deletedEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
						_, _ = f.WriteString(id + "\n")
						_ = f.Close()
					}
				}
			}
			answer(map[string]any{"results": results})
		case "get":
			var p struct {
				IDs               []string `json:"ids"`
				IncludeProperties bool     `json:"includeProperties"`
			}
			_ = json.Unmarshal(req.Params, &p)
			read := []clouddriver.Resource{}
			failed := []any{}
			for _, id := range p.IDs {
				i := slices.IndexFunc(resources, func(r clouddriver.Resource) bool { return r.ID == id })
				if i < 0 {
					failed = append(failed, map[string]any{"id": id, "error": map[string]any{"kind": "notFound", "message": id + " does not exist"}})
					continue
				}
				r := resources[i]
				if disabled[r.Scope] != "" {
					failed = append(failed, map[string]any{"id": id, "error": map[string]any{"kind": "accessDenied", "message": "the driver cannot reach " + r.Scope}})
					continue
				}
				if !p.IncludeProperties {
					r.Properties = nil
				}
				read = append(read, r)
			}
			answer(map[string]any{"resources": read, "errors": failed})
		case "update":
			var p struct {
				ID     string           `json:"id"`
				Patch  json.RawMessage  `json:"patch"`
				Expect *json.RawMessage `json:"expect"`
			}
			_ = json.Unmarshal(req.Params, &p)
			var current clouddriver.Resource
			for _, r := range resources {
				if r.ID == p.ID {
					current = r
				}
			}
			if strings.HasSuffix(p.ID, "/unstampable") {
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "not allowed to tag " + p.ID, "data": map[string]any{"kind": "accessDenied"}}})
				continue
			}
			// "/map-tags" keeps its tags as a map, so it refuses a list of them with invalidParams, as
			// the driver does; "/map-tags-denied" refuses the list with accessDenied instead.
			var patch struct {
				Tags json.RawMessage `json:"Tags"`
			}
			_ = json.Unmarshal(p.Patch, &patch)
			if strings.HasPrefix(string(patch.Tags), "[") && (strings.HasSuffix(p.ID, "/map-tags") || strings.HasSuffix(p.ID, "/map-tags-denied")) {
				kind := map[bool]string{true: "invalidParams", false: "accessDenied"}[strings.HasSuffix(p.ID, "/map-tags")]
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "Tags is not a list", "data": map[string]any{"kind": kind}}})
				continue
			}
			if expect, empty := expectIn(p.Expect); empty || !expect.matches(current) {
				kind := map[bool]string{true: "invalidParams", false: "expectMismatch"}[empty]
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "refused", "data": map[string]any{"kind": kind}}})
				continue
			}
			if p.Expect != nil {
				p.Patch = append(append(p.Patch[:len(p.Patch):len(p.Patch)], " expect "...), *p.Expect...)
			}
			if f, err := os.OpenFile(os.Getenv(updatedEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(p.ID + " " + string(p.Patch) + "\n")
				_ = f.Close()
			}
			answer(map[string]any{"status": "updated"})
		default:
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unknown method " + req.Method}})
		}
	}
	if f, err := os.OpenFile(os.Getenv(stoppedEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = f.WriteString("stopped\n")
		_ = f.Close()
	}
}

// repeated is an ID ids holds twice, or "".
func repeated(ids []string) string {
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return id
		}
		seen[id] = true
	}
	return ""
}

// scopesOf reads a list's scopes: the names it gives, or, for "all", the scope of each resource the
// stand-in holds and each scope it reports disabled.
func scopesOf(raw json.RawMessage, resources []clouddriver.Resource, disabled map[string]string) []string {
	var scopes []string
	if json.Unmarshal(raw, &scopes) == nil {
		return scopes
	}
	for _, r := range resources {
		if !slices.Contains(scopes, r.Scope) {
			scopes = append(scopes, r.Scope)
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(disabled)) {
		if !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	return scopes
}

// expectation is what a tool expects of a resource it changes.
type expectation struct {
	UID       string `json:"uid"`
	CreatedAt string `json:"createdAt"`
}

// expectIn reads an expect, and says whether it was sent empty, which the driver refuses.
func expectIn(raw *json.RawMessage) (expectation, bool) {
	var e expectation
	if raw == nil {
		return e, false
	}
	_ = json.Unmarshal(*raw, &e)
	return e, e.UID == "" && e.CreatedAt == ""
}

// matches says whether r is still the resource e expects.
func (e expectation) matches(r clouddriver.Resource) bool {
	if e.UID != "" && e.UID != r.UID {
		return false
	}
	return e.CreatedAt == "" || r.CreatedAt != nil && e.CreatedAt == r.CreatedAt.UTC().Format(time.RFC3339)
}
