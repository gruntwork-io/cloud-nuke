package resources

import (
	"context"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"

	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
)

// maxDescribeDomainsPerRequest is the AWS limit for DescribeDomains API
const maxDescribeDomainsPerRequest = 5

// OpenSearchDomainsAPI defines the interface for OpenSearch operations.
type OpenSearchDomainsAPI interface {
	AddTags(ctx context.Context, params *opensearch.AddTagsInput, optFns ...func(*opensearch.Options)) (*opensearch.AddTagsOutput, error)
	DeleteDomain(ctx context.Context, params *opensearch.DeleteDomainInput, optFns ...func(*opensearch.Options)) (*opensearch.DeleteDomainOutput, error)
	DescribeDomains(ctx context.Context, params *opensearch.DescribeDomainsInput, optFns ...func(*opensearch.Options)) (*opensearch.DescribeDomainsOutput, error)
	ListDomainNames(ctx context.Context, params *opensearch.ListDomainNamesInput, optFns ...func(*opensearch.Options)) (*opensearch.ListDomainNamesOutput, error)
	ListTags(ctx context.Context, params *opensearch.ListTagsInput, optFns ...func(*opensearch.Options)) (*opensearch.ListTagsOutput, error)
}

// NewOpenSearchDomains creates a new OpenSearchDomains resource using the generic resource pattern.
func NewOpenSearchDomains() AwsResource {
	return NewAwsResource(&resource.Resource[OpenSearchDomainsAPI]{
		ResourceTypeName: "opensearch-domain",
		BatchSize:        10,
		InitClient: WrapAwsInitClient(func(r *resource.Resource[OpenSearchDomainsAPI], cfg aws.Config) {
			r.Scope.Region = cfg.Region
			r.Client = opensearch.NewFromConfig(cfg)
		}),
		ConfigGetter: func(c config.Config) config.ResourceType {
			return c.OpenSearchDomain
		},
		Lister: listOpenSearchDomains,
		Nuker:  resource.ConcurrentDeleteThenWaitAll(deleteOpenSearchDomain, waitForOpenSearchDomainsDeleted),
	})
}

// listOpenSearchDomains queries AWS for all active domains that meet the nuking criteria.
// OpenSearch Domains do not have resource timestamps, so we use the first-seen tagging pattern.
func listOpenSearchDomains(ctx context.Context, client OpenSearchDomainsAPI, scope resource.Scope, cfg config.ResourceType) ([]*string, error) {
	domains, err := getAllActiveOpenSearchDomains(ctx, client)
	if err != nil {
		return nil, err
	}

	excludeFirstSeenTag, err := util.GetBoolFromContext(ctx, util.ExcludeFirstSeenTagKey)
	if err != nil {
		return nil, err
	}

	var domainsToNuke []*string
	for _, domain := range domains {
		var firstSeenTime *time.Time

		// Single ListTags call per domain — used for both first-seen and tag filtering
		tags, err := getOpenSearchDomainTags(ctx, client, domain.ARN)
		if err != nil {
			logging.Debugf("Error getting tags for OpenSearch domain %s: %v", aws.ToString(domain.DomainName), err)
			tags = map[string]string{}
		}

		if !excludeFirstSeenTag {
			firstSeenTime = parseFirstSeenTag(tags)
		}

		if !excludeFirstSeenTag && firstSeenTime == nil {
			err := setOpenSearchFirstSeenTag(ctx, client, domain.ARN, time.Now().UTC())
			if err != nil {
				logging.Debugf("Error setting first seen tag for OpenSearch domain %s: %v", aws.ToString(domain.DomainName), err)
			} else if cfg.HasTimeFilter() {
				// The tag is this run's clock, so a time filter leaves the
				// domain for a later run. The age is known, and the domain
				// is not one whose age could not be read.
				continue
			}
		}

		if cfg.ShouldInclude(config.ResourceValue{
			Name: domain.DomainName,
			Time: firstSeenTime,
			Tags: tags,
		}) {
			domainsToNuke = append(domainsToNuke, domain.DomainName)
		}
	}

	return domainsToNuke, nil
}

// parseFirstSeenTag extracts the first-seen timestamp from a tags map (no API call).
func parseFirstSeenTag(tags map[string]string) *time.Time {
	value, ok := tags[firstSeenTagKey]
	if !ok {
		return nil
	}
	parsed, err := util.ParseTimestamp(aws.String(value))
	if err != nil {
		logging.Debugf("Error parsing first-seen tag value %q: %v", value, err)
		return nil
	}
	return parsed
}

// getAllActiveOpenSearchDomains filters all active OpenSearch domains, which are those that have the `Created` flag true and `Deleted` flag false.
// Note: ListDomainNames API does not support pagination but returns all domains.
// DescribeDomains API has a limit of 5 domains per request, so we batch accordingly.
func getAllActiveOpenSearchDomains(ctx context.Context, client OpenSearchDomainsAPI) ([]types.DomainStatus, error) {
	resp, err := client.ListDomainNames(ctx, &opensearch.ListDomainNamesInput{})
	if err != nil {
		return nil, err
	}

	if len(resp.DomainNames) == 0 {
		return nil, nil
	}

	// Collect all domain names
	allDomainNames := make([]string, 0, len(resp.DomainNames))
	for _, domain := range resp.DomainNames {
		allDomainNames = append(allDomainNames, aws.ToString(domain.DomainName))
	}

	// DescribeDomains API has a limit of 5 domains per request, batch accordingly
	var filteredDomains []types.DomainStatus
	for i := 0; i < len(allDomainNames); i += maxDescribeDomainsPerRequest {
		end := i + maxDescribeDomainsPerRequest
		if end > len(allDomainNames) {
			end = len(allDomainNames)
		}
		batch := allDomainNames[i:end]

		describedDomains, err := client.DescribeDomains(ctx, &opensearch.DescribeDomainsInput{
			DomainNames: batch,
		})
		if err != nil {
			return nil, err
		}

		for _, domain := range describedDomains.DomainStatusList {
			if aws.ToBool(domain.Created) && !aws.ToBool(domain.Deleted) {
				filteredDomains = append(filteredDomains, domain)
			}
		}
	}

	return filteredDomains, nil
}

// getOpenSearchDomainTags retrieves all tags for an OpenSearch domain as a map.
func getOpenSearchDomainTags(ctx context.Context, client OpenSearchDomainsAPI, domainARN *string) (map[string]string, error) {
	output, err := client.ListTags(ctx, &opensearch.ListTagsInput{ARN: domainARN})
	if err != nil {
		return nil, err
	}
	return util.ConvertOpenSearchTagsToMap(output.TagList), nil
}

// setOpenSearchFirstSeenTag tags an OpenSearch Domain identified by the given ARN when it's first seen by cloud-nuke
func setOpenSearchFirstSeenTag(ctx context.Context, client OpenSearchDomainsAPI, domainARN *string, timestamp time.Time) error {
	logging.Debugf("Tagging the OpenSearch Domain with ARN %s with first seen timestamp", aws.ToString(domainARN))
	firstSeenTime := util.FormatTimestamp(timestamp)

	input := &opensearch.AddTagsInput{
		ARN: domainARN,
		TagList: []types.Tag{
			{
				Key:   aws.String(firstSeenTagKey),
				Value: aws.String(firstSeenTime),
			},
		},
	}

	_, err := client.AddTags(ctx, input)
	if err != nil {
		return err
	}

	return nil
}

// deleteOpenSearchDomain deletes a single OpenSearch domain.
func deleteOpenSearchDomain(ctx context.Context, client OpenSearchDomainsAPI, domainName *string) error {
	input := &opensearch.DeleteDomainInput{DomainName: domainName}
	_, err := client.DeleteDomain(ctx, input)
	if err != nil {
		return err
	}
	return nil
}

// waitForOpenSearchDomainsDeleted waits for all OpenSearch domains to be fully deleted.
func waitForOpenSearchDomainsDeleted(ctx context.Context, client OpenSearchDomainsAPI, names []string) error {
	return util.PollUntil(ctx,
		"OpenSearch Domains deletion",
		// Wait a maximum of 20 minutes: 20 seconds in between, up to 60 times
		20*time.Second, 20*time.Minute,
		func(ctx context.Context) (bool, error) {
			remaining := 0
			for batch := range slices.Chunk(names, maxDescribeDomainsPerRequest) {
				resp, err := client.DescribeDomains(ctx, &opensearch.DescribeDomainsInput{DomainNames: batch})
				if err != nil {
					return false, err
				}
				remaining += len(resp.DomainStatusList)
			}
			if remaining > 0 {
				logging.Infof("Waiting for %d OpenSearch Domains to be deleted", remaining)
				return false, nil
			}
			return true, nil
		},
	)
}
