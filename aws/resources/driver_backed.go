package resources

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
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
	nameTrim  string
	firstSeen bool
	// laterSight leaves out a resource the run stamps first, as cloud-nuke's own ECS code does.
	laterSight bool
	timeProp   string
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
	usedBy     []string
	global     bool
	skipLocked bool
	lift       bool
	// also are the driver types whose resources that reference one being deleted go first.
	also []string
	// alsoVia names, for a type o.also lists, the properties by which one of its resources must name
	// a resource being deleted to be deleted first; any reference counts for a type it leaves out.
	alsoVia map[string][]string
	// alsoAll are the driver types whose resources in the region all go before a delete.
	alsoAll []string
	// before are the resources of other types that hold a value one being deleted holds, which go
	// first; after those that hold a value a deleted one held, which go once it is gone.
	before, after []match
	// unset are the properties a delete first removes from the resources one being deleted names.
	unset []unset
	// keep holds each rule a resource's properties must meet to be listed.
	keep []func(clouddriver.Resource) bool
	// namesFrom, when set, names a resource by the resources of another type that name it.
	namesFrom *namesFrom
}

// namesFrom is what NamesFromReferencing names a resource by.
type namesFrom struct {
	driverType, property, prefix string
	unnamed                      func(config.Config) bool
}

// includeProperties reports whether a list must ask for each resource's properties, which an option reads.
func (o driverOptions) includeProperties() bool {
	return o.nameProp != "" || len(o.keep) > 0 || len(o.identProps) > 0 || o.firstSeen || o.timeProp != "" || o.defaultProp != "" || o.vpcProp != "" ||
		len(o.before) > 0 || len(o.after) > 0 || len(o.unset) > 0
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
// a default VPC, as cloud-nuke's own code keeps only NAT gateways in one.
func DefaultsByVPC(flag func(config.Config) bool) DriverBackedOption {
	return func(o *driverOptions) { o.defaultOnly, o.byVPC = flag, true }
}

// DefaultsByVPCProperty is DefaultsByVPC for a type that names its VPC in the property at path, which
// the driver does not count as a reference, as cloud-nuke's own code keeps only network interfaces
// whose VpcId is a default VPC's.
func DefaultsByVPCProperty(flag func(config.Config) bool, path string) DriverBackedOption {
	return func(o *driverOptions) { o.defaultOnly, o.byVPC, o.vpcProp = flag, true, path }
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
		o.keep = append(o.keep, func(r clouddriver.Resource) bool {
			if r.Type != driverType {
				return true
			}
			v := r.Property(path)
			return v == nil || v == ""
		})
	}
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
		o.keep = append(o.keep, func(r clouddriver.Resource) bool {
			switch v := r.Property(path).(type) {
			case nil:
				return true
			case string:
				return v == ""
			case []any:
				return len(v) == 0
			case map[string]any:
				return len(v) == 0
			}
			return false
		})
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

// FirstSeenAgeFromNextRun ages a resource as FirstSeenAge does, but leaves out of the run one it
// first sees there, whatever the filters, as cloud-nuke's own code leaves out a new ECS cluster.
func FirstSeenAgeFromNextRun() DriverBackedOption {
	return func(o *driverOptions) { o.firstSeen, o.laterSight = true, true }
}

// NameFromProperty has the config's names_regex match a property of the resource, a dotted path in
// the cloud's own description of it, as cloud-nuke's own code matches an ACM certificate's
// DomainName.
func NameFromProperty(path string) DriverBackedOption {
	return func(o *driverOptions) { o.nameProp = path }
}

// NameFromPropertyWithout names a resource as NameFromProperty does, less prefix, as cloud-nuke's own
// code matches an OIDC provider's URL with no https:// where the driver reports one.
func NameFromPropertyWithout(path, prefix string) DriverBackedOption {
	return func(o *driverOptions) { o.nameProp, o.nameTrim = path, prefix }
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
// IPs before it terminates the instance. A failure there is logged, and the delete goes on.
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

// AlsoDeleteAllOf has a delete first delete, through the driver, every resource of driverType in the
// region, as cloud-nuke's own code removes every Macie member account before it disables Macie. It is
// for a type whose resources do not reference the one being deleted, which AlsoDelete cannot find. A
// failure there is logged, and the delete goes on.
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
// A failure there is logged, and the delete goes on.
func AlsoDeleteMatching(driverType, theirs, ours string, spare ...func(dependent, deleted clouddriver.Resource) bool) DriverBackedOption {
	return func(o *driverOptions) {
		o.before = append(o.before, match{driverType, theirs, ours, anyOf(spare)})
	}
}

// ThenDelete has a delete then delete, through the driver, each resource of driverType in the region
// whose property at theirs holds a value one it deleted held at ours, as cloud-nuke's own code
// deletes an AMI's snapshots once it deregisters the AMI. One that a resource of the deleted one's
// type still holds is left, as a snapshot another AMI uses. Either path may pass through lists. A
// failure there is logged, and the delete's own result stands.
func ThenDelete(driverType, theirs, ours string) DriverBackedOption {
	return func(o *driverOptions) { o.after = append(o.after, match{driverType, theirs, ours, anyOf(nil)}) }
}

// anyOf says whether any of rules finds a dependent, so none finds it when there are none.
func anyOf(rules []func(dependent, deleted clouddriver.Resource) bool) func(dependent, deleted clouddriver.Resource) bool {
	return func(dependent, deleted clouddriver.Resource) bool {
		return slices.ContainsFunc(rules, func(rule func(dependent, deleted clouddriver.Resource) bool) bool { return rule(dependent, deleted) })
	}
}

// ZoneApexNS says whether record is the NS record at the apex of zone, which Route 53 made with the
// zone and deletes only with it, so cloud-nuke's own code leaves it.
func ZoneApexNS(record, zone clouddriver.Resource) bool {
	name := func(r clouddriver.Resource) string {
		s, _ := r.Property("Name").(string)
		return strings.TrimSuffix(s, ".")
	}
	return record.Property("Type") == "NS" && strings.EqualFold(name(record), name(zone))
}

// unset is a property a delete first removes from what one being deleted names by one of via, where
// it holds that one's value at ours.
type unset struct {
	property, ours string
	via            []string
}

// AlsoUnset has a delete first remove, through the driver, the property at property from each
// resource one being deleted names by one of via, where it holds that one's value at ours, as
// cloud-nuke's own code removes a policy as the permissions boundary of each user and role it bounds.
// A failure there is logged, and the delete goes on.
func AlsoUnset(property, ours string, via ...string) DriverBackedOption {
	return func(o *driverOptions) { o.unset = append(o.unset, unset{property, ours, via}) }
}

// SkipWhenTagged leaves out a resource whose tag key has value, as cloud-nuke's own code leaves out
// an AMI AWS manages.
func SkipWhenTagged(key, value string) DriverBackedOption {
	return func(o *driverOptions) {
		o.keep = append(o.keep, func(r clouddriver.Resource) bool {
			v, ok := r.Tags[key]
			return !ok || v != value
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
func SkipUndeletable() DriverBackedOption { return func(o *driverOptions) { o.skipLocked = true } }

// NamesFromReferencing has the config's names_regex match the names of the resources of driverType
// in the same region that name a resource by property, each with and without prefix, as cloud-nuke's
// own code matches a KMS key by its aliases: every name must pass the exclude rules, and one the
// include rules. A resource no such resource names is left out, unless unnamed finds its flag set in
// the run's config, as include_unaliased_keys is for a key; the name rules then pass it.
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

// referrerNames holds, by driver ID, the names of the resources of o.namesFrom's type in region that
// name each resource by its property, or nil when o takes no names from another type.
func (o driverOptions) referrerNames(ctx context.Context, d *clouddriver.Client, region string) (map[string][]string, error) {
	n := o.namesFrom
	if n == nil {
		return nil, nil
	}
	found, unread, err := d.List(ctx, n.driverType, []string{region}, false)
	if err == nil && len(unread) > 0 {
		err = unread[0].Error
	}
	if err != nil {
		return nil, fmt.Errorf("the cloud driver could not read %s in %s to see what it names: %w", n.driverType, region, err)
	}
	out := map[string][]string{}
	for _, r := range found {
		// A name the run cannot read may be one an exclude rule protects, so the type fails instead.
		if r.ReadError != nil {
			return nil, fmt.Errorf("the cloud driver could not read %s %s to see what it names: %w", n.driverType, r.NativeID, r.ReadError)
		}
		for _, ref := range r.References {
			if ref.Property == n.property {
				out[ref.ID] = append(out[ref.ID], cmp.Or(r.Name, r.NativeID))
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
	var known clouddriver.IDs
	defaultOnly, unnamed := false, false
	configGetter := r.GetAndSetResourceConfig
	if o.defaultOnly != nil || o.namesFrom != nil && o.namesFrom.unnamed != nil {
		configGetter = func(c config.Config) config.ResourceType {
			defaultOnly = o.defaultOnly != nil && o.defaultOnly(c)
			unnamed = o.namesFrom != nil && o.namesFrom.unnamed != nil && o.namesFrom.unnamed(c)
			return r.GetAndSetResourceConfig(c)
		}
	}
	covers := slices.Concat([]string{driverType}, o.alsoList, o.also, o.alsoAll)
	for _, m := range slices.Concat(o.before, o.after) {
		covers = append(covers, m.driverType)
	}
	return &driverResource{covers: covers, AwsResourceAdapter: &AwsResourceAdapter[*clouddriver.Client]{Resource: &resource.Resource[*clouddriver.Client]{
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
		Lister: func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
			var found []clouddriver.Resource
			for _, typ := range append([]string{driverType}, o.alsoList...) {
				more, unread, err := d.List(ctx, typ, []string{scope.Region}, o.includeProperties())
				if err != nil {
					return nil, err
				}
				if len(unread) > 0 {
					return nil, fmt.Errorf("the cloud driver could not read %s in %s: %w", typ, scope.Region, unread[0].Error)
				}
				found = append(found, more...)
			}
			used, err := o.referenced(ctx, d, scope.Region)
			if err != nil {
				return nil, err
			}
			named, err := o.named(ctx, d, scope.Region)
			if err != nil {
				return nil, err
			}
			names, err := o.referrerNames(ctx, d, scope.Region)
			if err != nil {
				return nil, err
			}
			var defaultVPCs map[string]bool
			if o.byVPC && defaultOnly {
				if defaultVPCs, err = defaultVPCsIn(ctx, d, scope.Region); err != nil {
					return nil, err
				}
			}
			var keep []*string
			for _, one := range found {
				ident := one.NativeID
				// No filter can judge a resource whose name and tags are unknown, and the driver
				// will not delete it, so it is left out where a person sees why.
				if one.ReadError != nil {
					logging.Warnf("Skipping %s: the cloud driver could not read it: %v", ident, one.ReadError)
					continue
				}
				if named[one.NativeID] {
					logging.Debugf("Skipping %s: a resource the run keeps names it", ident)
					continue
				}
				if used[one.ID] {
					logging.Debugf("Skipping %s: another resource still uses it", ident)
					continue
				}
				if !one.Deletable && o.skipLocked && (!o.lift || !one.Liftable) {
					logging.Debugf("Skipping %s: %s", ident, one.NotDeletableReason)
					continue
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
				if defaultVPCs != nil && !o.inDefaultVPC(one, defaultVPCs) {
					continue
				}
				rules := cfg
				if o.namesFrom != nil {
					own := names[one.ID]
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
				at := one.CreatedAt
				if o.timeProp != "" {
					if t := propertyTime(one, o.timeProp); t != nil {
						at = t
					}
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
					if stamped && o.laterSight {
						logging.Debugf("Skipping %s: first seen this run", ident)
						continue
					}
				}
				if !rules.ShouldInclude(config.ResourceValue{Name: aws.String(o.name(one)), Time: at, Tags: one.Tags}) {
					continue
				}
				known.Put(ident, one)
				keep = append(keep, aws.String(ident))
			}
			return keep, nil
		},
		Nuker: o.nuker(&known, driverType),
	}}}
}

// driverResource is a resource type DriverBacked made, with the driver types it lists or deletes.
type driverResource struct {
	*AwsResourceAdapter[*clouddriver.Client]
	covers []string
}

// DriverTypes are the driver types the resource type lists, or deletes along with what it lists,
// which no generic resource type takes as well.
func (d *driverResource) DriverTypes() []string { return d.covers }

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
		return strings.TrimPrefix(v, o.nameTrim)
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

// nuker deletes what the run selected through the driver. First go every resource of each type
// o.alsoAll names, the resources of each type o.also names that reference those selected, and those
// o.before matches, and o.unset clears what those selected name. What o.after matches to the ones
// deleted goes last.
func (o driverOptions) nuker(known *clouddriver.IDs, driverType string) resource.NukerFunc[*clouddriver.Client] {
	// The type's own resources go first, then those of each type AlsoList names, in its order.
	nuke := known.Nuker(o.lift, append([]string{driverType}, o.alsoList...)...)
	if len(o.also) == 0 && len(o.alsoAll) == 0 && len(o.before) == 0 && len(o.after) == 0 && len(o.unset) == 0 {
		return nuke
	}
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, resourceType string, identifiers []*string) []resource.NukeResult {
		for _, typ := range o.alsoAll {
			deleteAll(ctx, d, typ, scope.Region)
		}
		var listed []clouddriver.Resource
		targets := map[string]bool{}
		for _, ident := range identifiers {
			r := known.Listed(aws.ToString(ident))
			listed = append(listed, r)
			targets[r.ID] = true
		}
		if len(o.also) > 0 {
			deleteReferencing(ctx, d, o.also, o.alsoVia, scope.Region, targets)
		}
		for _, m := range o.before {
			deleteMatching(ctx, d, m, scope.Region, listed, nil)
		}
		for _, u := range o.unset {
			unsetFrom(ctx, d, u, listed)
		}
		results := nuke(ctx, d, scope, resourceType, identifiers)
		if len(o.after) == 0 {
			return results
		}
		var deleted []clouddriver.Resource
		gone := map[string]bool{}
		for _, res := range results {
			if res.Error == nil {
				r := known.Listed(res.Identifier)
				deleted = append(deleted, r)
				gone[r.ID] = true
			}
		}
		if len(deleted) == 0 {
			return results
		}
		// What the type's other resources still hold stays, as a snapshot another AMI uses.
		rest, unread, err := d.List(ctx, driverType, []string{scope.Region}, true)
		if err == nil && len(unread) > 0 {
			err = unread[0].Error
		}
		if err != nil {
			logging.Warnf("Could not list %s in %s to see what the resources deleted leave in use: %v", driverType, scope.Region, err)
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
			deleteMatching(ctx, d, m, scope.Region, deleted, held)
		}
		return results
	}
}

// deleteReferencing deletes, type by type in the order types gives, every resource of those types in
// region that references one of targets, and every one that references, or is named by, one of
// another type it deletes: a network interface in a subnet of a VPC being deleted, the internet
// gateway a deleted VPC's gateway attachment names, or an allocation in a pool in a scope of an IPAM
// being deleted. A resource that only references one of its own type, as a security group in another
// VPC whose rule names a group being deleted, is left, and so is one reached only through another
// that names a kept resource of a target's type, as a route table in a kept VPC that routes to a
// peering connection with a deleted one. Within a type, one that another references goes after it,
// as a parent IPAM pool after its child. It logs what it cannot list or delete rather than fail, so
// the delete that needs them fails with AWS's own reason.
func deleteReferencing(ctx context.Context, d *clouddriver.Client, types []string, via map[string][]string, region string, targets map[string]bool) {
	found := map[string][]clouddriver.Resource{}
	for _, typ := range types {
		listed, unread, err := d.List(ctx, typ, []string{region}, false)
		if err == nil && len(unread) > 0 {
			err = unread[0].Error
		}
		if err != nil {
			logging.Warnf("Could not list %s in %s to delete what references the resources being deleted: %v", typ, region, err)
			continue
		}
		found[typ] = listed
	}
	// refers says whether r names one of to, by the properties via allows for r's type.
	refers := func(r clouddriver.Resource, to map[string]bool) bool {
		return slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			return to[ref.ID] && (via[r.Type] == nil || slices.Contains(via[r.Type], ref.Property))
		})
	}
	// owned says whether r belongs to a target, naming it by a property via leaves out, as a group's
	// own rule names it by GroupId even when the rule's source is the group itself. It goes with the
	// target, so a delete that fails leaves it in place.
	owned := func(r clouddriver.Resource) bool {
		return via[r.Type] != nil && slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			return targets[ref.ID] && !slices.Contains(via[r.Type], ref.Property)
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
	for typ, listed := range found {
		reached[typ] = map[string]bool{}
		for _, r := range listed {
			if refers(r, targets) && !owned(r) {
				reach(typ, r)
			}
		}
	}
	// kept says whether r names a resource of a target's type that is not a target, as a route table
	// names the VPC it is in.
	targetTypes := map[string]bool{}
	for id := range targets {
		targetTypes[typeOf(id)] = true
	}
	kept := func(r clouddriver.Resource) bool {
		return slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool {
			return !targets[ref.ID] && targetTypes[typeOf(ref.ID)]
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
				through := slices.ContainsFunc(types, func(other string) bool { return other != typ && refers(r, reached[other]) }) ||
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
				reach(typ, r)
				grew = true
			}
		}
	}
	for _, typ := range types {
		var refs []clouddriver.Resource
		for _, r := range found[typ] {
			if !reached[typ][r.ID] {
				continue
			}
			// What AWS deletes only with the resource, as a VPC's main route table, goes with it.
			if !r.Deletable {
				logging.Debugf("Leaving %s to go with what it references: %s", r.ID, r.NotDeletableReason)
				continue
			}
			refs = append(refs, r)
		}
		for _, round := range inRounds(refs) {
			deleteFirst(ctx, d, typ, round)
		}
	}
}

// inRounds splits found, resources of one type, into the deletes that go one after another: one that
// another of found references waits for it, as a parent IPAM pool waits for its child. Those that
// only wait for each other go together, last.
func inRounds(found []clouddriver.Resource) [][]clouddriver.Resource {
	var rounds [][]clouddriver.Resource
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
		var now, later []clouddriver.Resource
		for _, r := range found {
			if awaited[r.ID] {
				later = append(later, r)
			} else {
				now = append(now, r)
			}
		}
		if len(now) == 0 {
			return append(rounds, later)
		}
		rounds = append(rounds, now)
		found = later
	}
	return rounds
}

// deleteMatching deletes each resource of m's type in region whose property at m.theirs holds a value
// one of from holds at m.ours, unless m spares it given that one, or it holds a value in held, which a
// resource still in place holds. It logs what it cannot list or delete rather than fail.
func deleteMatching(ctx context.Context, d *clouddriver.Client, m match, region string, from []clouddriver.Resource, held map[string]bool) {
	owners := map[string][]clouddriver.Resource{}
	for _, r := range from {
		for _, v := range propertyValues(r, m.ours) {
			owners[v] = append(owners[v], r)
		}
	}
	if len(owners) == 0 {
		return
	}
	listed, unread, err := d.List(ctx, m.driverType, []string{region}, true)
	if err == nil && len(unread) > 0 {
		err = unread[0].Error
	}
	if err != nil {
		logging.Warnf("Could not list %s in %s to delete those that go with the resources deleted: %v", m.driverType, region, err)
		return
	}
	var doomed []clouddriver.Resource
	for _, dep := range listed {
		vals := propertyValues(dep, m.theirs)
		if !slices.ContainsFunc(vals, func(v string) bool {
			return slices.ContainsFunc(owners[v], func(owner clouddriver.Resource) bool { return !m.spare(dep, owner) })
		}) {
			continue
		}
		if slices.ContainsFunc(vals, func(v string) bool { return held[v] }) {
			logging.Debugf("Leaving %s: a resource the run keeps still uses it", dep.ID)
			continue
		}
		if !dep.Deletable {
			logging.Debugf("Leaving %s: %s", dep.ID, dep.NotDeletableReason)
			continue
		}
		doomed = append(doomed, dep)
	}
	deleteFirst(ctx, d, m.driverType, doomed)
}

// unsetFrom removes u's property, through the driver, from each resource one of targets names by one
// of u.via, where it holds that target's value at u.ours. It logs what it cannot read or change rather
// than fail, so the delete that needs it gone fails with AWS's own reason.
func unsetFrom(ctx context.Context, d *clouddriver.Client, u unset, targets []clouddriver.Resource) {
	wants := map[string][]string{}
	var ids []string
	for _, t := range targets {
		vals := propertyValues(t, u.ours)
		for _, ref := range t.References {
			if !slices.Contains(u.via, ref.Property) {
				continue
			}
			if _, seen := wants[ref.ID]; !seen {
				ids = append(ids, ref.ID)
			}
			wants[ref.ID] = append(wants[ref.ID], vals...)
		}
	}
	// The driver reads at most 100 IDs in one get.
	for batch := range slices.Chunk(ids, 100) {
		found, failed, err := d.Get(ctx, batch, true)
		if err != nil {
			logging.Warnf("Could not read what the resources being deleted name, to clear their %s: %v", u.property, err)
			continue
		}
		for _, f := range failed {
			logging.Warnf("Could not read %s to clear its %s: %v", f.ID, u.property, f.Error)
		}
		for _, r := range found {
			if !slices.ContainsFunc(propertyValues(r, u.property), func(v string) bool { return slices.Contains(wants[r.ID], v) }) {
				continue
			}
			if err := d.Update(ctx, r, map[string]any{u.property: nil}); err != nil {
				logging.Warnf("Could not clear the %s of %s, which a resource being deleted needs: %v", u.property, r.ID, err)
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

// deleteAll deletes every resource of typ in region, as Macie's member accounts go before Macie is
// disabled. It logs what it cannot list or delete rather than fail, so the delete that needs them gone
// fails with AWS's own reason.
func deleteAll(ctx context.Context, d *clouddriver.Client, typ, region string) {
	listed, unread, err := d.List(ctx, typ, []string{region}, false)
	if err == nil && len(unread) > 0 {
		err = unread[0].Error
	}
	if err != nil {
		logging.Warnf("Could not list %s in %s to delete them before the resources being deleted: %v", typ, region, err)
		return
	}
	deleteFirst(ctx, d, typ, listed)
}

// deleteFirst deletes found, resources of typ that go with the resources being deleted, before or
// after them, and logs what it deletes and what it cannot.
func deleteFirst(ctx context.Context, d *clouddriver.Client, typ string, found []clouddriver.Resource) {
	// The driver refuses a delete of more than 100 IDs whole.
	for batch := range slices.Chunk(found, 100) {
		results, err := d.Delete(ctx, batch, false)
		if err != nil {
			logging.Warnf("Could not delete the %s that go with the resources being deleted: %v", typ, err)
			continue
		}
		for _, res := range results {
			if res.Error != nil {
				logging.Warnf("Could not delete %s, which goes with a resource being deleted: %v", res.ID, res.Error)
				continue
			}
			logging.Debugf("Deleted %s, which goes with a resource being deleted", res.ID)
		}
	}
}

// typeOf is the driver type a driver ID names, such as AWS::EC2::VPC in
// aws/AWS::EC2::VPC/us-east-1/vpc-0abc.
func typeOf(id string) string {
	_, rest, _ := strings.Cut(id, "/")
	typ, _, _ := strings.Cut(rest, "/")
	return typ
}

// referenced holds the driver ID of every resource a resource of a type o.usedBy names in region.
func (o driverOptions) referenced(ctx context.Context, d *clouddriver.Client, region string) (map[string]bool, error) {
	used := map[string]bool{}
	for _, typ := range o.usedBy {
		found, unread, err := d.List(ctx, typ, []string{region}, false)
		if err == nil && len(unread) > 0 {
			err = unread[0].Error
		}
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
// it, and stamped says so. A run with --exclude-first-seen reads no age from the tag, as cloud-nuke's
// own code reads none. A tag that will not parse, or a stamp that fails, is an error, so the run never
// takes a resource it cannot age for a new one.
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
	now := time.Now().UTC()
	stamp := util.FormatTimestamp(now)
	// The tags keep the shape the cloud gives them: a list of Key and Value, or a map.
	var tags any = []any{map[string]any{"Key": util.FirstSeenTagKey, "Value": stamp}}
	shown := one.Property("Tags")
	switch cur := shown.(type) {
	case []any:
		tags = append(cur, map[string]any{"Key": util.FirstSeenTagKey, "Value": stamp})
	case map[string]any:
		cur[util.FirstSeenTagKey] = stamp
		tags = cur
	}
	err = d.Update(ctx, one, map[string]any{"Tags": tags})
	// With no tags to show the shape, the list is a guess, which a type that keeps its tags as a map
	// refuses with invalidParams. The driver changes nothing on that answer, so the map is tried once.
	var refused *clouddriver.Error
	if shown == nil && errors.As(err, &refused) && refused.Kind == "invalidParams" {
		err = d.Update(ctx, one, map[string]any{"Tags": map[string]any{util.FirstSeenTagKey: stamp}})
	}
	if err != nil {
		return nil, false, fmt.Errorf("the cloud driver could not stamp its first-seen tag: %w", err)
	}
	return &now, true, nil
}

// defaultVPCsIn holds the driver ID and the VPC ID, such as vpc-0abc, of each default VPC in region.
func defaultVPCsIn(ctx context.Context, d *clouddriver.Client, region string) (map[string]bool, error) {
	found, unread, err := d.List(ctx, "AWS::EC2::VPC", []string{region}, true)
	if err == nil && len(unread) > 0 {
		err = unread[0].Error
	}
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
func (n *nativeWhen) DriverTypes() []string             { return n.driver.DriverTypes() }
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
		found, unread, err := d.List(ctx, n.driverType, []string{region}, true)
		if err == nil && len(unread) > 0 {
			err = unread[0].Error
		}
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
