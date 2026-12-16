package clouddriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/cloud-nuke/resource"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/pterm/pterm"
	"github.com/stretchr/testify/require"
)

// driverEnv makes the test binary a stand-in driver that answers as its value says: "answer"
// answers every request, deleting each ID a delete names unless it ends in /refused, which fails with
// dependencyViolation; "stall" answers none; "exit" answers the first request and exits; "crash"
// writes 25 lines to standard error and exits with status 3 at the first request, and "crash-later"
// at the first after configure; "linger" answers every request but does not exit when its input
// closes; "refuse:<kind>" fails configure with that kind. This package's tests cannot use clouddrivertest's stand-in, which
// imports this package.
const driverEnv = "CLOUDDRIVER_TEST_DRIVER"

const (
	// cloudEnv is the cloud the stand-in's configure says it serves.
	cloudEnv = "CLOUDDRIVER_TEST_CLOUD"
	// listEnv holds the lines the stand-in writes for a list, one a line, with $ID for the list's
	// request ID.
	listEnv = "CLOUDDRIVER_TEST_LIST"
	// stderrEnv holds lines the stand-in writes to standard error when it is configured.
	stderrEnv = "CLOUDDRIVER_TEST_STDERR"
)

func TestMain(m *testing.M) {
	if mode, ok := os.LookupEnv(driverEnv); ok {
		serve(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serve(mode string) {
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		if mode == "stall" {
			continue
		}
		if mode == "crash" || mode == "crash-later" && !strings.Contains(in.Text(), `"configure"`) {
			for i := 1; i <= 25; i++ {
				fmt.Fprintf(os.Stderr, "log-%02d\n", i)
			}
			os.Exit(3)
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				IDs []string `json:"ids"`
			} `json:"params"`
		}
		_ = json.Unmarshal(in.Bytes(), &req)
		switch {
		case req.Method == "configure" && strings.HasPrefix(mode, "refuse:"):
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "refused", "data": map[string]any{"kind": strings.TrimPrefix(mode, "refuse:")}}})
			continue
		case req.Method == "configure":
			if lines := os.Getenv(stderrEnv); lines != "" {
				fmt.Fprintln(os.Stderr, lines)
			}
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"cloud": os.Getenv(cloudEnv)}})
		case req.Method == "list":
			for _, line := range strings.Split(os.Getenv(listEnv), "\n") {
				fmt.Println(strings.ReplaceAll(line, "$ID", strconv.Itoa(req.ID)))
			}
		default:
			results := []map[string]any{}
			for _, id := range req.Params.IDs {
				if strings.HasSuffix(id, "/refused") {
					results = append(results, map[string]any{"id": id, "status": "error", "error": map[string]any{"kind": "dependencyViolation", "message": "in use", "cloudCode": "resourceInUseByAnotherResource"}})
					continue
				}
				results = append(results, map[string]any{"id": id, "status": "deleted"})
			}
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"results": results}})
		}
		if mode == "exit" {
			return
		}
	}
	if mode == "linger" {
		time.Sleep(time.Minute)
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
	require.True(t, util.IsWarningError(&Error{Kind: "dependencyViolation", Message: "the group is in use", cloud: "aws"}))
	require.True(t, util.IsThrottlingError(&Error{Kind: "throttled", Message: "rate exceeded", cloud: "aws"}))
	// A service control policy's deny warns only under the code cloud-nuke's own code warns for, as a
	// config recorder's delete does there and an RDS group's does not.
	scp := "with an explicit deny in a service control policy"
	require.True(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDeniedException", Message: scp, cloud: "aws"}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDenied", Message: scp, cloud: "aws"}))
	require.Equal(t, "ResourceConflict", (&Error{Kind: "conflict", CloudCode: "ResourceConflict", cloud: "aws"}).ErrorCode(), "the cloud's own code where the kind has none")
	require.False(t, util.IsWarningError(&Error{Kind: "conflict", CloudCode: "ResourceConflict", cloud: "aws"}))
	require.False(t, util.IsWarningError(&Error{Kind: "notDeletable", Message: "its termination protection is on", cloud: "aws"}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", Message: "not authorized", cloud: "aws"}))
}

// A Google Cloud resource that something still uses fails its delete, as cloud-nuke's own GCP code
// reports it, rather than warn as AWS's DependencyViolation does; a throttle still pauses the run.
func TestADependencyOnGoogleCloudIsAnError(t *testing.T) {
	for cloud, warns := range map[string]bool{"aws": true, "gcp": false} {
		t.Setenv(cloudEnv, cloud)
		c, err := Open(context.Background(), useDriver(t, "answer"), t.Name()+"/"+cloud)
		require.NoError(t, err)
		results, err := c.Delete(context.Background(), []Resource{{ID: "driver/net/refused"}}, DeleteOptions{})
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Equal(t, warns, util.IsWarningError(results[0].Error), cloud)
	}
	require.True(t, util.IsThrottlingError(&Error{Kind: "throttled", cloud: "gcp"}))
}

// A nil *Error, which a driver that breaks the protocol can leave where an error belongs, reads as an
// error rather than crash the run.
func TestANilDriverErrorDoesNotCrash(t *testing.T) {
	var e *Error
	require.NotPanics(t, func() {
		require.NotEmpty(t, error(e).Error())
		wrapped := fmt.Errorf("listing: %w", error(e))
		require.NotEmpty(t, wrapped.Error())
		require.False(t, util.IsWarningError(wrapped))
		require.False(t, util.IsThrottlingError(wrapped))
	})
}

// useList has the stand-in answer each list with lines, one a line, with $ID for the list's request ID.
func useList(t *testing.T, lines ...string) *Client {
	t.Helper()
	t.Setenv(listEnv, strings.Join(lines, "\n"))
	c, err := Open(context.Background(), useDriver(t, "answer"), t.Name())
	require.NoError(t, err)
	return c
}

const item = `{"jsonrpc":"2.0","method":"list.item","params":{"requestId":$ID,"resource":{"id":"driver/vpc-1","nativeId":"vpc-1","type":"AWS::EC2::VPC","scope":"us-east-1","deletable":true}}}`

// A scope the driver did not read always comes with an error, even one the driver sent without the
// error the protocol asks for, so a caller that reports it does not crash.
func TestAnUnreadScopeAlwaysHasAnError(t *testing.T) {
	c := useList(t, `{"jsonrpc":"2.0","id":$ID,"result":{"count":0,"scopes":[{"scope":"us-east-1","status":"unknown"},{"scope":"us-west-2","status":"someday"},{"scope":"eu-west-1","status":"ok"}]}}`)
	_, unread, err := c.List(context.Background(), "AWS::EC2::VPC", []string{"us-east-1", "us-west-2", "eu-west-1"}, false)
	require.NoError(t, err)
	require.Len(t, unread, 2)
	require.NotNil(t, unread[0].Error)
	require.Contains(t, unread[0].Error.Error(), "unknown")
	require.NotNil(t, unread[1].Error)
	require.Contains(t, fmt.Errorf("listing: %w", unread[1].Error).Error(), "someday")
}

// A list fails whole when a resource it sent cannot be read, or when fewer or more arrived than the
// driver says it sent, since it would otherwise look complete.
func TestAListThatLostAResourceFails(t *testing.T) {
	for name, lines := range map[string][]string{
		"undecodable": {strings.Replace(item, `"deletable":true`, `"createdAt":"yesterday"`, 1), `{"jsonrpc":"2.0","id":$ID,"result":{"count":1,"scopes":[{"scope":"us-east-1","status":"ok"}]}}`},
		"short":       {item, `{"jsonrpc":"2.0","id":$ID,"result":{"count":2,"scopes":[{"scope":"us-east-1","status":"ok"}]}}`},
		"not json":    {`{"jsonrpc":"2.0","method":"list.item",`, `{"jsonrpc":"2.0","id":$ID,"result":{"count":1,"scopes":[{"scope":"us-east-1","status":"ok"}]}}`},
		"no count":    {item, `{"jsonrpc":"2.0","id":$ID,"result":{"scopes":[{"scope":"us-east-1","status":"ok"}]}}`},
	} {
		t.Run(name, func(t *testing.T) {
			c := useList(t, lines...)
			_, _, err := c.List(context.Background(), "AWS::EC2::VPC", []string{"us-east-1"}, false)
			require.Error(t, err)
			if name == "undecodable" {
				require.ErrorContains(t, err, "cannot be read", "says why rather than only that a resource is missing")
			}
		})
	}
}

// A caller reads a listed resource's type from the client, never from its ID.
func TestTheClientKnowsTheTypeOfWhatItListed(t *testing.T) {
	c := useList(t, item, `{"jsonrpc":"2.0","id":$ID,"result":{"count":1,"scopes":[{"scope":"us-east-1","status":"ok"}]}}`)
	found, _, err := c.List(context.Background(), "AWS::EC2::VPC", []string{"us-east-1"}, false)
	require.NoError(t, err)
	require.Len(t, found, 1)
	typ, ok := c.TypeOf("driver/vpc-1")
	require.True(t, ok)
	require.Equal(t, "AWS::EC2::VPC", typ)
	_, ok = c.TypeOf("driver/never-listed")
	require.False(t, ok)
}

// A driver that exits says how, with the last of what it wrote to standard error, and the next Open
// starts it again.
func TestADriverThatExitsSaysWhy(t *testing.T) {
	path := useDriver(t, "crash")
	_, err := openWithin(t, context.Background(), path, t.Name())
	require.ErrorContains(t, err, "exit status 3")
	require.ErrorContains(t, err, "log-25")
	require.ErrorContains(t, err, "log-06")
	require.NotContains(t, err.Error(), "log-05", "only the last 20 lines")
	useDriver(t, "answer")
	_, err = openWithin(t, context.Background(), path, t.Name())
	require.NoError(t, err)
}

// A call to a driver that exits while it runs says how the driver exited, with the last of what it
// wrote to standard error.
func TestACallToADriverThatExitsSaysWhy(t *testing.T) {
	c, err := openWithin(t, context.Background(), useDriver(t, "crash-later"), t.Name())
	require.NoError(t, err)
	_, err = c.Delete(context.Background(), []Resource{{ID: "driver/a"}}, DeleteOptions{})
	require.ErrorContains(t, err, "exit status 3")
	require.ErrorContains(t, err, "log-25")
	// So does a call made after.
	_, err = c.Delete(context.Background(), []Resource{{ID: "driver/a"}}, DeleteOptions{})
	require.ErrorContains(t, err, "exit status 3")
}

// A configure the driver refuses for a reason another try does not change fails every later Open; one
// refused for a reason that may pass is tried again.
func TestOpenKeepsOnlyALastingConfigureFailure(t *testing.T) {
	for kind, kept := range map[string]bool{"accessDenied": true, "unsupportedProtocolVersion": true, "throttled": false, "internal": false} {
		target := t.Name() + "/" + kind
		path := useDriver(t, "refuse:"+kind)
		_, err := openWithin(t, context.Background(), path, target)
		var e *Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, kind, e.Kind)
		useDriver(t, "answer")
		_, err = openWithin(t, context.Background(), path, target)
		require.Equal(t, kept, err != nil, kind)
	}
}

// What the driver logs as a warning or an error is shown to a person; the rest is debug output.
func TestTheDriversWarningsAreShown(t *testing.T) {
	var said bytes.Buffer
	previous := pterm.Warning.Writer
	pterm.Warning.Writer = &said
	t.Cleanup(func() { pterm.Warning.Writer = previous })
	t.Setenv(stderrEnv, "time=2026-12-16T10:00:00Z level=INFO msg=configured\ntime=2026-12-16T10:00:00Z level=WARN msg=\"the Compute Engine API is not enabled\"")
	c, err := Open(context.Background(), useDriver(t, "answer"), t.Name())
	require.NoError(t, err)
	// Close waits for the driver to exit, so its log has been read.
	require.NoError(t, c.Close())
	require.Contains(t, said.String(), "the Compute Engine API is not enabled")
	require.NotContains(t, said.String(), "msg=configured")
}

// Close stops the driver: a call made after it fails, and the next Open starts a new driver.
func TestCloseStopsTheDriver(t *testing.T) {
	path := useDriver(t, "answer")
	c, err := Open(context.Background(), path, t.Name())
	require.NoError(t, err)
	require.NoError(t, c.Close())
	_, err = c.Delete(context.Background(), []Resource{{ID: "driver/a"}}, DeleteOptions{})
	require.ErrorIs(t, err, errClosed)
	again, err := Open(context.Background(), path, t.Name())
	require.NoError(t, err)
	require.NotSame(t, c, again)
	require.NoError(t, CloseAll())
	require.False(t, again.running())
}

// Close kills a driver that does not exit in time once its input closes, and says so.
func TestCloseKillsADriverThatDoesNotStop(t *testing.T) {
	defer func(timeout time.Duration) { stopTimeout = timeout }(stopTimeout)
	stopTimeout = 100 * time.Millisecond
	c, err := Open(context.Background(), useDriver(t, "linger"), t.Name())
	require.NoError(t, err)
	require.ErrorContains(t, c.Close(), "killed")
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
	d := newClient(nopCloser{&sent})
	ctx, cancel := context.WithCancel(context.Background())
	d.writing.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := d.Delete(ctx, []Resource{{ID: "aws/AWS::EC2::VPC/us-east-1/vpc-0abc"}}, DeleteOptions{})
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
