package clouddriver

import (
	"testing"

	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

func TestADriverErrorReadsAsTheAWSErrorCloudNukesChecksKnow(t *testing.T) {
	require.True(t, util.IsWarningError(&Error{Kind: "dependencyViolation", Message: "the group is in use"}))
	require.True(t, util.IsThrottlingError(&Error{Kind: "throttled", Message: "rate exceeded"}))
	// A service control policy's deny warns only under the code cloud-nuke's own code warns for, as a
	// config recorder's delete does there and an RDS group's does not.
	scp := "with an explicit deny in a service control policy"
	require.True(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDeniedException", Message: scp}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDenied", Message: scp}))
	require.Equal(t, "ResourceConflict", (&Error{Kind: "conflict", CloudCode: "ResourceConflict"}).ErrorCode(), "the cloud's own code where the kind has none")
	require.False(t, util.IsWarningError(&Error{Kind: "conflict", CloudCode: "ResourceConflict"}))
	require.False(t, util.IsWarningError(&Error{Kind: "notDeletable", Message: "its termination protection is on"}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", Message: "not authorized"}))
}

// A scope status the client does not know is read as unknown, so a list never looks complete because
// of a status added later.
func TestAnUnknownScopeStatusIsUnread(t *testing.T) {
	require.True(t, unreadStatus("someday"))
	require.True(t, unreadStatus("unknown"))
	require.False(t, unreadStatus("ok"))
	require.False(t, unreadStatus("disabled"))
}

func TestATypesNamesFollowItsCloudsNames(t *testing.T) {
	for typ, want := range map[string][2]string{
		"AWS::EC2::ClientVpnEndpoint":                     {"ec2-client-vpn-endpoint", "EC2ClientVpnEndpoint"},
		"AWS::EC2::VPCEndpoint":                           {"ec2-vpc-endpoint", "EC2VPCEndpoint"},
		"AWS::XRay::Group":                                {"x-ray-group", "XRayGroup"},
		"AWS::IoT::TopicRule":                             {"iot-topic-rule", "IoTTopicRule"},
		"AWS::IoTSiteWise::Asset":                         {"iot-site-wise-asset", "IoTSiteWiseAsset"},
		"AWS::DataSync::LocationFSxLustre":                {"data-sync-location-fsx-lustre", "DataSyncLocationFSxLustre"},
		"AWS::EC2::IPv4Pool":                              {"ec2-ipv4-pool", "EC2IPv4Pool"},
		"AWS::QuickSight::OAuthClientApplication":         {"quick-sight-oauth-client-application", "QuickSightOAuthClientApplication"},
		"AWS::ApiGatewayV2::VpcLink":                      {"api-gateway-v2-vpc-link", "ApiGatewayV2VpcLink"},
		"AWS::EC2::VPCEndpointService":                    {"ec2-vpc-endpoint-service", "EC2VPCEndpointService"},
		"AWS::Route53Resolver::ResolverRule":              {"route53-resolver-resolver-rule", "Route53ResolverResolverRule"},
		"Alexa::ASK::Skill":                               {"ask-skill", "ASKSkill"},
		"compute.googleapis.com/Disk":                     {"gcp-compute-disk", "GcpComputeDisk"},
		"compute.googleapis.com/ForwardingRule":           {"gcp-compute-forwarding-rule", "GcpComputeForwardingRule"},
		"tagmanager.googleapis.com/Built_in_variable":     {"gcp-tagmanager-built-in-variable", "GcpTagmanagerBuilt_in_variable"},
		"networkconnectivity.googleapis.com/ServiceClass": {"gcp-networkconnectivity-service-class", "GcpNetworkconnectivityServiceClass"},
		"example.com/Thing":                               {"", ""},
		"AWS::EC2":                                        {"", ""},
	} {
		name, key := Type{Type: typ}.Names()
		require.Equal(t, want, [2]string{name, key}, typ)
	}
}

// Generic leaves out a type the driver cannot both list and delete, one another type covers, and one
// whose name or key is taken, by cloud-nuke's own types or by another generic type.
func TestGenericTakesEachUncoveredTypeTheDriverListsAndDeletes(t *testing.T) {
	both := []string{"list", "get", "delete"}
	types := []Type{
		{Type: "AWS::EC2::ClientVpnEndpoint", Methods: both, Taggable: true},
		{Type: "AWS::EC2::ClientVPNEndpoint", Methods: both, Taggable: true},
		{Type: "AWS::EC2::VPC", Methods: both, Taggable: true},
		{Type: "AWS::Lambda::LayerVersion", Methods: []string{"get", "delete"}, Taggable: true},
		{Type: "AWS::IAM::AccessKey", Methods: []string{"list", "get"}, Taggable: true},
		{Type: "AWS::S3::Bucket", Methods: both, Taggable: true},
		{Type: "AWS::SES::Template", Methods: both, Taggable: true},
		{Type: "AWS::Ses::Template", Methods: both, Taggable: true},
		{Type: "AWS::IoT::TopicRule", Methods: both, Taggable: true},
		{Type: "AWS::IOT::TopicRule", Methods: both, Taggable: true},
	}
	covered := map[string]bool{"AWS::EC2::VPC": true}
	taken := func(name, key string) bool { return name == "s3-bucket" || key == "SESTemplate" }
	var got []string
	for _, typ := range Generic(types, covered, taken) {
		got = append(got, typ.Type)
	}
	// AWS::EC2::ClientVPNEndpoint has the name of the type before it. AWS::SES::Template's key is
	// taken, so AWS::Ses::Template, of the same name, keeps it. AWS::IOT::TopicRule has the name of
	// AWS::IoT::TopicRule, iot-topic-rule.
	require.Equal(t, []string{"AWS::EC2::ClientVpnEndpoint", "AWS::Ses::Template", "AWS::IoT::TopicRule"}, got)
}

// A type whose resources carry no tags is left out, since the exclusion tag cannot protect them.
func TestGenericLeavesOutATypeWhoseResourcesCarryNoTags(t *testing.T) {
	both := []string{"list", "get", "delete"}
	types := []Type{
		{Type: "AWS::EC2::Route", Methods: both},
		{Type: "AWS::EC2::ClientVpnEndpoint", Methods: both, Taggable: true},
	}
	var got []string
	for _, typ := range Generic(types, nil, func(string, string) bool { return false }) {
		got = append(got, typ.Type)
	}
	require.Equal(t, []string{"AWS::EC2::ClientVpnEndpoint"}, got)
}
