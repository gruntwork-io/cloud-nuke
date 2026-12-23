package resources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/smithy-go"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/stretchr/testify/require"
)

type mockedElbV2 struct {
	LoadBalancersV2API
	DescribeLoadBalancersOutput    elasticloadbalancingv2.DescribeLoadBalancersOutput
	ErrDescribeLoadBalancersOutput error
	DeleteLoadBalancerOutput       elasticloadbalancingv2.DeleteLoadBalancerOutput
	DescribeTagsErr                map[string]error
}

func (m mockedElbV2) DescribeLoadBalancers(ctx context.Context, params *elasticloadbalancingv2.DescribeLoadBalancersInput, optFns ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DescribeLoadBalancersOutput, error) {
	return &m.DescribeLoadBalancersOutput, m.ErrDescribeLoadBalancersOutput
}

func (m mockedElbV2) DeleteLoadBalancer(ctx context.Context, params *elasticloadbalancingv2.DeleteLoadBalancerInput, optFns ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DeleteLoadBalancerOutput, error) {
	return &m.DeleteLoadBalancerOutput, nil
}

func (m mockedElbV2) DescribeTags(ctx context.Context, params *elasticloadbalancingv2.DescribeTagsInput, optFns ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DescribeTagsOutput, error) {
	for _, id := range params.ResourceArns {
		if err := m.DescribeTagsErr[id]; err != nil {
			return nil, err
		}
	}
	tagValue := "dev"
	if len(params.ResourceArns) > 0 && params.ResourceArns[0] == "test-arn-2" {
		tagValue = "prod"
	}
	return &elasticloadbalancingv2.DescribeTagsOutput{
		TagDescriptions: []types.TagDescription{
			{Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String(tagValue)}}},
		},
	}, nil
}

func TestElbV2_GetAll(t *testing.T) {
	t.Parallel()
	testName1 := "test-name-1"
	testArn1 := "test-arn-1"
	testName2 := "test-name-2"
	testArn2 := "test-arn-2"
	now := time.Now()
	mock := mockedElbV2{
		DescribeLoadBalancersOutput: elasticloadbalancingv2.DescribeLoadBalancersOutput{
			LoadBalancers: []types.LoadBalancer{
				{
					LoadBalancerArn:  aws.String(testArn1),
					LoadBalancerName: aws.String(testName1),
					CreatedTime:      aws.Time(now),
				},
				{
					LoadBalancerArn:  aws.String(testArn2),
					LoadBalancerName: aws.String(testName2),
					CreatedTime:      aws.Time(now.Add(1)),
				},
			},
		},
	}

	tests := map[string]struct {
		configObj config.ResourceType
		expected  []string
	}{
		"emptyFilter": {
			configObj: config.ResourceType{},
			expected:  []string{testArn1, testArn2},
		},
		"nameExclusionFilter": {
			configObj: config.ResourceType{
				ExcludeRule: config.FilterRule{
					NamesRegExp: []config.Expression{{
						RE: *regexp.MustCompile(testName1),
					}}},
			},
			expected: []string{testArn2},
		},
		"timeAfterExclusionFilter": {
			configObj: config.ResourceType{
				ExcludeRule: config.FilterRule{
					TimeAfter: aws.Time(now),
				}},
			expected: []string{testArn1},
		},
		"tagInclusionFilter": {
			configObj: config.ResourceType{
				IncludeRule: config.FilterRule{
					Tags: map[string]config.Expression{
						"env": {RE: *regexp.MustCompile("^prod$")},
					},
				},
			},
			expected: []string{testArn2},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			names, err := listLoadBalancersV2(context.Background(), mock, resource.Scope{}, tc.configObj)
			require.NoError(t, err)
			require.Equal(t, tc.expected, aws.ToStringSlice(names))
		})
	}
}

func TestElbV2_GetAll_SkipsOnTagListError(t *testing.T) {
	t.Parallel()

	now := time.Now()
	mock := mockedElbV2{
		DescribeLoadBalancersOutput: elasticloadbalancingv2.DescribeLoadBalancersOutput{
			LoadBalancers: []types.LoadBalancer{
				{LoadBalancerArn: aws.String("arn-tag-error"), LoadBalancerName: aws.String("lb-tag-error"), CreatedTime: aws.Time(now)},
				{LoadBalancerArn: aws.String("arn-ok"), LoadBalancerName: aws.String("lb-ok"), CreatedTime: aws.Time(now)},
			},
		},
		DescribeTagsErr: map[string]error{"arn-tag-error": errors.New("AccessDenied")},
	}

	// A load balancer whose tags cannot be read may carry an exclude tag, so it is not nuked.
	arns, err := listLoadBalancersV2(context.Background(), mock, resource.Scope{}, config.ResourceType{})
	require.NoError(t, err)
	require.Equal(t, []string{"arn-ok"}, aws.ToStringSlice(arns))
}

type errMockLoadBalancerNotFound struct{}

func (e errMockLoadBalancerNotFound) Error() string {
	return fmt.Sprintf("%s: %s", e.ErrorCode(), e.ErrorMessage())
}

func (e errMockLoadBalancerNotFound) ErrorCode() string {
	return "LoadBalancerNotFound"
}

func (e errMockLoadBalancerNotFound) ErrorMessage() string {
	return "The specified load balancer does not exist."
}

func (e errMockLoadBalancerNotFound) ErrorFault() smithy.ErrorFault {
	return smithy.FaultServer
}

func TestElbV2_NukeAll(t *testing.T) {
	t.Parallel()
	var eLBNotFound errMockLoadBalancerNotFound
	mock := mockedElbV2{
		DescribeLoadBalancersOutput:    elasticloadbalancingv2.DescribeLoadBalancersOutput{},
		ErrDescribeLoadBalancersOutput: eLBNotFound,
		DeleteLoadBalancerOutput:       elasticloadbalancingv2.DeleteLoadBalancerOutput{},
	}

	// Test the delete function
	err := deleteLoadBalancerV2(context.Background(), mock, aws.String("test-arn-1"))
	require.NoError(t, err)

	// Test the wait function (returns nil because LoadBalancerNotFound means it's deleted)
	err = waitForLoadBalancerV2Deleted(context.Background(), mock, aws.String("test-arn-1"))
	require.NoError(t, err)
}
