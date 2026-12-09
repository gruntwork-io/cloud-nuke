package resources

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
)

// DriverTypes describes every type the AWS cloud driver knows, asking the driver configured for the
// account cfg's credentials belong to.
func DriverTypes(ctx context.Context, cfg aws.Config) ([]clouddriver.Type, error) {
	account, err := driverAccount(ctx, cfg)
	if err != nil {
		return nil, err
	}
	d, err := clouddriver.Open(ctx, clouddriver.Path("aws"), account)
	if err != nil {
		return nil, err
	}
	return d.Types(ctx)
}

// NewGeneric is a resource type of its own for the driver type t, named as t.Names says, which lists
// and deletes t's resources through the driver. Its config section's filters match the name, tags and
// creation time the driver reports, and it leaves out what the driver says cannot be deleted.
func NewGeneric(t clouddriver.Type) AwsResource {
	name, key := t.Names()
	base := NewAwsResource(&resource.Resource[*clouddriver.Client]{
		ResourceTypeName: name,
		NoCreationTime:   !t.Dated(),
		ConfigGetter:     func(c config.Config) config.ResourceType { return c.Section(key) },
	})
	opts := []DriverBackedOption{SkipUndeletable()}
	if t.Global() {
		opts = append(opts, Global())
	}
	return DriverBacked(base, t.Type, opts...)
}
