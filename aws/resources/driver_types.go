package resources

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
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
