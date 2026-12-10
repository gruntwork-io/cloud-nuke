package clouddriver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/gruntwork-io/cloud-nuke/logging"
)

// Type is one resource type the driver describes.
type Type struct {
	// Type is the driver's name for it, such as AWS::EC2::VPC or compute.googleapis.com/Network.
	Type string `json:"type"`
	// ScopeKinds are the kinds of scope its resources live in: global, region or zone.
	ScopeKinds []string `json:"scopeKinds"`
	Methods    []string `json:"methods"`
	// Sources holds, by field, such as createdAt, where its resources get that field; a field left
	// out is one the type never reports.
	Sources map[string]json.RawMessage `json:"sources"`
	// Taggable reports whether its resources carry tags, or labels on Google Cloud.
	Taggable bool `json:"taggable"`
}

// Types describes every type the driver knows. The driver's types do not change while it runs, so
// it is asked once.
func (d *Client) Types(ctx context.Context) ([]Type, error) {
	d.typesOnce.Do(func() {
		var result struct {
			Types []Type `json:"types"`
		}
		if err := d.call(ctx, "types", map[string]any{}, &result); err != nil {
			d.typesErr = fmt.Errorf("asking the cloud driver for its types: %w", err)
		}
		d.types = result.Types
	})
	return d.types, d.typesErr
}

// ListsAndDeletes reports whether the driver can both list t's resources and delete them.
func (t Type) ListsAndDeletes() bool {
	return slices.Contains(t.Methods, "list") && slices.Contains(t.Methods, "delete")
}

// Dated reports whether t's resources report when they were made.
func (t Type) Dated() bool {
	_, ok := t.Sources["createdAt"]
	return ok
}

// Updates reports whether the driver can change t's resources.
func (t Type) Updates() bool { return slices.Contains(t.Methods, "update") }

// Global reports whether t's resources live only in the driver's global scope.
func (t Type) Global() bool { return len(t.ScopeKinds) == 1 && t.ScopeKinds[0] == "global" }

// Names are cloud-nuke's names for t as a resource type of its own: its --resource-type and its
// config key. AWS::EC2::ClientVpnEndpoint is ec2-client-vpn-endpoint and EC2ClientVpnEndpoint;
// compute.googleapis.com/Disk is gcp-compute-disk and GcpComputeDisk. A name in
// neither shape gives "", "".
func (t Type) Names() (resourceType, configKey string) {
	if parts := strings.Split(t.Type, "::"); len(parts) == 3 {
		return kebab(parts[1]) + "-" + kebab(parts[2]), parts[1] + parts[2]
	}
	host, kind, ok := strings.Cut(t.Type, "/")
	service, _, _ := strings.Cut(host, ".")
	if !ok || service == "" || kind == "" || !strings.HasSuffix(host, ".googleapis.com") {
		return "", ""
	}
	title := []rune(service)
	title[0] = unicode.ToUpper(title[0])
	return "gcp-" + kebab(service) + "-" + kebab(kind), "Gcp" + string(title) + kind
}

// spellings rewrites AWS's spellings that hold a one-letter word, so kebab keeps each whole. No
// splitting rule can: IoT's T joins the word before it and FSx's F the word after.
var spellings = strings.NewReplacer("IoT", "Iot", "FSx", "Fsx", "OAuth", "Oauth", "IPv", "Ipv", "OTel", "Otel", "AuthZ", "Authz")

// kebab writes a CamelCase word in lower case, a hyphen before each word it holds: ClientVpnEndpoint
// is client-vpn-endpoint, VPCEndpoint is vpc-endpoint, ApiGatewayV2 is api-gateway-v2 and IoTTopicRule
// is iot-topic-rule.
func kebab(s string) string {
	r := []rune(strings.ReplaceAll(spellings.Replace(s), "_", "-"))
	var b strings.Builder
	for i, c := range r {
		if i > 0 && unicode.IsUpper(c) {
			prev := r[i-1]
			endsAcronym := unicode.IsUpper(prev) && i+1 < len(r) && unicode.IsLower(r[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || endsAcronym {
				b.WriteByte('-')
			}
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}

// Generic picks the types that become cloud-nuke resource types of their own: each the driver
// lists and deletes, whose resources carry tags, that covered does not hold. A type without tags is
// left out, since the exclusion tag cannot protect its resources and many such types are parts of
// another resource, such as a route in a route table. A type whose name or config key another type
// already has, as taken reports for cloud-nuke's own types, is left out with a warning.
func Generic(types []Type, covered map[string]bool, taken func(resourceType, configKey string) bool) []Type {
	seen := map[string]bool{}
	var out []Type
	for _, t := range types {
		if !t.ListsAndDeletes() || !t.Taggable || covered[t.Type] {
			continue
		}
		name, key := t.Names()
		if name == "" {
			logging.Warnf("[cloud driver] leaving out %s: cloud-nuke cannot name a type of that shape", t.Type)
			continue
		}
		if taken(name, key) || seen[name] || seen[key] {
			logging.Warnf("[cloud driver] leaving out %s: another type already has its name %s or config key %s", t.Type, name, key)
			continue
		}
		seen[name], seen[key] = true, true
		out = append(out, t)
	}
	return out
}

// ConfigKeys are the config keys of types, as Names gives them.
func ConfigKeys(types []Type) []string {
	keys := make([]string, len(types))
	for i, t := range types {
		_, keys[i] = t.Names()
	}
	return keys
}

// typesCache holds a client's answer to types.
type typesCache struct {
	typesOnce sync.Once
	types     []Type
	typesErr  error
}
