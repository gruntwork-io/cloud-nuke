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
	"github.com/gruntwork-io/cloud-nuke/util"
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

// undatedUpdatable is a generic type the driver reports no creation time for and can update.
func undatedUpdatable(typ string) clouddriver.Type {
	return clouddriver.Type{Type: typ, ScopeKinds: []string{"region"}, Methods: []string{"list", "delete", "update"}, Taggable: true}
}

// olderThanAnHour is a config whose section for typ keeps only what is more than an hour old, as
// --older-than 1h does.
func olderThanAnHour(typ string) config.Config {
	cutoff := time.Now().Add(-time.Hour)
	_, key := clouddriver.Type{Type: typ}.Names()
	return config.Config{Generic: map[string]*config.ResourceType{key: {ExcludeRule: config.FilterRule{TimeAfter: &cutoff}}}}
}

// An undated generic type the driver can update is aged by its first-seen tag: the first listing
// stamps the tag through an update, keeping the resource's own tags, and a time filter leaves the
// resource out as too new; a later listing that finds the tag old enough keeps it.
func TestAnUndatedGenericTypeIsAgedByItsFirstSeenTag(t *testing.T) {
	const typ = "AWS::ApiGateway::ClientCertificate"
	id := "aws/" + typ + "/us-east-1/cert-1"
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	r := genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
		{ID: id, Type: typ, Scope: "us-east-1", Name: "cert", Deletable: true, Tags: map[string]string{"team": "a"}, Properties: json.RawMessage(`{"Tags":[{"Key":"team","Value":"a"}]}`)},
	})
	ids, err := r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
	require.NoError(t, err)
	require.Empty(t, ids, "first seen now, so too new")
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], id+` {"Tags":[{"Key":"team","Value":"a"},{"Key":"`+util.FirstSeenTagKey+`","Value":"`), updates[0])

	seen := util.FormatTimestamp(time.Now().Add(-48 * time.Hour))
	r = genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
		{ID: id, Type: typ, Scope: "us-east-1", Name: "cert", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: seen}, Properties: json.RawMessage(`{"Tags":[{"Key":"` + util.FirstSeenTagKey + `","Value":"` + seen + `"}]}`)},
	})
	ids, err = r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
	require.NoError(t, err)
	require.Equal(t, []string{"cert-1"}, ids, "first seen two days ago")
	require.Equal(t, []string{""}, clouddrivertest.Updated(t), "a tag already there is only read")
}

// An undated generic type the driver cannot update is not stamped, so a time filter leaves its
// resources out and counts them as undated.
func TestAnUndatedGenericTypeWithNoUpdateIsNotStamped(t *testing.T) {
	const typ = "AWS::EC2::ClientVpnEndpoint"
	r := genericOf(t, []clouddriver.Type{{Type: typ, ScopeKinds: []string{"region"}, Methods: []string{"list", "delete"}, Taggable: true}}, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/cvpn-1", Type: typ, Scope: "us-east-1", Name: "vpn", Deletable: true, Properties: json.RawMessage(`{}`)},
	})
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount())
	require.Equal(t, []string{""}, clouddrivertest.Updated(t))
}

// A dated generic type is never stamped, even for a resource whose creation time the driver did not
// read.
func TestADatedGenericTypeIsNotStamped(t *testing.T) {
	const typ = "AWS::EC2::ClientVpnEndpoint"
	dated := undatedUpdatable(typ)
	dated.Sources = map[string]json.RawMessage{"createdAt": json.RawMessage(`{"property":"CreationTime"}`)}
	old := time.Now().Add(-48 * time.Hour)
	r := genericOf(t, []clouddriver.Type{dated}, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/cvpn-old", Type: typ, Scope: "us-east-1", Name: "old", CreatedAt: &old, Deletable: true, Properties: json.RawMessage(`{}`)},
		{ID: "aws/" + typ + "/us-east-1/cvpn-unread", Type: typ, Scope: "us-east-1", Name: "unread", Deletable: true, Properties: json.RawMessage(`{}`)},
	})
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
	require.NoError(t, err)
	require.Equal(t, []string{"cvpn-old"}, ids)
	require.Equal(t, []string{""}, clouddrivertest.Updated(t))
}

// --exclude-first-seen turns the stamp off for a generic type; a run without it stamps.
func TestExcludeFirstSeenStampsNoGenericResource(t *testing.T) {
	const typ = "AWS::ApiGateway::ClientCertificate"
	r := genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/cert-1", Type: typ, Scope: "us-east-1", Name: "vpn", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	})
	excluded := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, true)
	ids, err := r.GetAndSetIdentifiers(excluded, olderThanAnHour(typ))
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Equal(t, []string{""}, clouddrivertest.Updated(t), "no stamp with --exclude-first-seen")

	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	_, err = r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
	require.NoError(t, err)
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/cert-1 "), "a stamp without it: %s", updates[0])
}

// A generic resource the driver says cannot be deleted is left out before it is stamped, so the run
// writes no tag on what it could never delete.
func TestAnUndeletableGenericResourceIsNotStamped(t *testing.T) {
	const typ = "AWS::ApiGateway::ClientCertificate"
	r := genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
		{ID: "aws/" + typ + "/us-east-1/cert-locked", Type: typ, Scope: "us-east-1", Name: "locked", NotDeletableReason: "AWS keeps it", Properties: json.RawMessage(`{"Tags":[]}`)},
		{ID: "aws/" + typ + "/us-east-1/cert-free", Type: typ, Scope: "us-east-1", Name: "free", Deletable: true, Properties: json.RawMessage(`{"Tags":[]}`)},
	})
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	_, err := r.GetAndSetIdentifiers(run, config.Config{})
	require.NoError(t, err)
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1)
	require.True(t, strings.HasPrefix(updates[0], "aws/"+typ+"/us-east-1/cert-free "), updates[0])
}

// A resource whose Tags is null shows no shape for its tags, so it is stamped with a list of them
// first; a type that keeps its tags as a map refuses the list with invalidParams, so the stamp is sent
// once more as a map. A refusal of any other kind is not tried again, and the resource is left out.
func TestAStampRefusedAsAListIsSentAsAMap(t *testing.T) {
	const typ = "AWS::Glue::Workflow"
	mapped, denied := "aws/"+typ+"/us-east-1/flow-1/map-tags", "aws/"+typ+"/us-east-1/flow-2/map-tags-denied"
	r := genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
		{ID: mapped, Type: typ, Scope: "us-east-1", Name: "mapped", Deletable: true, Properties: json.RawMessage(`{"Tags":null}`)},
		{ID: denied, Type: typ, Scope: "us-east-1", Name: "denied", Deletable: true, Properties: json.RawMessage(`{"Tags":null}`)},
	})
	run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
	ids, err := r.GetAndSetIdentifiers(run, config.Config{})
	require.NoError(t, err)
	require.Equal(t, []string{"flow-1/map-tags"}, ids, "the one the run could not stamp is left out")
	updates := clouddrivertest.Updated(t)
	require.Len(t, updates, 1, "no second try after accessDenied")
	require.True(t, strings.HasPrefix(updates[0], mapped+` {"Tags":{"`+util.FirstSeenTagKey+`":"`), updates[0])
}

// A type that keeps its tags anywhere but a top-level Tags, as a Client VPN endpoint keeps them in
// TagSpecifications and a Route 53 health check in HealthCheckTags, is not stamped, since the driver
// refuses a Tags it does not have: its resources have no age, so a time filter leaves them out and
// counts them, and a run with no time filter keeps them.
func TestAGenericTypeWithItsTagsElsewhereIsNotStamped(t *testing.T) {
	for typ, props := range map[string]string{
		"AWS::EC2::ClientVpnEndpoint": `{"TagSpecifications":[{"ResourceType":"client-vpn-endpoint","Tags":[{"Key":"team","Value":"a"}]}]}`,
		"AWS::Route53::HealthCheck":   `{"HealthCheckTags":[{"Key":"team","Value":"a"}]}`,
		"AWS::Cognito::IdentityPool":  `{}`,
	} {
		t.Run(typ, func(t *testing.T) {
			id := "aws/" + typ + "/us-east-1/res-1"
			r := genericOf(t, []clouddriver.Type{undatedUpdatable(typ)}, []clouddriver.Resource{
				{ID: id, Type: typ, Scope: "us-east-1", Name: "res", Deletable: true, Tags: map[string]string{"team": "a"}, Properties: json.RawMessage(props)},
			})
			run := context.WithValue(context.Background(), util.ExcludeFirstSeenTagKey, false)
			ids, err := r.GetAndSetIdentifiers(run, olderThanAnHour(typ))
			require.NoError(t, err)
			require.Empty(t, ids)
			require.Equal(t, 1, r.(interface{ UndatedCount() int }).UndatedCount())
			ids, err = r.GetAndSetIdentifiers(run, config.Config{})
			require.NoError(t, err)
			require.Equal(t, []string{"res-1"}, ids)
			require.Equal(t, []string{""}, clouddrivertest.Updated(t), "no stamp")
		})
	}
}
