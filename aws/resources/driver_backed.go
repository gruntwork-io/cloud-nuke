package resources

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
)

// DriverBackedOption changes how a driver-backed resource type matches cloud-nuke's own code for it.
type DriverBackedOption func(*driverOptions)

type driverOptions struct {
	byName     bool
	identProps []string
	identSep   string
	joinedName bool
	// namedBy are the rules by which a resource another type names is left out.
	namedBy   []namedBy
	nameTag   string
	nameOrTag bool
	noName    bool
	nameProp  string
	// nameTrim are the prefixes a name read at nameProp loses.
	nameTrim  []string
	firstSeen bool
	// firstSeenOnly ages by the first-seen tag even a resource the driver dates.
	firstSeenOnly bool
	// firstSeenFromNextRun leaves out a resource the run stamps first, as cloud-nuke's own ECS code
	// does; firstSeenFromNextRunWhenTimed does so only when the config sets a time filter.
	firstSeenFromNextRun          bool
	firstSeenFromNextRunWhenTimed bool
	timeProp                      string
	// alsoList are more driver types whose resources the type lists, reports and deletes as its own.
	alsoList []string
	// defaultOnly reads a run's default_only for an EC2 type; defaultProp names the resource's own
	// property that says it is a default, and byVPC that a default is one in a default VPC, which it
	// names by reference, or by its property at vpcProp when that is set.
	defaultOnly  func(config.Config) bool
	defaultProp  string
	skipDefaults bool
	byVPC        bool
	vpcProp      string
	// usedBy are the driver types whose resources, by referencing one, keep it from being listed.
	usedBy          []string
	global          bool
	skipUndeletable bool
	lift            bool
	// also are the driver types whose resources that reference one being deleted go first.
	also []string
	// alsoAs holds, for a type o.also lists, the cloud-nuke type as which the run would delete its
	// resources itself, so that only those go first.
	alsoAs map[string]alsoAs
	// alsoVia names, for a type o.also lists, the properties by which one of its resources must name
	// a resource being deleted to be deleted first; any reference counts for a type it leaves out.
	alsoVia map[string][]string
	// alsoAll are the driver types whose resources in the region all go before a delete.
	alsoAll []string
	// deepest names, for a type o.also lists, the number property by which its resources go, the
	// highest first.
	deepest map[string]string
	// oneAtATime holds the types o.also lists whose resources go one at a time for each resource being
	// deleted.
	oneAtATime map[string]bool
	// before are the resources of other types that hold a value one being deleted holds, which go
	// first; after those that hold a value a deleted one held, which go once it is gone.
	before, after []match
	// unset are the properties a delete first removes from the resources that hold a value one being
	// deleted holds.
	unset []unset
	// tagsFrom, when set, gives a resource the tags of the resource of another type it names.
	tagsFrom *tagsFrom
	// cascade, when set, leaves out a resource whose delete takes one the run keeps.
	cascade *cascadeKept
	// keep holds each rule a resource's properties must meet to be listed.
	keep []func(clouddriver.Resource) bool
	// namesFrom, when set, names a resource by the resources of another type that name it.
	namesFrom *namesFrom
	// noCreated dates a resource by timeProp alone, never by the creation time the driver reports;
	// timeSince names the first driver release that reports timeProp.
	noCreated bool
	timeSince string
	// refuse holds the rules by which a delete fails a resource without sending it to the driver.
	refuse []refusal
}

// namesFrom is what NamesFromReferencing names a resource by.
type namesFrom struct {
	driverType, property, prefix string
	unnamed                      func(config.Config) bool
}

// includeProperties reports whether a list must ask for each resource's properties, which an option reads.
func (o driverOptions) includeProperties() bool {
	return o.nameProp != "" || len(o.keep) > 0 || len(o.identProps) > 0 || o.firstSeen || o.timeProp != "" || o.defaultProp != "" || o.vpcProp != "" ||
		len(o.before) > 0 || len(o.after) > 0 || len(o.unset) > 0 || o.tagsFrom != nil || o.cascade != nil ||
		slices.ContainsFunc(o.refuse, func(r refusal) bool { return r.ours != "" })
}

// AlsoList lists each of driverTypes too, as resources of the same cloud-nuke type, as cloud-nuke's
// own code lists Cloud Map's private DNS, public DNS and HTTP namespaces as one type.
func AlsoList(driverTypes ...string) DriverBackedOption {
	return func(o *driverOptions) { o.alsoList = append(o.alsoList, driverTypes...) }
}

// DefaultsBy has a run whose config sets default_only for the type, as defaults-aws does, keep only
// resources whose property at path is true, as cloud-nuke's own code keeps only a region's default
// VPC; any other run leaves them out when skipNormally is set, as it leaves out default subnets.
func DefaultsBy(flag func(config.Config) bool, path string, skipNormally bool) DriverBackedOption {
	return func(o *driverOptions) { o.defaultOnly, o.defaultProp, o.skipDefaults = flag, path, skipNormally }
}

// DefaultsByVPC has a run whose config sets default_only for the type keep only resources that name
// a default VPC, as cloud-nuke's own code keeps only NAT gateways in one. A resource names its VPC by
// a reference, or, given path, by its property at path, for a type whose VPC the driver does not
// count as a reference, as cloud-nuke's own code keeps only network interfaces whose VpcId is a
// default VPC's.
func DefaultsByVPC(flag func(config.Config) bool, path ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.defaultOnly, o.byVPC = flag, true
		if len(path) > 0 {
			o.vpcProp = path[0]
		}
	}
}

// inDefaultVPC says whether one names a VPC of defaults: by its property at o.vpcProp, when set,
// else by a reference.
func (o driverOptions) inDefaultVPC(one clouddriver.Resource, defaults map[string]bool) bool {
	if o.vpcProp != "" {
		v, _ := one.Property(o.vpcProp).(string)
		return v != "" && defaults[v]
	}
	return slices.ContainsFunc(one.References, func(ref clouddriver.Reference) bool { return defaults[ref.ID] })
}

// TimeFromProperty dates a resource by the time at path in its description when it has one, else by
// its creation time, as cloud-nuke's own code dates a secret by its last access.
func TimeFromProperty(path string) DriverBackedOption {
	return func(o *driverOptions) { o.timeProp = path }
}

// propertyTime reads a time at path in one's description: RFC 3339 text, or seconds or milliseconds
// since 1970.
func propertyTime(one clouddriver.Resource, path string) *time.Time {
	switch v := one.Property(path).(type) {
	case string:
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return &t
		}
	case float64:
		t := time.Unix(int64(v), 0)
		if v > 1e11 {
			t = time.UnixMilli(int64(v))
		}
		return &t
	}
	return nil
}

// IdentifyByProperty has the report show each resource by properties of it, joined by ":", as
// cloud-nuke's own code reports a key pair by its KeyPairId. The delete still goes to the driver's ID.
func IdentifyByProperty(paths ...string) DriverBackedOption {
	return func(o *driverOptions) { o.identProps = paths }
}

// NoName has the config's names_regex see an empty name, as cloud-nuke's own code names a type it
// reads no name for, such as an EBS snapshot.
func NoName() DriverBackedOption { return func(o *driverOptions) { o.noName = true } }

// JoinedIdentity reports each resource by properties of it joined by sep, and has the config's
// names_regex match the same, as cloud-nuke's own code reports an EventBridge rule as bus|rule.
func JoinedIdentity(sep string, paths ...string) DriverBackedOption {
	return func(o *driverOptions) { o.identProps, o.identSep, o.joinedName = paths, sep, true }
}

// SkipTypeWhenSet leaves out a resource of driverType, one AlsoList lists, whose property at path
// holds anything, as cloud-nuke's own code leaves out an ElastiCache cluster a replication group
// holds, which the group's delete takes.
func SkipTypeWhenSet(driverType, path string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool { return r.Type != driverType || !isSet(r.Property(path)) })
	}
}

// isSet says whether v, a property's value, holds anything: it is neither missing nor an empty
// string, list or object.
func isSet(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

type namedBy struct{ driverType, path, condPath, condValue string }

// SkipWhenNamedBy leaves out a resource whose cloud identifier a resource of driverType in the same
// region holds at path, among those whose property at condPath is condValue, as cloud-nuke's own code
// leaves out a DHCP options set a default VPC uses.
func SkipWhenNamedBy(driverType, path, condPath, condValue string) DriverBackedOption {
	return func(o *driverOptions) { o.namedBy = append(o.namedBy, namedBy{driverType, path, condPath, condValue}) }
}

// NameFromTagOrName has the config's names_regex match the value of the tag key, or the resource's
// name when it has no such tag, as cloud-nuke's own code names a network firewall.
func NameFromTagOrName(key string) DriverBackedOption {
	return func(o *driverOptions) { o.nameTag, o.nameOrTag = key, true }
}

// SkipWhenMatches leaves out a resource whose property at path matches pattern, as cloud-nuke's own
// code leaves out the roles AWS reserves.
func SkipWhenMatches(path, pattern string) DriverBackedOption {
	re := regexp.MustCompile(pattern)
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool {
			v, ok := r.Property(path).(string)
			return !ok || !re.MatchString(v)
		})
	}
}

// SkipWhenSet leaves out a resource whose property at path holds anything, as cloud-nuke's own code
// leaves out an ACM certificate something still uses.
func SkipWhenSet(path string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool { return !isSet(r.Property(path)) })
	}
}

// SkipWhenReferencedBy leaves out a resource that a resource of driverType in the same region
// references, as cloud-nuke's own code leaves out a firewall policy a firewall still uses.
func SkipWhenReferencedBy(driverType string) DriverBackedOption {
	return func(o *driverOptions) { o.usedBy = append(o.usedBy, driverType) }
}

// FirstSeenAge dates a resource the driver reports no creation time for by its first-seen tag,
// stamping the tag through the driver on the run that first sees it, as cloud-nuke's own code does
// for a type AWS does not date. With --exclude-first-seen, such a resource has no age.
func FirstSeenAge() DriverBackedOption { return func(o *driverOptions) { o.firstSeen = true } }

// FirstSeenAgeOnly ages a resource by its first-seen tag as FirstSeenAge does, even when the driver
// reports when it was made, as cloud-nuke's own code ages a VPC endpoint by the tag though AWS
// reports when the endpoint was made.
func FirstSeenAgeOnly() DriverBackedOption {
	return func(o *driverOptions) { o.firstSeen, o.firstSeenOnly = true, true }
}

// FirstSeenAgeFromNextRun ages a resource as FirstSeenAge does, but leaves out of the run one it
// first sees there, whatever the filters, as cloud-nuke's own code leaves out a new ECS cluster.
func FirstSeenAgeFromNextRun() DriverBackedOption {
	return func(o *driverOptions) { o.firstSeen, o.firstSeenFromNextRun = true, true }
}

// NameFromProperty has the config's names_regex match a property of the resource, a dotted path in
// the cloud's own description of it, as cloud-nuke's own code matches an ACM certificate's
// DomainName, less the first of prefixes it starts with, as cloud-nuke's own code matches an OIDC
// provider's URL with no https:// where the driver reports one.
func NameFromProperty(path string, prefixes ...string) DriverBackedOption {
	return func(o *driverOptions) { o.nameProp, o.nameTrim = path, prefixes }
}

// OnlyWhen lists a resource only when the property at path holds one of values, as cloud-nuke's own
// code lists only a Grafana workspace whose Status is ACTIVE.
func OnlyWhen(path string, values ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool { return slices.Contains(values, fmt.Sprint(r.Property(path))) })
	}
}

// SkipWhen leaves out a resource whose property at path holds one of values, as cloud-nuke's own
// code leaves out what AWS manages.
func SkipWhen(path string, values ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool { return !slices.Contains(values, fmt.Sprint(r.Property(path))) })
	}
}

// AlsoDelete has a delete first delete, through the driver, every resource of driverType in the
// region that references one being deleted, as cloud-nuke's own code releases an instance's Elastic
// IPs before it terminates the instance. A failure there is logged, and the delete goes on; should
// it fail too, its error names what was not deleted first.
func AlsoDelete(driverType string) DriverBackedOption {
	return func(o *driverOptions) { o.also = append(o.also, driverType) }
}

// AlsoDeleteNamedBy is AlsoDelete for the resources of driverType that name one being deleted by one
// of properties only, as cloud-nuke's own code revokes the rules of other security groups that name a
// group it deletes, by SourceSecurityGroupId, and leaves that group's own rules, which its GroupId names.
func AlsoDeleteNamedBy(driverType string, properties ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.also = append(o.also, driverType)
		if o.alsoVia == nil {
			o.alsoVia = map[string][]string{}
		}
		o.alsoVia[driverType] = properties
	}
}

// alsoAs is the cloud-nuke type as which AlsoDeleteAs has the run judge a resource: its name, the
// config section it reads, and the options it is registered with.
type alsoAs struct {
	resourceType string
	section      func(config.Config) config.ResourceType
	opts         driverOptions
}

// AlsoDeleteAs is AlsoDelete for only the resources of driverType that the run would delete as the
// cloud-nuke type as, registered with opts, as cloud-nuke's own code releases an instance's Elastic
// IPs before it terminates the instance. One is left, and the delete goes on, when the run does not
// select as, when as's config section's rules leave it out, on the name, time and tags opts read, its
// cloud-nuke-excluded tag among them, or a rule opts holds leaves it out, or when a refusal opts holds
// fails it, as AWS refuses cloud-nuke's own release of an address associated with an instance outside
// a default VPC. The selection and the section are those the type's last list saw.
func AlsoDeleteAs(driverType string, as AwsResource, opts ...DriverBackedOption) DriverBackedOption {
	var asOpts driverOptions
	for _, opt := range opts {
		opt(&asOpts)
	}
	return func(o *driverOptions) {
		o.also = append(o.also, driverType)
		if o.alsoAs == nil {
			o.alsoAs = map[string]alsoAs{}
		}
		o.alsoAs[driverType] = alsoAs{as.ResourceName(), as.GetAndSetResourceConfig, asOpts}
	}
}

// AlsoDeleteAllOf has a delete first delete, through the driver, every resource of driverType in the
// region, as cloud-nuke's own code removes every Macie member account before it disables Macie. It is
// for a type whose resources do not reference the one being deleted, which AlsoDelete cannot find. A
// failure there is logged, and the delete goes on; should it fail too, its error names what was not
// deleted first.
func AlsoDeleteAllOf(driverType string) DriverBackedOption {
	return func(o *driverOptions) { o.alsoAll = append(o.alsoAll, driverType) }
}

// match is a rule by which the resources of driverType go with one being deleted: those whose
// property at theirs holds a value it holds at ours, other than one spare finds.
type match struct {
	driverType, theirs, ours string
	spare                    func(dependent, deleted clouddriver.Resource) bool
}

// AlsoDeleteMatching has a delete first delete, through the driver, each resource of driverType in
// the region whose property at theirs holds a value one being deleted holds at ours, as cloud-nuke's
// own code deregisters the AMIs that use an EBS snapshot before it deletes the snapshot. It is for
// resources that name the one being deleted by a value the driver does not count as a reference, or
// that may reference other resources of its type too, as an alias record names another zone. Either
// path may pass through lists. A resource that spare finds, given it and the one it matched, is left.
// A failure there is logged, and the delete goes on; should it fail too, its error names what was not
// deleted first.
func AlsoDeleteMatching(driverType, theirs, ours string, spare ...func(dependent, deleted clouddriver.Resource) bool) DriverBackedOption {
	return func(o *driverOptions) {
		o.before = append(o.before, match{driverType, theirs, ours, anyOf(spare)})
	}
}

// ThenDelete has a delete then delete, through the driver, each resource of driverType in the region
// whose property at theirs holds a value one it deleted held at ours, as cloud-nuke's own code
// deletes an AMI's snapshots once it deregisters the AMI. One that a resource of the deleted one's
// type still holds is left, as a snapshot another AMI uses, and nothing is deleted when the driver
// could not read one of that type, which may hold it. Either path may pass through lists. A failure
// there is logged, and the delete's own result stands.
func ThenDelete(driverType, theirs, ours string) DriverBackedOption {
	return func(o *driverOptions) { o.after = append(o.after, match{driverType, theirs, ours, anyOf(nil)}) }
}

// anyOf says whether any of rules finds a dependent, so none finds it when there are none.
func anyOf(rules []func(dependent, deleted clouddriver.Resource) bool) func(dependent, deleted clouddriver.Resource) bool {
	return func(dependent, deleted clouddriver.Resource) bool {
		return slices.ContainsFunc(rules, func(rule func(dependent, deleted clouddriver.Resource) bool) bool { return rule(dependent, deleted) })
	}
}

// ZoneApexRecord says whether record is the NS or the SOA record at the apex of zone, which Route 53
// made with the zone and deletes only with it, so cloud-nuke's own code leaves both.
func ZoneApexRecord(record, zone clouddriver.Resource) bool {
	name := func(r clouddriver.Resource) string {
		s, _ := r.Property("Name").(string)
		return strings.TrimSuffix(s, ".")
	}
	typ := record.Property("Type")
	return (typ == "NS" || typ == "SOA") && strings.EqualFold(name(record), name(zone))
}

// unset is a top-level property a delete first removes from each resource of types that holds there
// a value one being deleted holds at ours.
type unset struct {
	property, ours string
	types          []string
}

// AlsoUnset has a delete first remove, through the driver, the top-level property from each resource
// of types in the region that holds there a value one being deleted holds at ours, as cloud-nuke's
// own code removes a policy as the permissions boundary of each user and role it bounds, which the
// driver does not count as a reference. It reads every resource of types. A failure there is logged,
// and the delete goes on; should it fail too, its error names what was not cleared first.
func AlsoUnset(property, ours string, types ...string) DriverBackedOption {
	return func(o *driverOptions) { o.unset = append(o.unset, unset{property, ours, types}) }
}

// DeepestFirst has a delete take the resources of driverType that AlsoDelete deletes first in order
// of the number at path, the highest first, each depth in calls of its own, as cloud-nuke's own code
// has AWS delete an IPAM's pools child before parent: a pool names its source pool by no reference
// the driver reads, but its PoolDepth counts the pools above it. One with no number there goes last.
func DeepestFirst(driverType, path string) DriverBackedOption {
	return func(o *driverOptions) {
		if o.deepest == nil {
			o.deepest = map[string]string{}
		}
		o.deepest[driverType] = path
	}
}

// OneAtATime has AlsoDelete delete the resources of driverType one at a time for each resource being
// deleted, each call holding at most one that goes with a given one, as EKS deletes a cluster's
// Fargate profiles one at a time.
func OneAtATime(driverType string) DriverBackedOption {
	return func(o *driverOptions) {
		if o.oneAtATime == nil {
			o.oneAtATime = map[string]bool{}
		}
		o.oneAtATime[driverType] = true
	}
}

// onePerTarget splits round into calls that each hold at most one resource that goes with a given
// resource being deleted, as goesWith names them, keeping round's order.
func onePerTarget(round []clouddriver.Resource, goesWith map[string][]string) [][]clouddriver.Resource {
	var calls [][]clouddriver.Resource
	var taken []map[string]bool
	for _, r := range round {
		i := slices.IndexFunc(taken, func(in map[string]bool) bool {
			return !slices.ContainsFunc(goesWith[r.ID], func(t string) bool { return in[t] })
		})
		if i < 0 {
			calls, taken = append(calls, nil), append(taken, map[string]bool{})
			i = len(calls) - 1
		}
		calls[i] = append(calls[i], r)
		for _, t := range goesWith[r.ID] {
			taken[i][t] = true
		}
	}
	return calls
}

// byDepth splits found by the number at path, the highest first, or leaves it whole when path is
// empty. One with no number there goes last.
func byDepth(found []clouddriver.Resource, path string) [][]clouddriver.Resource {
	if path == "" {
		return [][]clouddriver.Resource{found}
	}
	groups := map[float64][]clouddriver.Resource{}
	for _, r := range found {
		depth := math.Inf(-1)
		if v := propertyValues(r, path); len(v) == 1 {
			if n, err := strconv.ParseFloat(v[0], 64); err == nil {
				depth = n
			}
		}
		groups[depth] = append(groups[depth], r)
	}
	var out [][]clouddriver.Resource
	for _, depth := range slices.Backward(slices.Sorted(maps.Keys(groups))) {
		out = append(out, groups[depth])
	}
	return out
}

// tagsFrom is the resource TagsFromParent takes a resource's tags from: the one of parentType it
// names at path.
type tagsFrom struct{ parentType, path string }

// TagsFromParent gives each resource the tags of the resource of parentType in its region that it
// names at path, by a reference or by that one's identifier or name, under its own tags, as
// cloud-nuke's own code filters a Lambda layer version on the tags of its AWS::Lambda::Layer. Every
// rule and filter then sees those tags. A resource whose parent the driver did not list, or could not
// read, is left out with a warning, since no tag rule can judge it.
func TagsFromParent(parentType, path string) DriverBackedOption {
	return func(o *driverOptions) { o.tagsFrom = &tagsFrom{parentType, path} }
}

// parents indexes the resources of o.tagsFrom's type in region by driver ID, identifier and name, or
// is nil when o takes no tags from another type.
func (o driverOptions) parents(ctx context.Context, d *clouddriver.Client, region string) (map[string]clouddriver.Resource, error) {
	if o.tagsFrom == nil {
		return nil, nil
	}
	found, err := listIn(ctx, d, o.tagsFrom.parentType, region, false)
	if err != nil {
		return nil, fmt.Errorf("the cloud driver could not read %s in %s to take their tags: %w", o.tagsFrom.parentType, region, err)
	}
	out := map[string]clouddriver.Resource{}
	for _, r := range found {
		for _, key := range []string{r.Name, r.NativeID, r.ID} {
			if key != "" {
				out[key] = r
			}
		}
	}
	return out, nil
}

// parentOf is the resource of parents one names at o.tagsFrom's path, by a reference there, else by
// the value there.
func (o driverOptions) parentOf(one clouddriver.Resource, parents map[string]clouddriver.Resource) (clouddriver.Resource, bool) {
	for _, ref := range one.References {
		if p, ok := parents[ref.ID]; ok && ref.Property == o.tagsFrom.path {
			return p, true
		}
	}
	for _, v := range propertyValues(one, o.tagsFrom.path) {
		if p, ok := parents[v]; ok && v != "" {
			return p, true
		}
	}
	return clouddriver.Resource{}, false
}

// cascadeKept is what SkipWhenCascadeKept judges a resource by: the resource of driverType named
// prefix and the resource's property at path, which the run deletes only when it selects
// resourceType and that resource passes the rules of the config section section picks, dated by its
// property at timePath when it has one there.
type cascadeKept struct {
	driverType, prefix, path, resourceType, timePath string
	section                                          func(config.Config) config.ResourceType
}

// SkipWhenCascadeKept leaves out a resource whose delete AWS cascades to the resource of driverType
// named prefix and the resource's property at path, unless the run deletes that one too: the run
// selects cascade's type, which --resource-type and --exclude-resource-type may leave out, and that
// one passes every rule of cascade's config section, its name, time and tags, dated by its property
// at timePath, else by its creation time, as cascade's type dates it. AWS deletes a key pair's private
// key, which it keeps in the Systems Manager parameter /ec2/keypair/<KeyPairId>, with the key pair,
// where cloud-nuke's own code leaves the parameter. The rule runs last, on what every other rule
// keeps, and a resource whose cascade the driver could not read or list is left out with a warning.
func SkipWhenCascadeKept(driverType, prefix, path string, cascade AwsResource, timePath string) DriverBackedOption {
	return func(o *driverOptions) {
		o.cascade = &cascadeKept{driverType, prefix, path, cascade.ResourceName(), timePath, cascade.GetAndSetResourceConfig}
	}
}

// selectionKey is the context key under which a run keeps which of cloud-nuke's resource types it
// deletes.
type selectionKey struct{}

// WithSelection returns ctx for a run that deletes the resource types selects reports, as
// --resource-type and --exclude-resource-type pick them, so a type can tell whether the run deletes
// another.
func WithSelection(ctx context.Context, selects func(resourceType string) bool) context.Context {
	return context.WithValue(ctx, selectionKey{}, selects)
}

// selected reports whether the run ctx belongs to deletes resourceType. A run that does not say
// deletes none, so a rule that needs another type deleted keeps what it guards.
func selected(ctx context.Context, resourceType string) bool {
	selects, ok := ctx.Value(selectionKey{}).(func(string) bool)
	return ok && selects(resourceType)
}

// cascaded indexes the resources of o.cascade's type in region by name and identifier, or is nil
// when o has no cascade rule.
func (o driverOptions) cascaded(ctx context.Context, d *clouddriver.Client, region string) (map[string]clouddriver.Resource, error) {
	if o.cascade == nil {
		return nil, nil
	}
	found, err := listIn(ctx, d, o.cascade.driverType, region, o.cascade.timePath != "")
	if err != nil {
		return nil, fmt.Errorf("the cloud driver could not read %s in %s to see what deletes take with them: %w", o.cascade.driverType, region, err)
	}
	out := map[string]clouddriver.Resource{}
	for _, r := range found {
		for _, key := range []string{r.Name, r.NativeID} {
			if key != "" {
				out[key] = r
			}
		}
	}
	return out, nil
}

// keptResource is a resource a list keeps, and the identifier the run reports it by.
type keptResource struct {
	one   clouddriver.Resource
	ident string
}

// lazily returns get's answer, which it asks for on the first call only.
func lazily[T any](get func() (T, error)) func() (T, error) {
	var (
		asked bool
		v     T
		err   error
	)
	return func() (T, error) {
		if !asked {
			v, err = get()
			asked = true
		}
		return v, err
	}
}

// withoutKeptCascades is kept, which every other rule keeps, less each resource whose delete takes one
// of o.cascade's type that the run keeps: when the run does not select that type, as deletes says,
// or section's rules leave the one out. It lists that type in region last, and only when kept holds a
// resource, so a run that keeps none reads nothing more. When the driver cannot list it, a resource
// whose delete may take one is left out with a warning, and the others stay.
func (o driverOptions) withoutKeptCascades(ctx context.Context, d *clouddriver.Client, region string, kept []keptResource, section config.ResourceType, deletes bool) []keptResource {
	cascaded, err := o.cascaded(ctx, d, region)
	return slices.DeleteFunc(kept, func(k keptResource) bool {
		if err != nil {
			if !slices.ContainsFunc(propertyValues(k.one, o.cascade.path), func(v string) bool { return v != "" }) {
				return false
			}
			logging.Warnf("Skipping %s: %v", k.ident, err)
			return true
		}
		why, unread := o.keptCascade(k.one, cascaded, section, deletes)
		switch {
		case unread:
			logging.Warnf("Skipping %s: %s", k.ident, why)
		case why != "":
			logging.Debugf("Skipping %s: %s", k.ident, why)
		}
		return why != ""
	})
}

// keptCascade says why one is left out when its delete takes a resource of cascaded that the run
// keeps, since it does not delete that type, as deletes says, or section's rules leave the resource
// out, or that the driver could not read, which unread then reports; why is "" when there is none.
func (o driverOptions) keptCascade(one clouddriver.Resource, cascaded map[string]clouddriver.Resource, section config.ResourceType, deletes bool) (why string, unread bool) {
	for _, v := range propertyValues(one, o.cascade.path) {
		dep, ok := cascaded[o.cascade.prefix+v]
		if !ok || v == "" {
			continue
		}
		name := cmp.Or(dep.Name, dep.NativeID)
		if dep.ReadError != nil {
			return fmt.Sprintf("its delete takes %s, which the cloud driver could not read: %v", name, dep.ReadError), true
		}
		if !deletes {
			return fmt.Sprintf("its delete takes %s, and the run does not delete %s", name, o.cascade.resourceType), false
		}
		tags := dep.Tags
		if tags == nil {
			tags = map[string]string{}
		}
		at := dep.CreatedAt
		if t := propertyTime(dep, o.cascade.timePath); o.cascade.timePath != "" && t != nil {
			at = t
		}
		if !section.ShouldInclude(config.ResourceValue{Name: aws.String(name), Time: at, Tags: tags}) {
			return fmt.Sprintf("its delete takes %s, which the run keeps", name), false
		}
	}
	return "", false
}

// SkipWhenTagged leaves out a resource whose tag key holds one of values, as cloud-nuke's own code
// leaves out an AMI AWS manages, or, given no values, that carries the tag key whatever its value, as
// cloud-nuke's own code leaves out an EBS snapshot AWS Backup made, which carries
// aws:backup:source-resource.
func SkipWhenTagged(key string, values ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool {
			v, ok := r.Tags[key]
			return !ok || len(values) > 0 && !slices.Contains(values, v)
		})
	}
}

// LiftProtections has the delete turn off the protections the driver can lift first, as cloud-nuke's
// own code turns off an RDS cluster's deletion protection. A resource whose protection the driver
// cannot lift is listed, and its delete fails.
func LiftProtections() DriverBackedOption { return func(o *driverOptions) { o.lift = true } }

// Global lists the type in the driver's global scope, as cloud-nuke lists a type that lives in no
// region, such as a Route 53 CIDR collection, once for the account.
func Global() DriverBackedOption { return func(o *driverOptions) { o.global = true } }

// IdentifyByName has the report show each resource by its name, as cloud-nuke's own code does for a
// type the driver identifies by ARN, such as a CloudFormation stack. The delete still goes to the
// driver's ID.
func IdentifyByName() DriverBackedOption { return func(o *driverOptions) { o.byName = true } }

// NameFromTag has the config's names_regex match the value of the tag key, as cloud-nuke's own code
// does for an egress-only internet gateway, which it names by its Name tag.
func NameFromTag(key string) DriverBackedOption {
	return func(o *driverOptions) { o.nameTag = key }
}

// SkipUndeletable leaves out a resource the driver says AWS refuses to delete, as cloud-nuke's own
// code leaves out a default parameter group, or where its own delete only warns, as for a config
// recorder only Control Tower may delete. Without it, such a resource is listed, and its delete
// fails, as a termination-protected stack's does through cloud-nuke's own code.
func SkipUndeletable() DriverBackedOption { return func(o *driverOptions) { o.skipUndeletable = true } }

// NamesFromReferencing has the config's names_regex match the names of the resources of driverType
// in the same region whose property holds a resource's cloud identifier, or an ARN that ends in it,
// each with and without prefix, as cloud-nuke's own code matches a KMS key, a multi-Region replica
// among them, by the aliases whose TargetKeyId names it: every name must pass the exclude rules, and
// one the include rules. A resource no such resource names is left out, unless unnamed finds its
// flag set in the run's config, as include_unaliased_keys is for a key; the name rules then pass it.
func NamesFromReferencing(driverType, property, prefix string, unnamed func(config.Config) bool) DriverBackedOption {
	return func(o *driverOptions) { o.namesFrom = &namesFrom{driverType, property, prefix, unnamed} }
}

// passesNames applies cfg's name rules to names, each with and without prefix: every one must pass
// the exclude rules, and, when there are include rules, one must pass them.
func passesNames(cfg config.ResourceType, names []string, prefix string) bool {
	var all []string
	for _, n := range names {
		all = append(all, n)
		if bare, ok := strings.CutPrefix(n, prefix); ok && prefix != "" {
			all = append(all, bare)
		}
	}
	for _, n := range all {
		if !config.ShouldInclude(&n, nil, cfg.ExcludeRule.NamesRegExp) {
			return false
		}
	}
	return len(cfg.IncludeRule.NamesRegExp) == 0 || slices.ContainsFunc(all, func(n string) bool {
		return config.ShouldInclude(&n, cfg.IncludeRule.NamesRegExp, nil)
	})
}

// referrerNames holds, by cloud identifier, the names of the resources of o.namesFrom's type in region
// whose property names each resource, or nil when o takes no names from another type. The value read
// there may be an ARN, which names the resource by the identifier its last part holds. Matching the
// value, rather than a reference, names a KMS replica key, which an alias's reference counts as a key
// of another type.
func (o driverOptions) referrerNames(ctx context.Context, d *clouddriver.Client, region string) (map[string][]string, error) {
	n := o.namesFrom
	if n == nil {
		return nil, nil
	}
	found, err := listIn(ctx, d, n.driverType, region, true)
	if err != nil {
		return nil, fmt.Errorf("the cloud driver could not read %s in %s to see what it names: %w", n.driverType, region, err)
	}
	out := map[string][]string{}
	for _, r := range found {
		// A name the run cannot read may be one an exclude rule protects, so the type fails instead.
		if r.ReadError != nil {
			return nil, fmt.Errorf("the cloud driver could not read %s %s to see what it names: %w", n.driverType, r.NativeID, r.ReadError)
		}
		for _, v := range propertyValues(r, n.property) {
			if strings.HasPrefix(v, "arn:") {
				v = v[strings.LastIndex(v, "/")+1:]
			}
			if v != "" {
				out[v] = append(out[v], cmp.Or(r.Name, r.NativeID))
			}
		}
	}
	return out, nil
}

// DriverBacked returns r, or, when CLOUD_NUKE_DRIVER_AWS names a cloud driver, a resource of r's
// name, batch size and config section that lists and deletes driverType through the driver. The
// report shows the identifiers cloud-nuke's own code shows, and the config's filters still decide
// what is deleted, on the name, creation time and tags the driver reports.
func DriverBacked(r AwsResource, driverType string, opts ...DriverBackedOption) AwsResource {
	path := clouddriver.Path("aws")
	if path == "" {
		return r
	}
	var o driverOptions
	for _, opt := range opts {
		opt(&o)
	}
	st := &driverState{}
	defaultOnly, unnamed := false, false
	// cascadeSection is the section whose rules say what a cascade must not take, and asSections, by
	// driver type, those by which the run would delete what goes first as a type of its own.
	var cascadeSection config.ResourceType
	asSections := map[string]config.ResourceType{}
	configGetter := r.GetAndSetResourceConfig
	if o.defaultOnly != nil || o.namesFrom != nil && o.namesFrom.unnamed != nil || o.cascade != nil || len(o.alsoAs) > 0 {
		configGetter = func(c config.Config) config.ResourceType {
			defaultOnly = o.defaultOnly != nil && o.defaultOnly(c)
			unnamed = o.namesFrom != nil && o.namesFrom.unnamed != nil && o.namesFrom.unnamed(c)
			if o.cascade != nil {
				cascadeSection = o.cascade.section(c)
			}
			for typ, as := range o.alsoAs {
				asSections[typ] = as.section(c)
			}
			return r.GetAndSetResourceConfig(c)
		}
	}
	return &driverResource{AwsResourceAdapter: &AwsResourceAdapter[*clouddriver.Client]{Resource: &resource.Resource[*clouddriver.Client]{
		ResourceTypeName: r.ResourceName(),
		// The driver takes at most 100 IDs in one delete and refuses a larger call whole.
		BatchSize: min(r.MaxBatchSize(), 100),
		InitClient: WrapAwsInitClient(func(res *resource.Resource[*clouddriver.Client], cfg aws.Config) {
			res.Scope.Region = cfg.Region
			if o.global {
				res.Scope.Region = "global"
			}
			ctx := context.Background()
			// Each attempt sets the outcome, so a later Init that succeeds clears an earlier failure.
			account, err := driverAccount(ctx, cfg)
			if err == nil {
				res.Client, err = clouddriver.Open(ctx, path, account)
			}
			res.InitializationError = err
		}),
		ConfigGetter: configGetter,
		Lister: awsLister(func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
			// A new listing starts afresh what the deletes that follow list, and judges again what they
			// delete first as a type of its own.
			st.lists.reset()
			st.judge(o.keepsFor(ctx, asSections))
			var found []clouddriver.Resource
			for _, typ := range append([]string{driverType}, o.alsoList...) {
				more, err := listIn(ctx, d, typ, scope.Region, o.includeProperties())
				if err != nil {
					return nil, fmt.Errorf("the cloud driver could not read %s in %s: %w", typ, scope.Region, err)
				}
				found = append(found, more...)
			}
			// What another type tells of these is listed only once a resource the rules before it keep
			// needs it, so a region with none of the type's resources lists nothing more.
			parents := lazily(func() (map[string]clouddriver.Resource, error) { return o.parents(ctx, d, scope.Region) })
			named := lazily(func() (map[string]bool, error) { return o.named(ctx, d, scope.Region) })
			used := lazily(func() (map[string]bool, error) { return o.referenced(ctx, d, scope.Region) })
			defaultVPCs := lazily(func() (map[string]bool, error) { return defaultVPCsIn(ctx, d, scope.Region) })
			names := lazily(func() (map[string][]string, error) { return o.referrerNames(ctx, d, scope.Region) })
			var kept []keptResource
			// timed says whether the driver reported o.timeProp for any of untimedCount resources, which
			// it must for a type that ages by that alone.
			timed, untimedCount := false, 0
			for _, one := range found {
				ident := one.NativeID
				// No filter can judge a resource whose name and tags are unknown, and the driver
				// will not delete it, so it is left out where a person sees why.
				if one.ReadError != nil {
					logging.Warnf("Skipping %s: the cloud driver could not read it: %v", ident, one.ReadError)
					continue
				}
				if !one.Deletable && o.skipUndeletable && (!o.lift || !one.Liftable) {
					logging.Debugf("Skipping %s: %s", ident, one.NotDeletableReason)
					continue
				}
				if o.tagsFrom != nil {
					parents, err := parents()
					if err != nil {
						return nil, err
					}
					parent, ok := o.parentOf(one, parents)
					if !ok {
						logging.Warnf("Skipping %s: its tags are those of the %s its %s names, which the cloud driver did not list", ident, o.tagsFrom.parentType, o.tagsFrom.path)
						continue
					}
					if parent.ReadError != nil {
						logging.Warnf("Skipping %s: its tags are those of %s, which the cloud driver could not read: %v", ident, parent.ID, parent.ReadError)
						continue
					}
					tags := maps.Clone(parent.Tags)
					if tags == nil {
						tags = map[string]string{}
					}
					maps.Copy(tags, one.Tags)
					one.Tags = tags
				}
				if slices.ContainsFunc(o.keep, func(keep func(clouddriver.Resource) bool) bool { return !keep(one) }) {
					continue
				}
				if o.defaultProp != "" {
					v := one.Property(o.defaultProp)
					if v == nil {
						logging.Warnf("Skipping %s: the cloud driver did not report whether it is a default (%s)", ident, o.defaultProp)
						continue
					}
					isDefault := v == true
					if defaultOnly && !isDefault || !defaultOnly && o.skipDefaults && isDefault {
						continue
					}
				}
				if len(o.namedBy) > 0 {
					named, err := named()
					if err != nil {
						return nil, err
					}
					if named[one.NativeID] {
						logging.Debugf("Skipping %s: a resource the run keeps names it", ident)
						continue
					}
				}
				if len(o.usedBy) > 0 {
					used, err := used()
					if err != nil {
						return nil, err
					}
					if used[one.ID] {
						logging.Debugf("Skipping %s: another resource still uses it", ident)
						continue
					}
				}
				if o.byVPC && defaultOnly {
					defaults, err := defaultVPCs()
					if err != nil {
						return nil, err
					}
					if !o.inDefaultVPC(one, defaults) {
						continue
					}
				}
				rules := cfg
				if o.namesFrom != nil {
					names, err := names()
					if err != nil {
						return nil, err
					}
					own := names[one.NativeID]
					if len(own) == 0 && !unnamed {
						logging.Debugf("Skipping %s: no %s names it", ident, o.namesFrom.driverType)
						continue
					}
					if len(own) > 0 && !passesNames(cfg, own, o.namesFrom.prefix) {
						continue
					}
					// Its names are judged, so the other rules run on its time and tags alone.
					rules.IncludeRule.NamesRegExp, rules.ExcludeRule.NamesRegExp = nil, nil
				}
				switch {
				case o.byName:
					ident = one.Name
				case len(o.identProps) > 0:
					ident = o.joined(one)
				}
				at := o.dated(one)
				if o.noCreated && o.timeProp != "" {
					timed = timed || at != nil
					untimedCount++
				}
				if at == nil && o.firstSeen {
					// A resource the config leaves out by name or tag is never changed by the run, as on
					// cloud-nuke's own code.
					if !passesNameAndTagRules(rules, aws.String(o.name(one)), one.Tags) {
						continue
					}
					var stamped bool
					var err error
					at, stamped, err = firstSeen(ctx, d, one)
					if err != nil {
						// cloud-nuke's own code fails the list here; the run leaves this one out instead.
						logging.Warnf("Skipping %s: %v", ident, err)
						continue
					}
					if stamped && (o.firstSeenFromNextRun || o.firstSeenFromNextRunWhenTimed && cfg.HasTimeFilter()) {
						logging.Debugf("Skipping %s: first seen this run", ident)
						continue
					}
				}
				if !rules.ShouldInclude(config.ResourceValue{Name: aws.String(o.name(one)), Time: at, Tags: one.Tags}) {
					continue
				}
				kept = append(kept, keptResource{one, ident})
			}
			if !timed && untimedCount > 0 && o.timeSince != "" && cfg.HasTimeFilter() {
				o.sayUntimed(d, r.ResourceName(), scope.Region, untimedCount)
			}
			if o.cascade != nil && len(kept) > 0 {
				kept = o.withoutKeptCascades(ctx, d, scope.Region, kept, cascadeSection, selected(ctx, o.cascade.resourceType))
			}
			var keep []*string
			for _, k := range kept {
				st.known.Put(k.ident, k.one)
				keep = append(keep, aws.String(k.ident))
			}
			return keep, nil
		}),
		Nuker: o.refusing(st, o.nuker(st, driverType)),
	}}}
}

// awsLister is list, with an error that reads as an AWS error, as awsError says.
func awsLister(list func(context.Context, *clouddriver.Client, resource.Scope, config.ResourceType) ([]*string, error)) func(context.Context, *clouddriver.Client, resource.Scope, config.ResourceType) ([]*string, error) {
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
		ids, err := list(ctx, d, scope, cfg)
		return ids, awsError(err, deleteLimit{})
	}
}

// awsError is err, an error a driver call answered, as cloud-nuke's AWS error checks read it, for a
// delete whose call had limit to finish, or none for one that had none or for any other call. A delete
// the limit ended once AWS had it, timedOut, says what cloud-nuke's own code says of a wait that ran
// out: where the limit warns, what an AWS SDK waiter says, which warns, and else that it was not
// deleted in time, which fails; either way a later round sends it again. One the limit ended before
// the driver started it, cancelled, fails as any other error. Any other driver error reads as an AWS
// API error: a throttle as ThrottlingException, so the run pauses; else under the AWS code the driver
// read, so a code cloud-nuke's own code warns of, such as DependencyViolation, warns, and one it
// fails on, such as TrafficPolicyInUse or DeleteConflict, fails, whatever kind the driver sorted it
// into; and with no code, a dependency as DependencyViolation, which warns, and any other under its
// kind. An error the driver did not sort, nil among them, stays as it is.
func awsError(err error, limit deleteLimit) error {
	var e *clouddriver.Error
	if !errors.As(err, &e) || e == nil {
		return err
	}
	if e.Kind == "timedOut" && limit.after > 0 {
		if limit.warns {
			return fmt.Errorf("exceeded max wait time of %s: %w", limit.after, err)
		}
		return &driverAPIError{err: fmt.Errorf("not deleted within %s: %w", limit.after, err), code: e.Kind, message: e.Message}
	}
	code := e.CloudCode
	switch {
	case e.Kind == "throttled":
		code = "ThrottlingException"
	case code != "":
	case e.Kind == "dependencyViolation":
		code = "DependencyViolation"
	default:
		code = e.Kind
	}
	return &driverAPIError{err: err, code: code, message: e.Message}
}

// driverAPIError is a driver's error as smithy.APIError, the AWS API error cloud-nuke's error checks,
// such as util.IsWarningError, read. It says what err says.
type driverAPIError struct {
	err           error
	code, message string
}

func (e *driverAPIError) Error() string                 { return e.err.Error() }
func (e *driverAPIError) Unwrap() error                 { return e.err }
func (e *driverAPIError) ErrorCode() string             { return e.code }
func (e *driverAPIError) ErrorMessage() string          { return e.message }
func (e *driverAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

// driverResource is a resource type DriverBacked made.
type driverResource struct {
	*AwsResourceAdapter[*clouddriver.Client]
}

// name is what the config's names_regex matches for one: the value of the tag o names, if o names
// one; else its name; else, for a type with no name of its own, its identifier, as cloud-nuke's own
// code names such a type.
func (o driverOptions) name(one clouddriver.Resource) string {
	switch {
	case o.noName:
		return ""
	case o.joinedName:
		return o.joined(one)
	case o.nameTag != "" && (!o.nameOrTag || one.Tags[o.nameTag] != ""):
		return one.Tags[o.nameTag]
	case o.nameProp != "":
		v, _ := one.Property(o.nameProp).(string)
		for _, prefix := range o.nameTrim {
			if bare, ok := strings.CutPrefix(v, prefix); ok {
				return bare
			}
		}
		return v
	case one.Name != "":
		return one.Name
	default:
		return one.NativeID
	}
}

var (
	accountMu sync.Mutex
	accounts  = map[string]string{}
	// driverAccount finds the account the driver is configured for; a test stands in for STS.
	driverAccount = accountOf
)

// accountOf is the account cfg's credentials belong to, which the driver is configured for. Every
// region's config carries the same credentials, so it is asked once.
func accountOf(ctx context.Context, cfg aws.Config) (string, error) {
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return "", fmt.Errorf("reading AWS credentials for the cloud driver: %w", err)
	}
	accountMu.Lock()
	defer accountMu.Unlock()
	if a, ok := accounts[creds.AccessKeyID]; ok {
		return a, nil
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("finding the AWS account for the cloud driver: %w", err)
	}
	accounts[creds.AccessKeyID] = aws.ToString(out.Account)
	return accounts[creds.AccessKeyID], nil
}

// driverState is what a driver-backed type keeps between its list and its deletes.
type driverState struct {
	known clouddriver.IDs
	lists roundLists
	mu    sync.Mutex
	// keeps holds, for each type AlsoDeleteAs names, why the run keeps one of its resources, or "" when
	// the run deletes it, as the last list judged the run.
	keeps map[string]func(clouddriver.Resource) string
}

// judge records keeps, which say what the run keeps of each type AlsoDeleteAs names.
func (st *driverState) judge(keeps map[string]func(clouddriver.Resource) string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.keeps = keeps
}

// kept says why the run keeps r, of a type AlsoDeleteAs names, or "" when it deletes it. Before any
// list has judged the run, it keeps every one.
func (st *driverState) kept(r clouddriver.Resource) string {
	st.mu.Lock()
	keeps, ok := st.keeps[r.Type]
	st.mu.Unlock()
	if !ok {
		return "no list of the run has judged it"
	}
	return keeps(r)
}

// keepsFor returns, for each type o.alsoAs names, why the run ctx belongs to keeps one of its
// resources, given the config sections the run reads for each, or "" when it deletes it: the run
// does not select the type as which it would delete it, or that type's rules leave it out.
func (o driverOptions) keepsFor(ctx context.Context, sections map[string]config.ResourceType) map[string]func(clouddriver.Resource) string {
	excludeFirstSeen, _ := util.GetBoolFromContext(ctx, util.ExcludeFirstSeenTagKey)
	keeps := map[string]func(clouddriver.Resource) string{}
	for typ, as := range o.alsoAs {
		deletes, section := selected(ctx, as.resourceType), sections[typ]
		keeps[typ] = func(r clouddriver.Resource) string {
			switch {
			case !deletes:
				return fmt.Sprintf("the run does not delete %s", as.resourceType)
			case slices.ContainsFunc(as.opts.keep, func(keep func(clouddriver.Resource) bool) bool { return !keep(r) }),
				!section.ShouldInclude(config.ResourceValue{Name: aws.String(as.opts.name(r)), Time: as.opts.seen(r, excludeFirstSeen), Tags: r.Tags}):
				return fmt.Sprintf("the rules of %s leave it out", as.resourceType)
			}
			return ""
		}
	}
	return keeps
}

// dated is when one was made, as the run reads it before any first-seen tag: by o.timeProp when one
// has a time there, else by the creation time the driver reports, unless o reads no creation time.
func (o driverOptions) dated(one clouddriver.Resource) *time.Time {
	at := one.CreatedAt
	if o.noCreated {
		at = nil
	}
	if o.timeProp != "" {
		if t := propertyTime(one, o.timeProp); t != nil {
			at = t
		}
	}
	if o.firstSeenOnly {
		at = nil
	}
	return at
}

// seen is one's age as a list reads it, without stamping a first-seen tag: as dated says, else, for a
// type that ages by the tag, by a tag it already carries, unless excludeFirstSeen. One with neither
// has no age.
func (o driverOptions) seen(one clouddriver.Resource, excludeFirstSeen bool) *time.Time {
	at := o.dated(one)
	if at != nil || !o.firstSeen || excludeFirstSeen {
		return at
	}
	v, ok := one.Tags[util.FirstSeenTagKey]
	if !ok {
		return nil
	}
	t, err := util.ParseTimestamp(aws.String(v))
	if err != nil {
		return nil
	}
	return t
}

// roundLists holds what one round of deletes listed of each type, so the round's batches read each
// type once. A round sends each identifier once, so a batch that sends one again starts the next
// round, which lists afresh, as does a new listing of the type.
type roundLists struct {
	mu    sync.Mutex
	sent  map[string]bool
	found map[listKey][]clouddriver.Resource
}

type listKey struct{ typ, region string }

// reset forgets every list.
func (l *roundLists) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sent, l.found = nil, nil
}

// begin starts a batch of identifiers, and a new round when one of them was sent before.
func (l *roundLists) begin(identifiers []*string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent == nil || slices.ContainsFunc(identifiers, func(id *string) bool { return l.sent[aws.ToString(id)] }) {
		l.sent, l.found = map[string]bool{}, map[listKey][]clouddriver.Resource{}
	}
	for _, id := range identifiers {
		l.sent[aws.ToString(id)] = true
	}
}

// list lists typ in region once a round, with properties when properties is set, which is the same
// for every list of typ a type's deletes make. A list that fails is not kept, so a later batch tries
// again.
func (l *roundLists) list(ctx context.Context, d *clouddriver.Client, typ, region string, properties bool) ([]clouddriver.Resource, error) {
	key := listKey{typ, region}
	l.mu.Lock()
	found, ok := l.found[key]
	l.mu.Unlock()
	if ok {
		return found, nil
	}
	found, err := listIn(ctx, d, typ, region, properties)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.found == nil {
		l.found = map[listKey][]clouddriver.Resource{}
	}
	l.found[key] = found
	return found, nil
}

// drop forgets the resources with the driver IDs in gone, which the round deleted, so a later batch
// does not send them again.
func (l *roundLists) drop(gone map[string]bool) {
	if len(gone) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, found := range l.found {
		l.found[key] = slices.DeleteFunc(slices.Clone(found), func(r clouddriver.Resource) bool { return gone[r.ID] })
	}
}

// listIn lists typ in region through d, with each resource's properties when properties is set. It
// fails when the driver could not read the region, which may hold resources the list did not send.
// The driver lists nothing in a disabled region: one where AWS does not offer the type holds nothing,
// so only debug output says so; any other, such as a region where Cloud Control does not serve the
// type, may hold resources the run cannot see, so a person is told.
func listIn(ctx context.Context, d *clouddriver.Client, typ, region string, properties bool) ([]clouddriver.Resource, error) {
	return listFrom(ctx, d, typ, []string{region}, properties)
}

// listFrom lists typ in scopes, region names or "all", as listIn lists it in one region, and fails
// when the driver could not read any of them.
func listFrom(ctx context.Context, d *clouddriver.Client, typ string, scopes any, properties bool) ([]clouddriver.Resource, error) {
	found, every, err := d.List(ctx, typ, scopes, properties)
	if err != nil {
		return nil, err
	}
	for _, sc := range every {
		switch {
		case sc.Unread():
			return nil, sc.Error
		case sc.Status != "disabled":
		case sc.Reason == "notOffered":
			logging.Debugf("[cloud driver] did not list %s in %s (%s)", typ, sc.Scope, sc.Reason)
		default:
			logging.Warnf("[cloud driver] could not list %s in %s (%s); any there are left alone", typ, sc.Scope, sc.Reason)
		}
	}
	return found, nil
}

// nuker deletes what the run selected through the driver, as deleter does, and has each failure read
// as an AWS error, as awsError says.
func (o driverOptions) nuker(st *driverState, driverType string) resource.NukerFunc[*clouddriver.Client] {
	nuke := o.deleter(st, driverType)
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, resourceType string, identifiers []*string) []resource.NukeResult {
		results := nuke(ctx, d, scope, resourceType, identifiers)
		for i, res := range results {
			results[i].Error = awsError(res.Error, deleteLimits[st.known.Listed(res.Identifier).Type])
		}
		return results
	}
}

// deleter deletes what the run selected through the driver. First go every resource of each type
// o.alsoAll names, the resources of each type o.also names that reference those selected, and those
// o.before matches, and o.unset clears what those selected name. Nothing goes first for one the driver
// will refuse to delete. A selected resource whose delete fails names what of that was not done. What
// o.after matches to the ones deleted goes last.
func (o driverOptions) deleter(st *driverState, driverType string) resource.NukerFunc[*clouddriver.Client] {
	// The type's own resources go first, then those of each type AlsoList names, in its order.
	nuke := st.known.NukerWith(func(typ string) clouddriver.DeleteOptions {
		return clouddriver.DeleteOptions{Lift: o.lift, Timeout: deleteLimits[typ].after}
	}, append([]string{driverType}, o.alsoList...)...)
	if len(o.also) == 0 && len(o.alsoAll) == 0 && len(o.before) == 0 && len(o.after) == 0 && len(o.unset) == 0 {
		return nuke
	}
	props := o.passProperties(driverType)
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, resourceType string, identifiers []*string) []resource.NukeResult {
		st.lists.begin(identifiers)
		p := &pass{d: d, region: scope.Region, lists: &st.lists, props: props, causes: map[string][]string{}, kept: st.kept}
		var listed []clouddriver.Resource
		for _, ident := range identifiers {
			r := st.known.Listed(aws.ToString(ident))
			if r.ID == "" || slices.ContainsFunc(listed, func(l clouddriver.Resource) bool { return l.ID == r.ID }) {
				continue
			}
			if !r.Deletable && (!o.lift || !r.Liftable) {
				logging.Debugf("Deleting nothing first for %s: the cloud driver will refuse its delete: %s", r.ID, r.NotDeletableReason)
				continue
			}
			listed = append(listed, r)
		}
		if len(listed) > 0 {
			for _, typ := range o.alsoAll {
				p.deleteAll(ctx, typ, listed)
			}
			if len(o.also) > 0 {
				p.deleteReferencing(ctx, o, listed)
			}
			for _, m := range o.before {
				p.deleteMatching(ctx, m, listed, nil)
			}
			for _, u := range o.unset {
				p.unsetFrom(ctx, u, listed)
			}
		}
		results := nuke(ctx, d, scope, resourceType, identifiers)
		var deleted []clouddriver.Resource
		gone := map[string]bool{}
		for i, res := range results {
			r := st.known.Listed(res.Identifier)
			if res.Error == nil {
				deleted = append(deleted, r)
				gone[r.ID] = true
				continue
			}
			if causes := p.causes[r.ID]; len(causes) > 0 {
				results[i].Error = fmt.Errorf("%w; first, %s", res.Error, strings.Join(causes, "; "))
			}
		}
		st.lists.drop(gone)
		if len(o.after) == 0 || len(deleted) == 0 {
			return results
		}
		// What the type's other resources still hold stays, as a snapshot another AMI uses.
		rest, err := p.list(ctx, driverType)
		if err != nil {
			logging.Warnf("Could not list %s in %s to see what the resources deleted leave in use, so nothing goes after them: %v", driverType, scope.Region, err)
			return results
		}
		if i := slices.IndexFunc(rest, func(r clouddriver.Resource) bool { return r.ReadError != nil }); i >= 0 {
			logging.Warnf("Could not read %s, which may use what goes after the resources deleted, so nothing goes after them: %v", rest[i].ID, rest[i].ReadError)
			return results
		}
		for _, m := range o.after {
			held := map[string]bool{}
			for _, r := range rest {
				if !gone[r.ID] {
					for _, v := range propertyValues(r, m.ours) {
						held[v] = true
					}
				}
			}
			p.deleteMatching(ctx, m, deleted, held)
		}
		return results
	}
}

// pass is what one batch's delete deletes or changes through the driver along with the resources it
// selected.
type pass struct {
	d      *clouddriver.Client
	region string
	lists  *roundLists
	// props holds the driver types some pass reads the properties of.
	props map[string]bool
	// causes holds, by the driver ID of a resource being deleted, what that goes with it went wrong.
	causes map[string][]string
	// kept says why the run keeps a resource of a type AlsoDeleteAs names, or "" when it deletes it.
	kept func(clouddriver.Resource) string
}

// list lists typ in the pass's region once a round, with properties when any pass reads them, so one
// list serves every pass.
func (p *pass) list(ctx context.Context, typ string) ([]clouddriver.Resource, error) {
	return p.lists.list(ctx, p.d, typ, p.region, p.props[typ])
}

// passProperties holds the driver types whose properties some pass of a delete of driverType reads:
// what DeepestFirst orders, what a match reads, what AlsoUnset clears, and, for ThenDelete, the type's
// own resources, which may still hold what goes after.
func (o driverOptions) passProperties(driverType string) map[string]bool {
	props := map[string]bool{}
	for typ, path := range o.deepest {
		props[typ] = path != ""
	}
	for _, m := range slices.Concat(o.before, o.after) {
		props[m.driverType] = true
	}
	if len(o.after) > 0 {
		props[driverType] = true
	}
	for _, u := range o.unset {
		for _, typ := range u.types {
			props[typ] = true
		}
	}
	for typ, as := range o.alsoAs {
		props[typ] = props[typ] || as.opts.includeProperties()
	}
	return props
}

// blame records a cause against each of targets, so a delete of one that fails names it.
func (p *pass) blame(targets []string, format string, args ...any) {
	cause := fmt.Sprintf(format, args...)
	for _, t := range targets {
		if !slices.Contains(p.causes[t], cause) {
			p.causes[t] = append(p.causes[t], cause)
		}
	}
}

// undeletable logs that r, which goes with targets, is not deleted, since the driver could not read it
// or cannot delete it, and blames that on targets. One the driver says AWS deletes only along with
// another, as a VPC's main route table and default security group go only with the VPC, is expected:
// it is logged only for debugging, and blamed on nothing, since it never keeps a delete from working.
func (p *pass) undeletable(r clouddriver.Resource, targets []string) {
	with := strings.Join(targets, ", ")
	switch {
	case r.ReadError != nil:
		logging.Warnf("Not deleting %s, which goes with %s: the cloud driver could not read it: %v", r.ID, with, r.ReadError)
		p.blame(targets, "%s was not deleted: the cloud driver could not read it: %v", r.ID, r.ReadError)
	case goesOnlyWithAnother(r):
		logging.Debugf("Not deleting %s, which goes with %s: %s", r.ID, with, r.NotDeletableReason)
	default:
		logging.Warnf("Not deleting %s, which goes with %s: the cloud driver cannot delete it: %s", r.ID, with, r.NotDeletableReason)
		p.blame(targets, "%s was not deleted: not deletable: %s", r.ID, r.NotDeletableReason)
	}
}

// goesOnlyWithAnother says whether the driver's reason r is not deletable says AWS deletes it only
// along with another resource, as it says "it is its VPC's main route table, which AWS deletes only
// with the VPC". The protocol gives the reason in words for a person, so the run reads it only to
// choose how loudly to log.
func goesOnlyWithAnother(r clouddriver.Resource) bool {
	return strings.Contains(r.NotDeletableReason, "only with")
}

// deleteLimit is how long a delete call of a driver type may take, and whether a delete still running
// then warns or fails.
type deleteLimit struct {
	after time.Duration
	// warns is set where cloud-nuke's own code waits with an AWS SDK waiter, whose "exceeded max wait
	// time" warns, and unset where its own polling ends in an error of its own, which fails.
	warns bool
}

// warnsAfter is a limit of d whose timeout warns, failsAfter one whose timeout fails.
func warnsAfter(d time.Duration) deleteLimit { return deleteLimit{after: d, warns: true} }
func failsAfter(d time.Duration) deleteLimit { return deleteLimit{after: d} }

// deleteLimits are how long a delete call of each driver type may take, for the types whose resources
// cloud-nuke's own code waits a bounded time to go: as long as it waits, and at least
// DefaultWaitTimeout, since a delete through Cloud Control takes longer than the service's own. A
// delete still running then warns or fails as that wait does when it runs out. A type it never waits
// for, or waits for without end, is not listed, and neither is one whose delete first empties it, as
// of an S3 bucket's objects, an ECR repository's images or a Backup vault's recovery points, which may
// take any time: the driver waits until AWS finishes those.
var deleteLimits = map[string]deleteLimit{
	"AWS::AutoScaling::AutoScalingGroup":                 warnsAfter(DefaultWaitTimeout),
	"AWS::CloudFront::Distribution":                      warnsAfter(cloudfrontDistributionDeployWaitTimeout),
	"AWS::DocDB::DBCluster":                              warnsAfter(DefaultWaitTimeout),
	"AWS::DocDB::DBInstance":                             warnsAfter(10 * time.Minute),
	"AWS::DocDB::GlobalCluster":                          failsAfter(globalClusterWaitTimeout),
	"AWS::DynamoDB::Table":                               warnsAfter(10 * time.Minute),
	"AWS::EC2::Instance":                                 warnsAfter(DefaultWaitTimeout),
	"AWS::EC2::NatGateway":                               failsAfter(DefaultWaitTimeout),
	"AWS::EC2::TransitGatewayAttachment":                 failsAfter(DefaultWaitTimeout),
	"AWS::EC2::TransitGatewayConnect":                    failsAfter(DefaultWaitTimeout),
	"AWS::EC2::TransitGatewayVpcAttachment":              failsAfter(DefaultWaitTimeout),
	"AWS::EC2::VPCEndpoint":                              failsAfter(DefaultWaitTimeout),
	"AWS::EC2::Volume":                                   warnsAfter(DefaultWaitTimeout),
	"AWS::EFS::MountTarget":                              failsAfter(DefaultWaitTimeout),
	"AWS::EKS::Cluster":                                  warnsAfter(eksWaitTimeout),
	"AWS::EKS::FargateProfile":                           warnsAfter(eksWaitTimeout),
	"AWS::EKS::Nodegroup":                                warnsAfter(eksWaitTimeout),
	"AWS::ElastiCache::CacheCluster":                     warnsAfter(DefaultWaitTimeout),
	"AWS::ElastiCache::ReplicationGroup":                 warnsAfter(DefaultWaitTimeout),
	"AWS::ElasticLoadBalancing::LoadBalancer":            failsAfter(DefaultWaitTimeout),
	"AWS::ElasticLoadBalancingV2::LoadBalancer":          warnsAfter(DefaultWaitTimeout),
	"AWS::IAM::ServiceLinkedRole":                        failsAfter(DefaultWaitTimeout),
	"AWS::Neptune::DBCluster":                            warnsAfter(DefaultWaitTimeout),
	"AWS::Neptune::DBInstance":                           warnsAfter(10 * time.Minute),
	"AWS::Neptune::GlobalCluster":                        failsAfter(globalClusterWaitTimeout),
	"AWS::OpenSearchService::Domain":                     failsAfter(20 * time.Minute),
	"AWS::RDS::DBCluster":                                warnsAfter(DefaultWaitTimeout),
	"AWS::RDS::DBInstance":                               warnsAfter(10 * time.Minute),
	"AWS::RDS::GlobalCluster":                            failsAfter(globalClusterWaitTimeout),
	"AWS::Redshift::Cluster":                             warnsAfter(DefaultWaitTimeout),
	"AWS::SageMaker::App":                                failsAfter(sageMakerMaxWaitTime),
	"AWS::SageMaker::Domain":                             failsAfter(sageMakerMaxWaitTime),
	"AWS::SageMaker::InferenceComponent":                 failsAfter(sageMakerMaxWaitTime),
	"AWS::SageMaker::MlflowTrackingServer":               failsAfter(sageMakerMaxWaitTime),
	"AWS::SageMaker::NotebookInstance":                   warnsAfter(notebookStopWaitDuration + notebookDeleteWaitDuration),
	"AWS::SageMaker::Space":                              failsAfter(sageMakerMaxWaitTime),
	"AWS::SageMaker::UserProfile":                        failsAfter(sageMakerMaxWaitTime),
	"AWS::ServiceDiscovery::Instance":                    failsAfter(DefaultWaitTimeout),
	"AWS::VpcLattice::ServiceNetworkResourceAssociation": failsAfter(DefaultWaitTimeout),
	"AWS::VpcLattice::ServiceNetworkServiceAssociation":  failsAfter(DefaultWaitTimeout),
	"AWS::VpcLattice::ServiceNetworkVpcAssociation":      failsAfter(DefaultWaitTimeout),
}

// globalClusterWaitTimeout is how long cloud-nuke's own code waits for an RDS, DocumentDB or Neptune
// global cluster to go: 90 checks 10 seconds apart.
const globalClusterWaitTimeout = 15 * time.Minute

// delete deletes calls, resources that go with those being deleted, in turn, and logs what it deletes
// and what it cannot, which it blames on what goesWith names for each.
func (p *pass) delete(ctx context.Context, calls [][]clouddriver.Resource, goesWith map[string][]string) {
	failed := clouddriver.DeleteInTurn(ctx, p.d, calls, func(typ string) clouddriver.DeleteOptions {
		return clouddriver.DeleteOptions{Timeout: deleteLimits[typ].after}
	})
	gone := map[string]bool{}
	for _, call := range calls {
		for _, r := range call {
			with := strings.Join(goesWith[r.ID], ", ")
			if err := failed[r.ID]; err != nil {
				logging.Warnf("Could not delete %s, which goes with %s: %v", r.ID, with, awsError(err, deleteLimits[r.Type]))
				p.blame(goesWith[r.ID], "%s was not deleted: %s", r.ID, causeOf(err, r.Type))
				continue
			}
			gone[r.ID] = true
			logging.Debugf("Deleted %s, which goes with %s", r.ID, with)
		}
	}
	p.lists.drop(gone)
}

// causeOf says why a resource of driverType that goes with others was not deleted, as err, the
// driver's answer, has it, for the error of their delete should it fail too: in the driver's own
// words, and, for a delete its limit ended once AWS had it, how long it ran. It never says what
// awsError says of such a delete, since util.IsWarningError matches "exceeded max wait time" anywhere
// in an error's text, and only a resource's own error may decide whether its failure warns.
func causeOf(err error, driverType string) string {
	var e *clouddriver.Error
	if limit := deleteLimits[driverType].after; errors.As(err, &e) && e != nil && e.Kind == "timedOut" && limit > 0 {
		return fmt.Sprintf("its delete was still running when its limit of %s ran out: %v", limit, err)
	}
	return err.Error()
}

// idsOf is the driver ID of each of rs.
func idsOf(rs []clouddriver.Resource) []string {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	return ids
}

// deleteReferencing deletes, type by type in the order o.also gives, every resource of those types in
// the region that references one of targets, and every one that references, or is named by, one of
// another type it deletes: a network interface in a subnet of a VPC being deleted, the internet
// gateway a deleted VPC's gateway attachment names, or an allocation in a pool in a scope of an IPAM
// being deleted. A resource that only references one of its own type, as a security group in another
// VPC whose rule names a group being deleted, is left, and so is one reached only through another
// that names a kept resource of a target's type, as a route table in a kept VPC that routes to a
// peering connection with a deleted one. One of a type o.alsoVia names, reached only through another,
// goes only when what it belongs to goes too, so a VPC's delete revokes the rules of its own groups
// that name another of its groups, and leaves a rule of a group in another VPC. Within a type, a
// resource and one it references never share a call, o.deepest may order them, and o.oneAtATime may
// send them one for each target at a time. It logs what it cannot list or delete rather than fail, so
// the delete that needs them fails with AWS's own reason, and names that.
func (p *pass) deleteReferencing(ctx context.Context, o driverOptions, targets []clouddriver.Resource) {
	types, via := o.also, o.alsoVia
	all := idsOf(targets)
	isTarget, targetTypes := map[string]bool{}, map[string]bool{}
	for _, t := range targets {
		isTarget[t.ID], targetTypes[t.Type] = true, true
	}
	found := map[string][]clouddriver.Resource{}
	for _, typ := range types {
		listed, err := p.list(ctx, typ)
		if err != nil {
			logging.Warnf("Could not list %s in %s to delete what references the resources being deleted: %v", typ, p.region, err)
			p.blame(all, "%s could not be listed: %v", typ, err)
			continue
		}
		found[typ] = listed
	}
	// belongs says whether r names the resource id by a property via leaves out for r's type, as a
	// security group's rule names its group by GroupId.
	belongs := func(r clouddriver.Resource, id string) bool {
		return slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			return ref.ID == id && !slices.Contains(via[r.Type], ref.Property)
		})
	}
	// names says whether r names one of to by a property via allows for r's type, other than the one it
	// belongs to: a group's rule whose source is the group itself goes with the group, so a delete that
	// fails leaves it in place, while a rule whose source is another group being deleted goes first.
	names := func(r clouddriver.Resource, to map[string]bool) bool {
		allowed := via[r.Type]
		return slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			return to[ref.ID] && (allowed == nil || slices.Contains(allowed, ref.Property) && !belongs(r, ref.ID))
		})
	}
	// reached holds what goes first, by type; namedBy holds the types of those that name each other
	// resource.
	reached := map[string]map[string]bool{}
	namedBy := map[string][]string{}
	reach := func(typ string, r clouddriver.Resource) {
		reached[typ][r.ID] = true
		for _, ref := range r.References {
			namedBy[ref.ID] = append(namedBy[ref.ID], typ)
		}
	}
	for _, typ := range types {
		reached[typ] = map[string]bool{}
		for _, r := range found[typ] {
			if names(r, isTarget) {
				reach(typ, r)
			}
		}
	}
	// owned says whether r belongs to a resource of a target's type or one o.also names, as a rule to
	// the group its GroupId names, and each it belongs to is a target or goes first itself.
	owned := func(r clouddriver.Resource) bool {
		owner := false
		for _, ref := range r.References {
			typ, _ := p.d.TypeOf(ref.ID)
			if slices.Contains(via[r.Type], ref.Property) || !targetTypes[typ] && !slices.Contains(types, typ) {
				continue
			}
			if !isTarget[ref.ID] && !reached[typ][ref.ID] {
				return false
			}
			owner = true
		}
		return owner
	}
	// kept says whether r names a resource of a target's type that is not a target, as a route table
	// names the VPC it is in. The type is the one a list read, since a driver ID is opaque; the list of
	// the targets' type read every one in the region, so a resource no list read is of another type.
	kept := func(r clouddriver.Resource) bool {
		return slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			typ, listed := p.d.TypeOf(ref.ID)
			return !isTarget[ref.ID] && listed && targetTypes[typ]
		})
	}
	// What references, or is named by, one reached of another type is reached too, until no more is.
	left := map[string]bool{}
	for grew := true; grew; {
		grew = false
		for _, typ := range types {
			for _, r := range found[typ] {
				if reached[typ][r.ID] || left[r.ID] {
					continue
				}
				through := slices.ContainsFunc(types, func(other string) bool { return other != typ && names(r, reached[other]) }) ||
					slices.ContainsFunc(namedBy[r.ID], func(other string) bool { return other != typ })
				if !through {
					continue
				}
				// One reached only through another belongs to a kept resource it names, as a route table in
				// a kept VPC that routes to a peering connection with a deleted one, so it is left, and so
				// is what is reached only through it.
				if kept(r) {
					logging.Debugf("Leaving %s: it belongs to a resource the run keeps", r.ID)
					left[r.ID] = true
					continue
				}
				// Its owner may still be reached, so it is judged again while more is.
				if via[typ] != nil && !owned(r) {
					continue
				}
				reach(typ, r)
				grew = true
			}
		}
	}
	goesWith := tiedTo(targets, types, found, reached)
	var calls [][]clouddriver.Resource
	for _, typ := range types {
		var refs []clouddriver.Resource
		for _, r := range found[typ] {
			if !reached[typ][r.ID] {
				continue
			}
			if len(goesWith[r.ID]) == 0 {
				goesWith[r.ID] = all
			}
			// What AWS deletes only with the resource, as a VPC's main route table, goes with it.
			if !r.Deletable {
				p.undeletable(r, goesWith[r.ID])
				continue
			}
			refs = append(refs, r)
		}
		if as, ok := o.alsoAs[typ]; ok {
			refs = p.deletedAs(ctx, as, refs, goesWith)
		}
		for _, depth := range byDepth(refs, o.deepest[typ]) {
			for _, round := range clouddriver.InRounds(depth) {
				if o.oneAtATime[typ] {
					calls = append(calls, onePerTarget(round, goesWith)...)
				} else {
					calls = append(calls, round)
				}
			}
		}
	}
	p.delete(ctx, calls, goesWith)
}

// deletedAs is those of found, which go with what goesWith names, that the run would delete as the
// type as itself, as p.kept judges them and as's refusals read them again. It logs each other one and
// leaves it, blaming it on nothing, since the delete it goes with goes on without it, as cloud-nuke's
// own code terminates an instance whose Elastic IP it could not release.
func (p *pass) deletedAs(ctx context.Context, as alsoAs, found []clouddriver.Resource, goesWith map[string][]string) []clouddriver.Resource {
	judged := map[string]clouddriver.Resource{}
	for _, r := range found {
		if why := p.kept(r); why != "" {
			logging.Debugf("Leaving %s, which goes with %s: %s", r.ID, strings.Join(goesWith[r.ID], ", "), why)
			continue
		}
		judged[r.ID] = r
	}
	refused := map[string]error{}
	for _, rule := range as.opts.refuse {
		for id, err := range rule.refused(ctx, p.d, p.region, judged) {
			if refused[id] == nil {
				refused[id] = err
			}
		}
	}
	var out []clouddriver.Resource
	for _, r := range found {
		if _, ok := judged[r.ID]; !ok {
			continue
		}
		if err := refused[r.ID]; err != nil {
			logging.Debugf("Leaving %s, which goes with %s: AWS would refuse cloud-nuke's own delete of it as %s: %v", r.ID, strings.Join(goesWith[r.ID], ", "), as.resourceType, err)
			continue
		}
		out = append(out, r)
	}
	return out
}

// tiedTo holds, for each resource reached, the driver IDs of the targets it is tied to through
// references among what is reached, in either direction: those whose delete may need it gone.
func tiedTo(targets []clouddriver.Resource, types []string, found map[string][]clouddriver.Resource, reached map[string]map[string]bool) map[string][]string {
	byID := map[string]clouddriver.Resource{}
	referrers := map[string][]string{}
	for _, typ := range types {
		for _, r := range found[typ] {
			if !reached[typ][r.ID] {
				continue
			}
			byID[r.ID] = r
			for _, ref := range r.References {
				referrers[ref.ID] = append(referrers[ref.ID], r.ID)
			}
		}
	}
	out := map[string][]string{}
	for _, t := range targets {
		seen := map[string]bool{}
		next := slices.Clone(referrers[t.ID])
		for len(next) > 0 {
			id := next[0]
			next = next[1:]
			r, ok := byID[id]
			if !ok || seen[id] {
				continue
			}
			seen[id] = true
			out[id] = append(out[id], t.ID)
			next = append(next, referrers[id]...)
			for _, ref := range r.References {
				next = append(next, ref.ID)
			}
		}
	}
	return out
}

// deleteMatching deletes each resource of m's type in the region whose property at m.theirs holds a
// value one of from holds at m.ours, unless m spares it given that one, or it holds a value in held,
// which a resource still in place holds. It logs what it cannot list or delete rather than fail, and
// names that in the error of a delete of one of from that fails.
func (p *pass) deleteMatching(ctx context.Context, m match, from []clouddriver.Resource, held map[string]bool) {
	owners := map[string][]clouddriver.Resource{}
	for _, r := range from {
		for _, v := range propertyValues(r, m.ours) {
			owners[v] = append(owners[v], r)
		}
	}
	if len(owners) == 0 {
		return
	}
	listed, err := p.list(ctx, m.driverType)
	if err != nil {
		logging.Warnf("Could not list %s in %s to delete those that go with the resources deleted: %v", m.driverType, p.region, err)
		p.blame(idsOf(from), "%s could not be listed: %v", m.driverType, err)
		return
	}
	var doomed []clouddriver.Resource
	goesWith := map[string][]string{}
	for _, dep := range listed {
		vals := propertyValues(dep, m.theirs)
		var with []string
		for _, v := range vals {
			for _, owner := range owners[v] {
				if !m.spare(dep, owner) && !slices.Contains(with, owner.ID) {
					with = append(with, owner.ID)
				}
			}
		}
		if len(with) == 0 {
			continue
		}
		if slices.ContainsFunc(vals, func(v string) bool { return held[v] }) {
			logging.Debugf("Leaving %s: a resource the run keeps still uses it", dep.ID)
			continue
		}
		if !dep.Deletable {
			p.undeletable(dep, with)
			continue
		}
		doomed = append(doomed, dep)
		goesWith[dep.ID] = with
	}
	p.delete(ctx, clouddriver.InRounds(doomed), goesWith)
}

// unsetFrom removes u's property, through the driver, from each resource of u's types in the region
// that holds there a value one of targets holds at u.ours. It logs what it cannot read or change
// rather than fail, so the delete that needs it gone fails with AWS's own reason, and names that.
func (p *pass) unsetFrom(ctx context.Context, u unset, targets []clouddriver.Resource) {
	owners := map[string][]string{}
	for _, t := range targets {
		for _, v := range propertyValues(t, u.ours) {
			owners[v] = append(owners[v], t.ID)
		}
	}
	if len(owners) == 0 {
		return
	}
	all := idsOf(targets)
	for _, typ := range u.types {
		listed, err := p.list(ctx, typ)
		if err != nil {
			logging.Warnf("Could not list %s in %s to clear their %s: %v", typ, p.region, u.property, err)
			p.blame(all, "%s could not be listed to clear their %s: %v", typ, u.property, err)
			continue
		}
		for _, r := range listed {
			// One the driver could not read may hold the value.
			if r.ReadError != nil {
				logging.Warnf("Could not read %s to see whether its %s holds a resource being deleted: %v", r.ID, u.property, r.ReadError)
				p.blame(all, "%s could not be read to clear its %s: %v", r.ID, u.property, r.ReadError)
				continue
			}
			var with []string
			for _, v := range propertyValues(r, u.property) {
				with = append(with, owners[v]...)
			}
			if len(with) == 0 {
				continue
			}
			if err := p.d.Update(ctx, r, map[string]any{u.property: nil}); err != nil {
				logging.Warnf("Could not clear the %s of %s, which a resource being deleted needs: %v", u.property, r.ID, err)
				p.blame(with, "the %s of %s was not cleared: %v", u.property, r.ID, err)
			}
		}
	}
}

// propertyValues reads every value at a dotted path in r's properties, through each list on the way,
// as BlockDeviceMappings.Ebs.SnapshotId reads the snapshot of each of an AMI's block devices.
func propertyValues(r clouddriver.Resource, path string) []string {
	var v any
	if json.Unmarshal(r.Properties, &v) != nil {
		return nil
	}
	var walk func(v any, keys []string) []string
	walk = func(v any, keys []string) []string {
		switch t := v.(type) {
		case nil:
			return nil
		case []any:
			var out []string
			for _, e := range t {
				out = append(out, walk(e, keys)...)
			}
			return out
		case map[string]any:
			if len(keys) == 0 {
				return nil
			}
			return walk(t[keys[0]], keys[1:])
		}
		if len(keys) > 0 {
			return nil
		}
		return []string{fmt.Sprint(v)}
	}
	return walk(v, strings.Split(path, "."))
}

// deleteAll deletes every resource of typ in the region, as Macie's member accounts go before Macie is
// disabled. It logs what it cannot list, read or delete rather than fail, so the delete that needs
// them gone fails with AWS's own reason, and names that.
func (p *pass) deleteAll(ctx context.Context, typ string, targets []clouddriver.Resource) {
	all := idsOf(targets)
	listed, err := p.list(ctx, typ)
	if err != nil {
		logging.Warnf("Could not list %s in %s to delete them before the resources being deleted: %v", typ, p.region, err)
		p.blame(all, "%s could not be listed: %v", typ, err)
		return
	}
	var doomed []clouddriver.Resource
	goesWith := map[string][]string{}
	for _, r := range listed {
		if r.ReadError != nil || !r.Deletable {
			p.undeletable(r, all)
			continue
		}
		doomed = append(doomed, r)
		goesWith[r.ID] = all
	}
	p.delete(ctx, clouddriver.InRounds(doomed), goesWith)
}

// referenced holds the driver ID of every resource a resource of a type o.usedBy names in region.
func (o driverOptions) referenced(ctx context.Context, d *clouddriver.Client, region string) (map[string]bool, error) {
	used := map[string]bool{}
	for _, typ := range o.usedBy {
		found, err := listIn(ctx, d, typ, region, false)
		if err != nil {
			return nil, fmt.Errorf("the cloud driver could not read %s in %s to see what it uses: %w", typ, region, err)
		}
		for _, r := range found {
			if r.ReadError != nil {
				return nil, fmt.Errorf("the cloud driver could not read %s %s to see what it uses: %w", typ, r.NativeID, r.ReadError)
			}
			for _, ref := range r.References {
				used[ref.ID] = true
			}
		}
	}
	return used, nil
}

// firstSeen is when the run first saw one, by its first-seen tag, which it stamps through the driver
// when the resource has none: the resource then counts as seen now, as cloud-nuke's own code counts
// it, and stamped says so. Only a resource whose properties hold a top-level Tags is stamped, since
// the driver writes tags only where the type keeps them, such as a Route 53 health check's
// HealthCheckTags; any other has no age. A run with --exclude-first-seen reads no age from the tag,
// as cloud-nuke's own code reads none. A tag that will not parse, or a stamp that fails, is an
// error, so the run never takes a resource it cannot age for a new one.
func firstSeen(ctx context.Context, d *clouddriver.Client, one clouddriver.Resource) (at *time.Time, stamped bool, err error) {
	// A run that never set --exclude-first-seen, as a test may not, stamps as one that did not ask.
	if exclude, _ := util.GetBoolFromContext(ctx, util.ExcludeFirstSeenTagKey); exclude {
		return nil, false, nil
	}
	if v, ok := one.Tags[util.FirstSeenTagKey]; ok {
		t, err := util.ParseTimestamp(aws.String(v))
		if err != nil {
			return nil, false, fmt.Errorf("its first-seen tag %q does not parse: %w", v, err)
		}
		return t, false, nil
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(one.Properties, &top)
	if _, ok := top["Tags"]; !ok {
		logging.Debugf("Not stamping %s: its properties hold no top-level Tags, so it has no age", one.ID)
		return nil, false, nil
	}
	now := time.Now().UTC()
	// Every type that ages by the tag keeps its tags as a list of Key and Value, which the stamp joins.
	tags, _ := one.Property("Tags").([]any)
	tags = append(tags, map[string]any{"Key": util.FirstSeenTagKey, "Value": util.FormatTimestamp(now)})
	if err := d.Update(ctx, one, map[string]any{"Tags": tags}); err != nil {
		return nil, false, fmt.Errorf("the cloud driver could not stamp its first-seen tag: %w", err)
	}
	return &now, true, nil
}

// defaultVPCsIn holds the driver ID and the VPC ID, such as vpc-0abc, of each default VPC in region.
func defaultVPCsIn(ctx context.Context, d *clouddriver.Client, region string) (map[string]bool, error) {
	found, err := listIn(ctx, d, "AWS::EC2::VPC", region, true)
	if err != nil {
		return nil, fmt.Errorf("the cloud driver could not read the VPCs in %s to find the default one: %w", region, err)
	}
	out := map[string]bool{}
	for _, v := range found {
		if v.Property("IsDefault") == true {
			out[v.ID], out[v.NativeID] = true, true
		}
	}
	return out, nil
}

// NativeWhen returns cloud-nuke's own resource r for a run whose config use says needs it, and a
// driver-backed one of driverType for any other run, as a defaults-aws run on security groups revokes
// a default group's rules where any other run deletes groups through the driver.
func NativeWhen(r AwsResource, use func(config.Config) bool, driverType string, opts ...DriverBackedOption) AwsResource {
	d, ok := DriverBacked(r, driverType, opts...).(*driverResource)
	if !ok {
		return r
	}
	return &nativeWhen{native: r, driver: d, use: use, chosen: d}
}

type nativeWhen struct {
	native, chosen AwsResource
	driver         *driverResource
	use            func(config.Config) bool
}

func (n *nativeWhen) Init(cfg aws.Config, accountID string) {
	n.native.Init(cfg, accountID)
	n.driver.Init(cfg, accountID)
}

// UndatedCount is what the chosen resource's last listing left out only because a time filter could
// not read the age, so the scan warns about it as it does for cloud-nuke's own code.
func (n *nativeWhen) UndatedCount() int {
	if r, ok := n.chosen.(interface{ UndatedCount() int }); ok {
		return r.UndatedCount()
	}
	return 0
}
func (n *nativeWhen) ResourceName() string              { return n.native.ResourceName() }
func (n *nativeWhen) ResourceIdentifiers() []string     { return n.chosen.ResourceIdentifiers() }
func (n *nativeWhen) MaxBatchSize() int                 { return n.chosen.MaxBatchSize() }
func (n *nativeWhen) IsNukable(id string) (bool, error) { return n.chosen.IsNukable(id) }
func (n *nativeWhen) GetAndSetResourceConfig(c config.Config) config.ResourceType {
	return n.native.GetAndSetResourceConfig(c)
}
func (n *nativeWhen) Nuke(ctx context.Context, ids []string) ([]resource.NukeResult, error) {
	return n.chosen.Nuke(ctx, ids)
}
func (n *nativeWhen) GetAndSetIdentifiers(ctx context.Context, c config.Config) ([]string, error) {
	n.chosen = n.driver
	if n.use(c) {
		n.chosen = n.native
	}
	return n.chosen.GetAndSetIdentifiers(ctx, c)
}

// joined is one's properties at o.identProps joined by o.identSep, ":" when none is set.
func (o driverOptions) joined(one clouddriver.Resource) string {
	parts := make([]string, len(o.identProps))
	for i, p := range o.identProps {
		parts[i] = fmt.Sprint(one.Property(p))
	}
	return strings.Join(parts, cmp.Or(o.identSep, ":"))
}

// named holds each cloud identifier a resource of a type o.namedBy names under its condition.
func (o driverOptions) named(ctx context.Context, d *clouddriver.Client, region string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, n := range o.namedBy {
		found, err := listIn(ctx, d, n.driverType, region, true)
		if err != nil {
			return nil, fmt.Errorf("the cloud driver could not read %s in %s to see what it names: %w", n.driverType, region, err)
		}
		for _, r := range found {
			if r.ReadError != nil {
				return nil, fmt.Errorf("the cloud driver could not read %s %s to see what it names: %w", n.driverType, r.NativeID, r.ReadError)
			}
			// A resource whose condition the driver did not report may meet it, so what it names is kept.
			if c := r.Property(n.condPath); c == nil || fmt.Sprint(c) == n.condValue {
				if v, ok := r.Property(n.path).(string); ok {
					out[v] = true
				}
			}
		}
	}
	return out, nil
}

// FirstSeenAgeFromNextRunWhenTimed ages a resource as FirstSeenAge does, but, when the config sets a
// time filter, leaves out of the run one it first sees there, since its age is then this run's
// clock, as cloud-nuke's own code leaves out a new OpenSearch domain. Without a time filter, it is
// judged as FirstSeenAge judges it.
func FirstSeenAgeFromNextRunWhenTimed() DriverBackedOption {
	return func(o *driverOptions) { o.firstSeen, o.firstSeenFromNextRunWhenTimed = true, true }
}

// IgnoreCreationTime dates a resource by TimeFromProperty's property alone, and leaves one with no
// time there undated, as cloud-nuke's own code dates an EC2 instance by its LaunchTime and never by
// when it was made, which may be earlier: a time filter then leaves it out rather than judge it by a
// time cloud-nuke's own code never reads. since names the first driver release that reports the
// property, which a run with a time filter names, once, when the driver reports it for none of the
// type's resources it lists in a region.
func IgnoreCreationTime(since string) DriverBackedOption {
	return func(o *driverOptions) { o.noCreated, o.timeSince = true, since }
}

// untimed holds the name of each type whose resources a run with a time filter found no time for and
// said so, so the run says it once.
var untimed sync.Map

// sayUntimed tells a person, once a run for resourceType, that the driver d reported no time at
// o.timeProp for any of the n resources of the type it listed in region, so a time filter leaves them
// alone, and which driver release reports it.
func (o driverOptions) sayUntimed(d *clouddriver.Client, resourceType, region string, n int) {
	if _, said := untimed.LoadOrStore(resourceType, true); said {
		return
	}
	driver := "The cloud driver"
	if v := d.Version(); v != "" {
		driver += " " + v
	}
	logging.Warnf("%s reported no %s for any of the %d %s resources it listed in %s, so a time filter leaves them alone. Driver releases from %s on report it.", driver, o.timeProp, n, resourceType, region, o.timeSince)
}

// ListedDriverTypes are the driver types a type registered with driverType and opts lists and
// deletes as its own: driverType, then each type AlsoList names.
func ListedDriverTypes(driverType string, opts ...DriverBackedOption) []string {
	var o driverOptions
	for _, opt := range opts {
		opt(&o)
	}
	return append([]string{driverType}, o.alsoList...)
}

// ReadDriverTypes are the driver types, besides those it lists, whose resources a type registered
// with opts lists and gets to judge whether AWS would refuse cloud-nuke's own delete of one of its
// own, as eip reads Elastic IP associations.
func ReadDriverTypes(opts ...DriverBackedOption) []string {
	var o driverOptions
	for _, opt := range opts {
		opt(&o)
	}
	var out []string
	for _, rule := range o.refuse {
		out = append(out, rule.reads...)
	}
	return out
}

// refusal is a rule by which a delete fails a resource, with code as AWS's error code, without
// sending it to the driver: when its property at set holds anything as the delete reads it again, or,
// when heldBy names types, when a resource of one of them in any scope holds at theirs a value it
// holds at ours.
type refusal struct {
	code, set    string
	heldBy       []string
	theirs, ours string
	// check, when set, says itself which resources of listed, in region, it fails, and why, reading
	// resources of the driver types reads names, each of which it both lists and gets.
	check func(ctx context.Context, d *clouddriver.Client, region string, listed map[string]clouddriver.Resource) map[string]error
	reads []string
}

// RefuseWhenSet has a delete read each resource it was given again and fail, without sending it to
// the driver, each whose property at path still holds anything, with code as AWS's error code, as AWS
// refuses cloud-nuke's own delete of a cluster still in a global database, which the driver's delete
// would first detach. It is read when the delete starts, so what an earlier type in the run took off,
// as rds-global-cluster-membership detaching the cluster, no longer counts. One the driver cannot
// read again fails too, and one it no longer finds goes to the driver, which answers that it is gone.
func RefuseWhenSet(path, code string) DriverBackedOption {
	return func(o *driverOptions) { o.refuse = append(o.refuse, refusal{code: code, set: path}) }
}

// getAll reads the resources with the driver IDs ids, with their properties, as Get does, in calls of
// at most the 100 IDs Get takes.
func getAll(ctx context.Context, d *clouddriver.Client, ids []string) ([]clouddriver.Resource, []clouddriver.GetError, error) {
	var found []clouddriver.Resource
	var unread []clouddriver.GetError
	for batch := range slices.Chunk(ids, 100) {
		more, notRead, err := d.Get(ctx, batch, true)
		if err != nil {
			return nil, nil, err
		}
		found, unread = append(found, more...), append(unread, notRead...)
	}
	return found, unread, nil
}

// addressInUse is the error code AWS refuses to release an Elastic IP with while it is associated.
const addressInUse = "InvalidIPAddress.InUse"

// RefuseInUseAddress has a delete fail, without sending it to the driver, each Elastic IP whose
// release AWS would refuse cloud-nuke's own code, with InvalidIPAddress.InUse, as the delete reads it
// again when it starts: one associated with an instance outside a default VPC, or with a network
// interface that no instance holds, which the driver's delete would first disassociate. AWS's own
// release of an address associated with an instance in a default VPC disassociates it first, so such
// an address goes to the driver, as one associated with nothing does. It reads the address's
// instance, the region's VPCs and its Elastic IP associations, AWS::EC2::EIPAssociation, only as they
// are needed. One whose association, or whose instance's VPC, the driver cannot read fails too, and
// one it no longer finds goes to the driver, which answers that it is gone.
func RefuseInUseAddress() DriverBackedOption {
	return func(o *driverOptions) {
		o.refuse = append(o.refuse, refusal{code: addressInUse, check: addressesInUse, reads: []string{"AWS::EC2::Instance", "AWS::EC2::VPC", "AWS::EC2::EIPAssociation"}})
	}
}

// addressesInUse fails each Elastic IP of listed, in region, whose release AWS would refuse
// cloud-nuke's own code, by the identifier the run reports, as RefuseInUseAddress says.
func addressesInUse(ctx context.Context, d *clouddriver.Client, region string, listed map[string]clouddriver.Resource) map[string]error {
	idents := map[string][]string{}
	for ident, r := range listed {
		idents[r.ID] = append(idents[r.ID], ident)
	}
	out := map[string]error{}
	fail := func(id string, err error) {
		for _, ident := range idents[id] {
			out[ident] = err
		}
	}
	unreadable := func(err error) error {
		return fmt.Errorf("the cloud driver could not read it again to see whether it is associated: %w", err)
	}
	found, unread, err := getAll(ctx, d, slices.Sorted(maps.Keys(idents)))
	if err != nil {
		for id := range idents {
			fail(id, unreadable(err))
		}
		return out
	}
	for _, e := range unread {
		if e.Error == nil || e.Error.Kind != "notFound" {
			fail(e.ID, unreadable(e.Error))
		}
	}
	// instances holds, by the driver ID of each address associated with an instance, the instance's.
	instances := map[string]string{}
	var loose []clouddriver.Resource
	for _, r := range found {
		switch {
		case r.ReadError != nil:
			fail(r.ID, unreadable(r.ReadError))
		case isSet(r.Property("InstanceId")):
			i := slices.IndexFunc(r.References, func(ref clouddriver.Reference) bool { return ref.Property == "InstanceId" })
			if i < 0 {
				fail(r.ID, fmt.Errorf("the cloud driver names no instance for its InstanceId %v, so whether that is in a default VPC is unknown", r.Property("InstanceId")))
				continue
			}
			instances[r.ID] = r.References[i].ID
		default:
			loose = append(loose, r)
		}
	}
	for id, err := range outsideDefaultVPCs(ctx, d, region, instances) {
		fail(id, err)
	}
	for id, err := range associated(ctx, d, region, loose) {
		fail(id, err)
	}
	return out
}

// inUse is AWS's refusal to release an Elastic IP while it is associated, as why says.
func inUse(why string) error {
	return &smithy.GenericAPIError{Code: addressInUse, Message: why, Fault: smithy.FaultClient}
}

// outsideDefaultVPCs fails, by driver ID, each address in instances, associated with the instance it
// names there, in region, unless the instance is in a default VPC: as AWS refuses to release it, or
// as the driver cannot tell where the instance is.
func outsideDefaultVPCs(ctx context.Context, d *clouddriver.Client, region string, instances map[string]string) map[string]error {
	out := map[string]error{}
	if len(instances) == 0 {
		return out
	}
	failAll := func(err error) map[string]error {
		for id := range instances {
			out[id] = err
		}
		return out
	}
	defaults, err := defaultVPCsIn(ctx, d, region)
	if err != nil {
		return failAll(err)
	}
	found, unread, err := getAll(ctx, d, slices.Compact(slices.Sorted(maps.Values(instances))))
	if err != nil {
		return failAll(fmt.Errorf("the cloud driver could not read its instance to see whether that is in a default VPC: %w", err))
	}
	read := map[string]clouddriver.Resource{}
	for _, r := range found {
		read[r.ID] = r
	}
	for id, instance := range instances {
		r, ok := read[instance]
		vpc, _ := r.Property("VpcId").(string)
		switch {
		case !ok:
			why := error(errors.New("it was not found"))
			if i := slices.IndexFunc(unread, func(e clouddriver.GetError) bool { return e.ID == instance }); i >= 0 && unread[i].Error != nil {
				why = unread[i].Error
			}
			out[id] = fmt.Errorf("the cloud driver could not read its instance %s to see whether that is in a default VPC: %w", instance, why)
		case r.ReadError != nil:
			out[id] = fmt.Errorf("the cloud driver could not read its instance %s to see whether that is in a default VPC: %w", instance, r.ReadError)
		case vpc == "":
			out[id] = fmt.Errorf("the cloud driver reported no VpcId for its instance %s, so whether that is in a default VPC is unknown", instance)
		case !defaults[vpc]:
			out[id] = inUse(fmt.Sprintf("it is associated with %s in %s, which is not a default VPC", r.NativeID, vpc))
		}
	}
	return out
}

// associated fails, by driver ID, each of addresses, Elastic IPs that name no instance, that an Elastic
// IP association in region still names, as AWS refuses to release one associated with a network
// interface, or every one when the driver cannot read each association.
func associated(ctx context.Context, d *clouddriver.Client, region string, addresses []clouddriver.Resource) map[string]error {
	out := map[string]error{}
	if len(addresses) == 0 {
		return out
	}
	failAll := func(err error) map[string]error {
		for _, r := range addresses {
			out[r.ID] = err
		}
		return out
	}
	const association = "AWS::EC2::EIPAssociation"
	found, err := listIn(ctx, d, association, region, true)
	if err != nil {
		return failAll(fmt.Errorf("the cloud driver could not list %s in %s to see whether it is associated: %w", association, region, err))
	}
	// holders holds, by allocation ID, what an association attaches the address to.
	holders := map[string]string{}
	for _, a := range found {
		if a.ReadError != nil {
			return failAll(fmt.Errorf("the cloud driver could not read %s %s to see whether it is associated: %w", association, a.NativeID, a.ReadError))
		}
		eni, _ := a.Property("NetworkInterfaceId").(string)
		for _, alloc := range propertyValues(a, "AllocationId") {
			holders[alloc] = cmp.Or(eni, a.NativeID)
		}
	}
	for _, r := range addresses {
		alloc, _ := r.Property("AllocationId").(string)
		holder, held := holders[alloc]
		switch {
		case alloc == "":
			out[r.ID] = errors.New("the cloud driver reported no AllocationId for it, so whether it is associated is unknown")
		case held:
			out[r.ID] = inUse("it is associated with " + holder)
		}
	}
	return out
}

// RefuseWhileHeld has a delete fail, without sending it to the driver, each resource whose property at
// ours a resource of types, in any scope, holds at theirs when the delete starts, with code as AWS's
// error code, as AWS refuses cloud-nuke's own delete of a global database that still has a member
// cluster in any region, which the driver's delete would first detach. When the driver cannot list or
// read every resource of types, every resource the delete was given fails, since any may be held.
func RefuseWhileHeld(code, theirs, ours string, types ...string) DriverBackedOption {
	return func(o *driverOptions) {
		o.refuse = append(o.refuse, refusal{code: code, heldBy: types, theirs: theirs, ours: ours})
	}
}

// refusing is nuke, which deletes only the resources no rule of o.refuse fails; it answers those
// itself, with the rule's error, which reads as an AWS error as awsError says.
func (o driverOptions) refusing(st *driverState, nuke resource.NukerFunc[*clouddriver.Client]) resource.NukerFunc[*clouddriver.Client] {
	if len(o.refuse) == 0 {
		return nuke
	}
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, resourceType string, identifiers []*string) []resource.NukeResult {
		listed := map[string]clouddriver.Resource{}
		for _, ident := range identifiers {
			if r := st.known.Listed(aws.ToString(ident)); r.ID != "" {
				listed[aws.ToString(ident)] = r
			}
		}
		refused := map[string]error{}
		for _, rule := range o.refuse {
			for ident, err := range rule.refused(ctx, d, scope.Region, listed) {
				if refused[ident] == nil {
					refused[ident] = err
				}
			}
		}
		var results []resource.NukeResult
		var send []*string
		for _, ident := range identifiers {
			if err := refused[aws.ToString(ident)]; err != nil {
				err = awsError(err, deleteLimit{})
				logging.Debugf("Not deleting %s: %v", aws.ToString(ident), err)
				results = append(results, resource.NukeResult{Identifier: aws.ToString(ident), Error: err})
				continue
			}
			send = append(send, ident)
		}
		if len(send) > 0 {
			results = append(results, nuke(ctx, d, scope, resourceType, send)...)
		}
		return results
	}
}

// refused holds, by the key it has in listed, the resources of region the run would delete, why the
// rule fails each it fails.
func (rule refusal) refused(ctx context.Context, d *clouddriver.Client, region string, listed map[string]clouddriver.Resource) map[string]error {
	switch {
	case len(listed) == 0:
		return nil
	case rule.check != nil:
		return rule.check(ctx, d, region, listed)
	case len(rule.heldBy) > 0:
		return rule.held(ctx, d, listed)
	}
	idents := map[string][]string{}
	for ident, r := range listed {
		idents[r.ID] = append(idents[r.ID], ident)
	}
	out := map[string]error{}
	fail := func(id string, err error) {
		for _, ident := range idents[id] {
			out[ident] = err
		}
	}
	found, unread, err := getAll(ctx, d, slices.Sorted(maps.Keys(idents)))
	if err != nil {
		for id := range idents {
			fail(id, fmt.Errorf("the cloud driver could not read it again to see whether its %s is set: %w", rule.set, err))
		}
		return out
	}
	for _, e := range unread {
		if e.Error == nil || e.Error.Kind != "notFound" {
			fail(e.ID, fmt.Errorf("the cloud driver could not read it again to see whether its %s is set: %w", rule.set, e.Error))
		}
	}
	for _, r := range found {
		switch v := r.Property(rule.set); {
		case r.ReadError != nil:
			fail(r.ID, fmt.Errorf("the cloud driver could not read it again to see whether its %s is set: %w", rule.set, r.ReadError))
		case isSet(v):
			fail(r.ID, &smithy.GenericAPIError{Code: rule.code, Message: fmt.Sprintf("its %s is still %v", rule.set, v), Fault: smithy.FaultClient})
		}
	}
	return out
}

// held fails each resource of listed whose property at rule.ours a resource of rule.heldBy, in any
// scope, holds at rule.theirs, or every one when the driver cannot list or read them all.
func (rule refusal) held(ctx context.Context, d *clouddriver.Client, listed map[string]clouddriver.Resource) map[string]error {
	out := map[string]error{}
	failAll := func(err error) map[string]error {
		for ident := range listed {
			out[ident] = err
		}
		return out
	}
	holders := map[string]string{}
	for _, typ := range rule.heldBy {
		found, err := listFrom(ctx, d, typ, "all", true)
		if err != nil {
			return failAll(fmt.Errorf("the cloud driver could not list %s everywhere to see whether one still holds it: %w", typ, err))
		}
		for _, r := range found {
			if r.ReadError != nil {
				return failAll(fmt.Errorf("the cloud driver could not read %s %s to see whether it still holds it: %w", typ, r.NativeID, r.ReadError))
			}
			for _, v := range propertyValues(r, rule.theirs) {
				if v != "" {
					holders[v] = fmt.Sprintf("%s %s in %s", typ, cmp.Or(r.NativeID, r.ID), r.Scope)
				}
			}
		}
	}
	for ident, r := range listed {
		for _, v := range propertyValues(r, rule.ours) {
			if holder, ok := holders[v]; ok && v != "" {
				out[ident] = &smithy.GenericAPIError{Code: rule.code, Message: fmt.Sprintf("%s still holds it in its %s", holder, rule.theirs), Fault: smithy.FaultClient}
				break
			}
		}
	}
	return out
}
