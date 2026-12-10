package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/stretchr/testify/require"
)

// genericOf starts a stand-in driver holding resources and describing types, and returns the generic
// resource type for the first of types, initialized for us-east-1.
func genericOf(t *testing.T, types []clouddriver.Type, resources []clouddriver.Resource) AwsResource {
	t.Helper()
	for i := range resources {
		resources[i].NativeID = strings.SplitN(resources[i].ID, "/", 4)[3]
	}
	clouddrivertest.Use(t, "aws", resources)
	clouddrivertest.UseTypes(t, types)
	stands++
	account := fmt.Sprintf("%012d", stands)
	driverAccount = func(context.Context, aws.Config) (string, error) { return account, nil }
	t.Cleanup(func() { driverAccount = accountOf })
	described, err := DriverTypes(context.Background(), aws.Config{Region: "us-east-1"})
	require.NoError(t, err)
	require.Equal(t, types, described)
	r := NewGeneric(described[0])
	r.Init(aws.Config{Region: "us-east-1"}, account)
	return r
}

func TestAGenericTypeListsFiltersAndDeletesThroughTheDriver(t *testing.T) {
	const typ = "AWS::EC2::ClientVpnEndpoint"
	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	id := func(name string) string { return "aws/" + typ + "/us-east-1/cvpn-" + name }
	r := genericOf(t, []clouddriver.Type{{
		Type: typ, ScopeKinds: []string{"region"}, Methods: []string{"list", "get", "delete"}, Taggable: true,
		Sources: map[string]json.RawMessage{"createdAt": json.RawMessage(`{"property":"CreationTime"}`)},
	}}, []clouddriver.Resource{
		{ID: id("old"), Type: typ, Scope: "us-east-1", Name: "app-old", CreatedAt: &old, Tags: map[string]string{"team": "a"}, Deletable: true},
		{ID: id("new"), Type: typ, Scope: "us-east-1", Name: "app-new", CreatedAt: &recent, Tags: map[string]string{"team": "a"}, Deletable: true},
		{ID: id("other-team"), Type: typ, Scope: "us-east-1", Name: "app-other", CreatedAt: &old, Tags: map[string]string{"team": "b"}, Deletable: true},
		{ID: id("unnamed"), Type: typ, Scope: "us-east-1", Name: "db", CreatedAt: &old, Tags: map[string]string{"team": "a"}, Deletable: true},
		{ID: id("locked"), Type: typ, Scope: "us-east-1", Name: "app-locked", CreatedAt: &old, Tags: map[string]string{"team": "a"}, NotDeletableReason: "AWS keeps it"},
		{ID: id("unread"), Type: typ, Scope: "us-east-1", Deletable: false, ReadError: &clouddriver.Error{Kind: "accessDenied"}},
		{ID: "aws/" + typ + "/us-west-2/cvpn-elsewhere", Type: typ, Scope: "us-west-2", Name: "app-elsewhere", CreatedAt: &old, Tags: map[string]string{"team": "a"}, Deletable: true},
	})
	require.Equal(t, "ec2-client-vpn-endpoint", r.ResourceName())

	// The type's section is the one under its config key, with the fields any section has.
	cutoff := time.Now().Add(-24 * time.Hour)
	cfg := config.Config{Generic: map[string]*config.ResourceType{"EC2ClientVpnEndpoint": {
		IncludeRule: config.FilterRule{
			NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^app-")}},
			Tags:        map[string]config.Expression{"team": {RE: *regexp.MustCompile("^a$")}},
		},
		ExcludeRule: config.FilterRule{TimeAfter: &cutoff},
	}}}
	ids, err := r.GetAndSetIdentifiers(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"cvpn-old"}, ids, "only the old app the team owns, in the region, that the driver can delete")

	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].Error)
	require.Equal(t, []string{id("old")}, clouddrivertest.Deleted(t))
}

// A type that lives in no region is listed once, in the driver's global scope, and a time filter
// leaves out and counts a resource that reports no creation time, so the scan warns about it.
func TestAGlobalUndatedGenericTypeListsTheGlobalScope(t *testing.T) {
	const typ = "AWS::Route53::HealthCheck"
	r := genericOf(t, []clouddriver.Type{{Type: typ, ScopeKinds: []string{"global"}, Methods: []string{"list", "delete"}, Taggable: true}}, []clouddriver.Resource{
		{ID: "aws/" + typ + "/global/hc-1", Type: typ, Scope: "global", Name: "hc", Tags: map[string]string{}, Deletable: true},
	})
	require.Equal(t, "route53-health-check", r.ResourceName())
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"hc-1"}, ids)

	cutoff := time.Now().Add(-time.Hour)
	_, key := clouddriver.Type{Type: typ}.Names()
	timeFiltered := config.Config{Generic: map[string]*config.ResourceType{key: {ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}}
	ids, err = r.GetAndSetIdentifiers(context.Background(), timeFiltered)
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount())
}
