package resources

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/stretchr/testify/require"
)

type mockedLoadBalancers struct {
	DescribeLoadBalancersOutput elasticloadbalancing.DescribeLoadBalancersOutput
	DeleteLoadBalancerOutput    elasticloadbalancing.DeleteLoadBalancerOutput
	DescribeTagsErr             map[string]error
}

func (m mockedLoadBalancers) DescribeLoadBalancers(ctx context.Context, params *elasticloadbalancing.DescribeLoadBalancersInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeLoadBalancersOutput, error) {
	return &m.DescribeLoadBalancersOutput, nil
}

func (m mockedLoadBalancers) DeleteLoadBalancer(ctx context.Context, params *elasticloadbalancing.DeleteLoadBalancerInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DeleteLoadBalancerOutput, error) {
	return &m.DeleteLoadBalancerOutput, nil
}

func (m mockedLoadBalancers) DescribeTags(ctx context.Context, params *elasticloadbalancing.DescribeTagsInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeTagsOutput, error) {
	for _, id := range params.LoadBalancerNames {
		if err := m.DescribeTagsErr[id]; err != nil {
			return nil, err
		}
	}
	tagValue := "dev"
	if len(params.LoadBalancerNames) > 0 && params.LoadBalancerNames[0] == "test-name-2" {
		tagValue = "prod"
	}
	return &elasticloadbalancing.DescribeTagsOutput{
		TagDescriptions: []types.TagDescription{
			{Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String(tagValue)}}},
		},
	}, nil
}

func TestElb_GetAll(t *testing.T) {
	t.Parallel()

	testName1 := "test-name-1"
	testName2 := "test-name-2"
	now := time.Now()
	mock := mockedLoadBalancers{
		DescribeLoadBalancersOutput: elasticloadbalancing.DescribeLoadBalancersOutput{
			LoadBalancerDescriptions: []types.LoadBalancerDescription{
				{
					LoadBalancerName: aws.String(testName1),
					CreatedTime:      aws.Time(now),
				},
				{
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
			expected:  []string{testName1, testName2},
		},
		"nameExclusionFilter": {
			configObj: config.ResourceType{
				ExcludeRule: config.FilterRule{
					NamesRegExp: []config.Expression{{
						RE: *regexp.MustCompile(testName1),
					}}},
			},
			expected: []string{testName2},
		},
		"timeAfterExclusionFilter": {
			configObj: config.ResourceType{
				ExcludeRule: config.FilterRule{
					TimeAfter: aws.Time(now),
				}},
			expected: []string{testName1},
		},
		"tagInclusionFilter": {
			configObj: config.ResourceType{
				IncludeRule: config.FilterRule{
					Tags: map[string]config.Expression{
						"env": {RE: *regexp.MustCompile("^prod$")},
					},
				},
			},
			expected: []string{testName2},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			names, err := listLoadBalancers(context.Background(), mock, resource.Scope{}, tc.configObj)
			require.NoError(t, err)
			require.Equal(t, tc.expected, aws.ToStringSlice(names))
		})
	}
}

func TestElb_GetAll_SkipsOnTagListError(t *testing.T) {
	t.Parallel()

	now := time.Now()
	mock := mockedLoadBalancers{
		DescribeLoadBalancersOutput: elasticloadbalancing.DescribeLoadBalancersOutput{
			LoadBalancerDescriptions: []types.LoadBalancerDescription{
				{LoadBalancerName: aws.String("lb-tag-error"), CreatedTime: aws.Time(now)},
				{LoadBalancerName: aws.String("lb-ok"), CreatedTime: aws.Time(now)},
			},
		},
		DescribeTagsErr: map[string]error{"lb-tag-error": errors.New("AccessDenied")},
	}

	// A load balancer whose tags cannot be read may carry an exclude tag, so it is not nuked.
	names, err := listLoadBalancers(context.Background(), mock, resource.Scope{}, config.ResourceType{})
	require.NoError(t, err)
	require.Equal(t, []string{"lb-ok"}, aws.ToStringSlice(names))
}

func TestElb_NukeAll(t *testing.T) {
	t.Parallel()

	mock := mockedLoadBalancers{
		DeleteLoadBalancerOutput: elasticloadbalancing.DeleteLoadBalancerOutput{},
	}

	err := deleteLoadBalancer(context.Background(), mock, aws.String("test-arn-1"))
	require.NoError(t, err)
}
