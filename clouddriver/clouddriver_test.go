package clouddriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

// driverEnv makes the test binary a stand-in driver that answers as its value says: "answer"
// answers every request, deleting each ID a delete names; "stall" answers none; "exit" answers the
// first request and exits. This package's tests cannot use clouddrivertest's stand-in, which imports
// this package.
const driverEnv = "CLOUDDRIVER_TEST_DRIVER"

func TestMain(m *testing.M) {
	if mode, ok := os.LookupEnv(driverEnv); ok {
		serve(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serve(mode string) {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		if mode == "stall" {
			continue
		}
		var req struct {
			ID     int `json:"id"`
			Params struct {
				IDs []string `json:"ids"`
			} `json:"params"`
		}
		_ = json.Unmarshal(in.Bytes(), &req)
		results := []DeleteResult{}
		for _, id := range req.Params.IDs {
			results = append(results, DeleteResult{ID: id, Status: "deleted"})
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"results": results}})
		if mode == "exit" {
			return
		}
	}
}

// useDriver has the drivers the test starts answer as mode says, and returns their path.
func useDriver(t *testing.T, mode string) string {
	t.Setenv(driverEnv, mode)
	return os.Args[0]
}

// openWithin is Open, failing the test rather than hanging it if Open does not return.
func openWithin(t *testing.T, ctx context.Context, path, target string) (*Client, error) {
	t.Helper()
	type opened struct {
		d   *Client
		err error
	}
	done := make(chan opened, 1)
	go func() {
		d, err := Open(ctx, path, target)
		done <- opened{d, err}
	}()
	select {
	case o := <-done:
		return o.d, o.err
	case <-time.After(30 * time.Second):
		t.Fatal("Open did not return")
		return nil, nil
	}
}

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

type nopCloser struct{ *bytes.Buffer }

func (nopCloser) Close() error { return nil }

// A request whose caller gave up while it waited for another to finish writing is not sent, so the
// driver never acts on a delete no one waits for.
func TestARequestCancelledWhileWaitingToWriteIsNotSent(t *testing.T) {
	var sent bytes.Buffer
	d := &Client{in: nopCloser{&sent}, pending: map[int]chan response{}, items: map[int][]Resource{}}
	ctx, cancel := context.WithCancel(context.Background())
	d.writing.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := d.Delete(ctx, []Resource{{ID: "aws/AWS::EC2::VPC/us-east-1/vpc-0abc"}}, false)
		done <- err
	}()
	cancel()
	d.writing.Unlock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(30 * time.Second):
		t.Fatal("Delete did not return")
	}
	require.Empty(t, sent.String())
}

// A configure that failed because its caller gave up is not kept as the driver's failure, so the next
// Open starts the driver again.
func TestOpenTriesAgainAfterItsCallerGaveUp(t *testing.T) {
	path := useDriver(t, "answer")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Open(ctx, path, t.Name())
	require.ErrorIs(t, err, context.Canceled)
	d, err := Open(context.Background(), path, t.Name())
	require.NoError(t, err)
	require.NotNil(t, d)
}

// Open gives up on a driver that never answers configure, and the next Open tries again.
func TestOpenGivesUpOnADriverThatNeverAnswersConfigure(t *testing.T) {
	defer func(timeout time.Duration) { handshakeTimeout = timeout }(handshakeTimeout)
	handshakeTimeout = 100 * time.Millisecond
	path := useDriver(t, "stall")
	_, err := openWithin(t, context.Background(), path, t.Name())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	useDriver(t, "answer")
	_, err = openWithin(t, context.Background(), path, t.Name())
	require.NoError(t, err)
}

// An answer the driver wrote just before it exited still reaches the call waiting for it. Each driver
// answers configure and exits at once; while Wait could close the pipe before it was read, about one
// run of this test in ten lost an answer.
func TestAnAnswerWrittenBeforeTheDriverExitsIsKept(t *testing.T) {
	path := useDriver(t, "exit")
	for i := range 100 {
		_, err := Open(context.Background(), path, fmt.Sprintf("%s/%d", t.Name(), i))
		require.NoError(t, err)
	}
}

// Nuke fails an identifier the list did not record, without sending it, and still deletes the rest.
func TestNukeFailsAnIdentifierTheListDidNotRecord(t *testing.T) {
	c, err := Open(context.Background(), useDriver(t, "answer"), t.Name())
	require.NoError(t, err)
	var ids IDs
	ids.Put("a", Resource{ID: "driver/a", Type: "T"})
	ids.Put("b", Resource{ID: "driver/b", Type: "T"})
	idents := []string{"a", "unlisted", "b"}
	got := ids.Nuker(false)(context.Background(), c, resource.Scope{}, "t", []*string{&idents[0], &idents[1], &idents[2]})
	require.Len(t, got, 3)
	for i, r := range got {
		require.Equal(t, idents[i], r.Identifier)
	}
	require.NoError(t, got[0].Error)
	require.Error(t, got[1].Error)
	require.NoError(t, got[2].Error)
}
