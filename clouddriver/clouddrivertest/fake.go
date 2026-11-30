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
// answers the resources of its type in the scopes it names.
// A resource whose ID ends in "/refused" fails its delete with dependencyViolation.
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
			for _, r := range resources {
				if r.Type == p.Type && slices.Contains(p.Scopes, r.Scope) {
					n++
					_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "list.item", "params": map[string]any{"request": req.ID, "resource": r}})
				}
			}
			answer(map[string]any{"count": n, "scopes": []any{}})
		case "delete":
			var p struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(req.Params, &p)
			var results []any
			for _, id := range p.IDs {
				if strings.HasSuffix(id, "/refused") {
					results = append(results, map[string]any{"id": id, "status": "error", "error": map[string]any{"kind": "dependencyViolation", "message": "something still uses " + id}})
					continue
				}
				results = append(results, map[string]any{"id": id, "status": "deleted"})
			}
			answer(map[string]any{"results": results})
		default:
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unknown method " + req.Method}})
		}
	}
}
