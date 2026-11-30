// Package clouddrivertest runs a stand-in cloud driver for tests: the test binary itself, started
// again as the driver, answers configure, list and delete from resources the test gives it.
package clouddrivertest

import (
	"bufio"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gruntwork-io/cloud-nuke/clouddriver"
)

const fixtureEnv = "CLOUDDRIVERTEST_RESOURCES"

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

// Use points cloud-nuke's driver for cloud at the stand-in, holding resources, for the test. A list
// answers the resources of its type in the scopes it names. A delete fails every ID unless it allows
// cascades, which cloud-nuke always does, and fails a resource that is not deletable with
// notDeletable, as the driver does. It also fails an ID it does not hold, where the driver would
// answer alreadyGone, so a test sees the client send only IDs it listed. The end of a resource's ID
// picks other answers:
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
	t.Setenv(clouddriver.EnvVar(cloud), os.Args[0])
}

func serve(resources []clouddriver.Resource) {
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
			answer(map[string]any{})
		case "list":
			var p struct {
				Type   string   `json:"type"`
				Scopes []string `json:"scopes"`
			}
			_ = json.Unmarshal(req.Params, &p)
			n := 0
			unread := map[string]bool{}
			for _, r := range resources {
				if r.Type != p.Type || !slices.Contains(p.Scopes, r.Scope) {
					continue
				}
				if strings.HasSuffix(r.ID, "/unreadable") {
					unread[r.Scope] = true
					continue
				}
				n++
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "list.item", "params": map[string]any{"request": req.ID, "resource": r}})
			}
			var scopes []any
			for _, sc := range p.Scopes {
				if unread[sc] {
					scopes = append(scopes, map[string]any{"scope": sc, "status": "unknown", "error": map[string]any{"kind": "accessDenied", "message": "not authorized to list " + sc}})
					continue
				}
				scopes = append(scopes, map[string]any{"scope": sc, "status": "ok"})
			}
			answer(map[string]any{"count": n, "scopes": scopes})
		case "delete":
			var p struct {
				IDs          []string `json:"ids"`
				AllowCascade bool     `json:"allowCascade"`
			}
			_ = json.Unmarshal(req.Params, &p)
			locked, held := map[string]bool{}, map[string]bool{}
			for _, r := range resources {
				locked[r.ID], held[r.ID] = !r.Deletable, true
			}
			fail := func(id, kind, message string) map[string]any {
				return map[string]any{"id": id, "status": "error", "error": map[string]any{"kind": kind, "message": message}}
			}
			var results []any
			for _, id := range p.IDs {
				switch {
				case !p.AllowCascade:
					results = append(results, fail(id, "cascadeNotAllowed", "deleting "+id+" takes its children"))
				case !held[id]:
					results = append(results, fail(id, "invalidParams", "the stand-in holds no resource "+id))
				case locked[id]:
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
				}
			}
			answer(map[string]any{"results": results})
		default:
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unknown method " + req.Method}})
		}
	}
}
