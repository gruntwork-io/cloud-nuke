package resources

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	smithy "github.com/aws/smithy-go"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/stretchr/testify/require"
)

type mockNatGatewayClient struct {
	DescribeNatGatewaysOutput  ec2.DescribeNatGatewaysOutput
	DescribeNatGatewaysOutputs []ec2.DescribeNatGatewaysOutput // for sequential calls
	describeCalls              int
	DeleteNatGatewayOutput     ec2.DeleteNatGatewayOutput
	DescribeVpcsOutput         ec2.DescribeVpcsOutput
	// KnownNatGatewayIds, when set, makes DescribeNatGateways fail as AWS does
	// if NatGatewayIds names an ID outside this list.
	KnownNatGatewayIds []string
	lastDescribeInput  *ec2.DescribeNatGatewaysInput
}

func (m *mockNatGatewayClient) DescribeNatGateways(ctx context.Context, params *ec2.DescribeNatGatewaysInput, optFns ...func(*ec2.Options)) (*ec2.DescribeNatGatewaysOutput, error) {
	m.lastDescribeInput = params
	if m.KnownNatGatewayIds != nil {
		for _, id := range params.NatGatewayIds {
			if !slices.Contains(m.KnownNatGatewayIds, id) {
				return nil, &smithy.GenericAPIError{
					Code:    "NatGatewayNotFound",
					Message: fmt.Sprintf("The Nat gateway %s was not found", id),
				}
			}
		}
	}
	if len(m.DescribeNatGatewaysOutputs) > 0 {
		idx := m.describeCalls
		m.describeCalls++
		if idx >= len(m.DescribeNatGatewaysOutputs) {
			idx = len(m.DescribeNatGatewaysOutputs) - 1
		}
		return &m.DescribeNatGatewaysOutputs[idx], nil
	}
	return &m.DescribeNatGatewaysOutput, nil
}

func (m *mockNatGatewayClient) DeleteNatGateway(ctx context.Context, params *ec2.DeleteNatGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DeleteNatGatewayOutput, error) {
	return &m.DeleteNatGatewayOutput, nil
}

func (m *mockNatGatewayClient) DescribeVpcs(ctx context.Context, params *ec2.DescribeVpcsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	return &m.DescribeVpcsOutput, nil
}

func TestListNatGateways(t *testing.T) {
	t.Parallel()

	now := time.Now()
	tests := map[string]struct {
		gateways []types.NatGateway
		config   config.ResourceType
		expected []string
	}{
		"all gateways": {
			gateways: []types.NatGateway{
				{NatGatewayId: aws.String("ngw-1"), CreateTime: aws.Time(now), Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("test-1")}}},
				{NatGatewayId: aws.String("ngw-2"), CreateTime: aws.Time(now), Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("test-2")}}},
			},
			config:   config.ResourceType{},
			expected: []string{"ngw-1", "ngw-2"},
		},
		"exclude by name": {
			gateways: []types.NatGateway{
				{NatGatewayId: aws.String("ngw-1"), CreateTime: aws.Time(now), Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("skip-this")}}},
				{NatGatewayId: aws.String("ngw-2"), CreateTime: aws.Time(now), Tags: []types.Tag{{Key: aws.String("Name"), Value: aws.String("keep-this")}}},
			},
			config: config.ResourceType{
				ExcludeRule: config.FilterRule{
					NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("skip-.*")}},
				},
			},
			expected: []string{"ngw-2"},
		},
		"skip deleted and deleting states": {
			gateways: []types.NatGateway{
				{NatGatewayId: aws.String("ngw-1"), CreateTime: aws.Time(now), State: types.NatGatewayStateDeleted},
				{NatGatewayId: aws.String("ngw-2"), CreateTime: aws.Time(now), State: types.NatGatewayStateDeleting},
				{NatGatewayId: aws.String("ngw-3"), CreateTime: aws.Time(now), State: types.NatGatewayStateAvailable},
			},
			config:   config.ResourceType{},
			expected: []string{"ngw-3"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mock := &mockNatGatewayClient{
				DescribeNatGatewaysOutput: ec2.DescribeNatGatewaysOutput{
					NatGateways: tc.gateways,
				},
			}

			result, err := listNatGateways(context.Background(), mock, resource.Scope{}, tc.config, false)
			require.NoError(t, err)
			require.Equal(t, tc.expected, aws.ToStringSlice(result))
		})
	}
}

func TestDeleteNatGateway(t *testing.T) {
	t.Parallel()

	mock := &mockNatGatewayClient{}
	err := deleteNatGateway(context.Background(), mock, aws.String("ngw-test"))
	require.NoError(t, err)
}

func TestWaitForNatGatewaysDeleted(t *testing.T) {
	t.Parallel()

	mock := &mockNatGatewayClient{
		DescribeNatGatewaysOutputs: []ec2.DescribeNatGatewaysOutput{
			// First call: one gateway still deleting
			{NatGateways: []types.NatGateway{{NatGatewayId: aws.String("ngw-1"), State: types.NatGatewayStateDeleting}}},
			// Second call: all done
			{NatGateways: []types.NatGateway{}},
		},
	}

	err := waitForNatGatewaysDeleted(context.Background(), mock, []string{"ngw-1"})
	require.NoError(t, err)
	require.GreaterOrEqual(t, mock.describeCalls, 2)
}

func TestWaitForNatGatewaysDeletedWhenAwsForgotOne(t *testing.T) {
	t.Parallel()

	// AWS still knows ngw-1 as deleted but no longer knows ngw-gone at all.
	mock := &mockNatGatewayClient{KnownNatGatewayIds: []string{"ngw-1"}}

	err := waitForNatGatewaysDeleted(context.Background(), mock, []string{"ngw-1", "ngw-gone"})
	require.NoError(t, err)

	require.NotNil(t, mock.lastDescribeInput)
	require.Empty(t, mock.lastDescribeInput.NatGatewayIds)
	require.Contains(t, mock.lastDescribeInput.Filter, types.Filter{
		Name:   aws.String("nat-gateway-id"),
		Values: []string{"ngw-1", "ngw-gone"},
	})
}
