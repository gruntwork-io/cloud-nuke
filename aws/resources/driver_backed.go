package resources

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
)

// DriverBackedOption changes how a driver-backed resource type matches cloud-nuke's own code for it.
type DriverBackedOption func(*driverOptions)

type driverOptions struct {
	byName     bool
	nameTag    string
	nameProp   string
	global     bool
	skipLocked bool
	lift       bool
	// also are the driver types whose resources that reference one being deleted go first.
	also []string
	// keep holds each rule a resource's full data must meet to be listed.
	keep []func(clouddriver.Resource) bool
}

// fullData reports whether a list must ask for each resource's full data, which an option reads.
func (o driverOptions) fullData() bool { return o.nameProp != "" || len(o.keep) > 0 }

// NameFromProperty has the config's names_regex match a property of the resource, a dotted path in
// the cloud's own description of it, as cloud-nuke's own code matches an ACM certificate's
// DomainName.
func NameFromProperty(path string) DriverBackedOption {
	return func(o *driverOptions) { o.nameProp = path }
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
	noTime := false
	if a, ok := r.(interface{ ReportsNoCreationTime() bool }); ok {
		noTime = a.ReportsNoCreationTime()
	}
	var known clouddriver.IDs
	return NewAwsResource(&resource.Resource[*clouddriver.Client]{
		ResourceTypeName: r.ResourceName(),
		BatchSize:        r.MaxBatchSize(),
		NoCreationTime:   noTime,
		InitClient: WrapAwsInitClient(func(res *resource.Resource[*clouddriver.Client], cfg aws.Config) {
			res.Scope.Region = cfg.Region
			if o.global {
				res.Scope.Region = "global"
			}
			ctx := context.Background()
			account, err := driverAccount(ctx, cfg)
			if err != nil {
				res.InitializationError = err
				return
			}
			if res.Client, err = clouddriver.Open(ctx, path, account); err != nil {
				res.InitializationError = err
			}
		}),
		ConfigGetter: r.GetAndSetResourceConfig,
		Lister: func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
			found, unread, err := d.List(ctx, driverType, []string{scope.Region}, o.fullData())
			if err != nil {
				return nil, err
			}
			if len(unread) > 0 {
				return nil, fmt.Errorf("the cloud driver could not read %s in %s: %w", driverType, scope.Region, unread[0].Error)
			}
			var keep []*string
			for _, one := range found {
				ident := one.CloudID
				if !one.Deletable && o.skipLocked && !(o.lift && one.Liftable) {
					logging.Debugf("Skipping %s: %s", ident, one.NotDeletableReason)
					continue
				}
				if slices.ContainsFunc(o.keep, func(keep func(clouddriver.Resource) bool) bool { return !keep(one) }) {
					continue
				}
				if o.byName {
					ident = one.Name
				}
				if !cfg.ShouldInclude(config.ResourceValue{Name: aws.String(o.name(one)), Time: one.CreatedAt, Tags: one.Tags}) {
					continue
				}
				known.Put(ident, one)
				keep = append(keep, aws.String(ident))
			}
			return keep, nil
		},
		Nuker: o.nuker(&known),
	})
}

// name is what the config's names_regex matches for one: the value of the tag o names, if o names
// one; else its name; else, for a type with no name of its own, its identifier, as cloud-nuke's own
// code names such a type.
func (o driverOptions) name(one clouddriver.Resource) string {
	switch {
	case o.nameTag != "":
		return one.Tags[o.nameTag]
	case o.nameProp != "":
		v, _ := one.Property(o.nameProp).(string)
		return v
	case one.Name != "":
		return one.Name
	default:
		return one.CloudID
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

// nuker deletes what the run selected through the driver, after the resources of each type o.also
// names that reference them.
func (o driverOptions) nuker(known *clouddriver.IDs) resource.NukerFunc[*clouddriver.Client] {
	nuke := known.Nuker(o.lift)
	if len(o.also) == 0 {
		return nuke
	}
	return func(ctx context.Context, d *clouddriver.Client, scope resource.Scope, resourceType string, identifiers []*string) []resource.NukeResult {
		targets := map[string]bool{}
		for _, ident := range identifiers {
			targets[known.Listed(aws.ToString(ident)).ID] = true
		}
		for _, dep := range o.also {
			deleteReferencing(ctx, d, dep, scope.Region, targets)
		}
		return nuke(ctx, d, scope, resourceType, identifiers)
	}
}

// deleteReferencing deletes every resource of typ in region that references one of targets, logging
// what it could not.
func deleteReferencing(ctx context.Context, d *clouddriver.Client, typ, region string, targets map[string]bool) {
	found, unread, err := d.List(ctx, typ, []string{region}, false)
	if err == nil && len(unread) > 0 {
		err = unread[0].Error
	}
	if err != nil {
		logging.Warnf("Could not list %s in %s to delete what references the resources being deleted: %v", typ, region, err)
		return
	}
	var refs []clouddriver.Resource
	for _, r := range found {
		if slices.ContainsFunc(r.References, func(ref clouddriver.Reference) bool { return targets[ref.ID] }) {
			refs = append(refs, r)
		}
	}
	if len(refs) == 0 {
		return
	}
	results, err := d.Delete(ctx, refs, false)
	if err != nil {
		logging.Warnf("Could not delete the %s that reference the resources being deleted: %v", typ, err)
		return
	}
	for _, res := range results {
		if res.Error != nil {
			logging.Warnf("Could not delete %s, which references a resource being deleted: %v", res.ID, res.Error)
		}
	}
}
