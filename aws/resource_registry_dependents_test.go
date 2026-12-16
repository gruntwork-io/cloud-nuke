package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/gruntwork-io/cloud-nuke/aws/resources"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/clouddriver/clouddrivertest"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	clouddrivertest.ServeIfAsked()
	os.Exit(m.Run())
}

var standIns int

// registered returns the registry's type named name, listing and deleting through a stand-in driver
// that holds fixtures.
func registered(t *testing.T, name string, fixtures []clouddriver.Resource) resources.AwsResource {
	t.Helper()
	cfg, account := standIn(t, fixtures)
	for _, r := range append(getRegisteredGlobalResources(nil), getRegisteredRegionalResources(nil)...) {
		if r.ResourceName() == name {
			r.Init(cfg, account)
			return r
		}
	}
	t.Fatalf("no registered type %s", name)
	return nil
}

// standIn points the AWS driver at a stand-in that holds fixtures, and returns a config for
// us-east-1 and the account it belongs to. Each test gets an account of its own, which a stand-in STS
// reports, so it gets a driver of its own.
func standIn(t *testing.T, fixtures []clouddriver.Resource) (aws.Config, string) {
	t.Helper()
	created := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range fixtures {
		// The driver's AWS IDs end in the cloud's own identifier, which it reports as nativeId.
		if fixtures[i].NativeID == "" {
			fixtures[i].NativeID = strings.SplitN(fixtures[i].ID, "/", 4)[3]
		}
		if fixtures[i].CreatedAt == nil {
			fixtures[i].CreatedAt = &created
		}
	}
	clouddrivertest.Use(t, "aws", fixtures)
	standIns++
	account := fmt.Sprintf("%012d", 700000+standIns)
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::%[1]s:user/test</Arn><UserId>TEST</UserId><Account>%[1]s</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></GetCallerIdentityResponse>`, account)
	}))
	t.Cleanup(sts.Close)
	cfg := aws.Config{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKID"+account, "secret", ""),
		BaseEndpoint: aws.String(sts.URL),
	}
	return cfg, account
}

// nukeAll lists r with an empty config, checks it selects want, and deletes them.
func nukeAll(t *testing.T, r resources.AwsResource, want ...string) {
	t.Helper()
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.Equal(t, want, ids)
	results, err := r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	for _, res := range results {
		require.NoError(t, res.Error, res.Identifier)
	}
}

func props(v map[string]any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func refs(pairs ...string) []clouddriver.Reference {
	var out []clouddriver.Reference
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, clouddriver.Reference{ID: pairs[i], Property: pairs[i+1]})
	}
	return out
}

// A hosted zone's delete first deletes its traffic policy instances and then its records, as
// cloud-nuke's own code does, since the driver refuses the zone while it holds them. It leaves the
// apex SOA and NS records, which go with the zone, and an alias record in another zone that points
// at it.
func TestAHostedZonesDeleteTakesItsRecordsFirst(t *testing.T) {
	const zone, rs, tpi = "AWS::Route53::HostedZone", "AWS::Route53::RecordSet", "AWS::Route53::TrafficPolicyInstance"
	z, other := "aws/"+zone+"/global/Z1", "aws/"+zone+"/global/Z2"
	record := func(name, typ, in string) string { return "aws/" + rs + "/global/" + name + "|" + in + "|" + typ + "|" }
	a, alias := record("a.example.com", "A", "Z1"), record("b.example.com", "A", "Z1")
	r := registered(t, "route53-hosted-zone", []clouddriver.Resource{
		{ID: z, Type: zone, Scope: "global", Name: "example.com.", Deletable: true, Properties: props(map[string]any{"Id": "Z1", "Name": "example.com."})},
		{ID: other, Type: zone, Scope: "global", Name: "other.com.", Deletable: true, Properties: props(map[string]any{"Id": "Z2", "Name": "other.com."})},
		{ID: record("example.com", "SOA", "Z1"), Type: rs, Scope: "global", NotDeletableReason: "it is its hosted zone's SOA record", References: refs(z, "HostedZoneId"),
			Properties: props(map[string]any{"Type": "SOA", "Name": "example.com", "HostedZoneId": "Z1"})},
		{ID: record("example.com", "NS", "Z1"), Type: rs, Scope: "global", Deletable: true, References: refs(z, "HostedZoneId"),
			Properties: props(map[string]any{"Type": "NS", "Name": "example.com", "HostedZoneId": "Z1"})},
		{ID: a, Type: rs, Scope: "global", Deletable: true, References: refs(z, "HostedZoneId"),
			Properties: props(map[string]any{"Type": "A", "Name": "a.example.com", "HostedZoneId": "Z1"})},
		{ID: alias, Type: rs, Scope: "global", Deletable: true, References: refs(z, "HostedZoneId", z, "AliasTarget.HostedZoneId"),
			Properties: props(map[string]any{"Type": "A", "Name": "b.example.com", "HostedZoneId": "Z1", "AliasTarget": map[string]any{"HostedZoneId": "Z1"}})},
		{ID: record("c.other.com", "A", "Z2"), Type: rs, Scope: "global", Deletable: true, References: refs(other, "HostedZoneId", z, "AliasTarget.HostedZoneId"),
			Properties: props(map[string]any{"Type": "A", "Name": "c.other.com", "HostedZoneId": "Z2", "AliasTarget": map[string]any{"HostedZoneId": "Z1"}})},
		{ID: "aws/" + tpi + "/global/tpi-1", Type: tpi, Scope: "global", Deletable: true, References: refs(z, "HostedZoneId")},
	})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{Route53HostedZone: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^example")}}}}})
	require.NoError(t, err)
	require.Equal(t, []string{"Z1"}, ids)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"aws/" + tpi + "/global/tpi-1"}, {a, alias}, {z}}, clouddrivertest.DeleteCalls(t))
}

// A DHCP options set's delete first removes its association with each VPC, which AWS answers by giving
// the VPC the default set, as cloud-nuke's own code does; a set a default VPC uses stays out.
func TestADHCPOptionsSetsDeleteRemovesItsAssociationsFirst(t *testing.T) {
	const vpc, dopt, assoc = "AWS::EC2::VPC", "AWS::EC2::DHCPOptions", "AWS::EC2::VPCDHCPOptionsAssociation"
	mine, def := "aws/"+dopt+"/us-east-1/dopt-1", "aws/"+dopt+"/us-east-1/dopt-def"
	v, dv := "aws/"+vpc+"/us-east-1/vpc-1", "aws/"+vpc+"/us-east-1/vpc-def"
	link := "aws/" + assoc + "/us-east-1/dopt-1|vpc-1"
	r := registered(t, "ec2-dhcp-option", []clouddriver.Resource{
		{ID: mine, Type: dopt, Scope: "us-east-1", Deletable: true},
		{ID: def, Type: dopt, Scope: "us-east-1", Deletable: true},
		{ID: v, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"IsDefault": false, "DhcpOptionsId": "dopt-1"})},
		{ID: dv, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"IsDefault": true, "DhcpOptionsId": "dopt-def"})},
		{ID: link, Type: assoc, Scope: "us-east-1", Deletable: true, References: refs(mine, "DhcpOptionsId", v, "VpcId")},
		{ID: "aws/" + assoc + "/us-east-1/dopt-def|vpc-def", Type: assoc, Scope: "us-east-1", Deletable: true, References: refs(def, "DhcpOptionsId", dv, "VpcId")},
	})
	nukeAll(t, r, "dopt-1")
	require.Equal(t, []string{link, mine}, clouddrivertest.Deleted(t))
}

// An internet gateway's delete first detaches it from its VPC, as cloud-nuke's own code does.
func TestAnInternetGatewaysDeleteDetachesItFirst(t *testing.T) {
	const vpc, igw, attach = "AWS::EC2::VPC", "AWS::EC2::InternetGateway", "AWS::EC2::VPCGatewayAttachment"
	gw, v := "aws/"+igw+"/us-east-1/igw-1", "aws/"+vpc+"/us-east-1/vpc-1"
	link := "aws/" + attach + "/us-east-1/IGW|vpc-1"
	r := registered(t, "internet-gateway", []clouddriver.Resource{
		{ID: gw, Type: igw, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"AttachedToDefaultVpc": false})},
		{ID: v, Type: vpc, Scope: "us-east-1", Deletable: true},
		{ID: link, Type: attach, Scope: "us-east-1", Deletable: true, References: refs(gw, "InternetGatewayId", v, "VpcId")},
	})
	nukeAll(t, r, "igw-1")
	require.Equal(t, []string{link, gw}, clouddrivertest.Deleted(t))
}

// A Kinesis stream's delete first deregisters its consumers, as cloud-nuke's own code deletes the
// stream with EnforceConsumerDeletion.
func TestAKinesisStreamsDeleteTakesItsConsumersFirst(t *testing.T) {
	const stream, consumer = "AWS::Kinesis::Stream", "AWS::Kinesis::StreamConsumer"
	s := "aws/" + stream + "/us-east-1/orders"
	c := "aws/" + consumer + "/us-east-1/arn:aws:kinesis:us-east-1:111122223333:stream/orders/consumer/reader:1"
	r := registered(t, "kinesis-stream", []clouddriver.Resource{
		{ID: s, Type: stream, Scope: "us-east-1", Name: "orders", Deletable: true},
		{ID: c, Type: consumer, Scope: "us-east-1", Name: "reader", Deletable: true, References: refs(s, "StreamARN")},
	})
	nukeAll(t, r, "orders")
	require.Equal(t, []string{c, s}, clouddrivertest.Deleted(t))
}

func image(id string, snaps ...string) clouddriver.Resource {
	var mappings []any
	for _, s := range snaps {
		mappings = append(mappings, map[string]any{"DeviceName": "/dev/xvda", "Ebs": map[string]any{"SnapshotId": s}})
	}
	return clouddriver.Resource{
		ID: "aws/AWS::EC2::Image/us-east-1/arn:aws:ec2:us-east-1::image/" + id, Type: "AWS::EC2::Image", Scope: "us-east-1", Name: id, Deletable: true,
		Properties: props(map[string]any{"ImageId": id, "Name": id, "BlockDeviceMappings": mappings}),
	}
}

func snapshot(id string) clouddriver.Resource {
	return clouddriver.Resource{
		ID: "aws/AWS::EC2::Snapshot/us-east-1/arn:aws:ec2:us-east-1:111122223333:snapshot/" + id, Type: "AWS::EC2::Snapshot", Scope: "us-east-1", Deletable: true,
		Properties: props(map[string]any{"SnapshotId": id, "State": "completed"}),
	}
}

// An AMI's delete then deletes its snapshots, as cloud-nuke's own code does, but leaves one another
// AMI still uses. An AMI AWS manages is left out, as cloud-nuke's own code leaves it.
func TestAnAMIsDeleteThenTakesTheSnapshotsOnlyItUses(t *testing.T) {
	mine, kept := image("ami-1", "snap-1", "snap-2"), image("ami-2", "snap-2")
	kept.Tags = map[string]string{"Name": "kept"}
	managed := image("ami-3", "snap-3")
	managed.Tags = map[string]string{"aws-managed": "true"}
	r := registered(t, "ami", []clouddriver.Resource{mine, kept, managed, snapshot("snap-1"), snapshot("snap-2"), snapshot("snap-3")})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{AMI: config.ResourceType{ExcludeRule: config.FilterRule{Tags: map[string]config.Expression{"Name": {RE: *regexp.MustCompile("^kept$")}}}}})
	require.NoError(t, err)
	require.Equal(t, []string{"ami-1"}, ids)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{mine.ID, snapshot("snap-1").ID}, clouddrivertest.Deleted(t))
}

// An EBS snapshot's delete first deregisters each AMI that uses it, as cloud-nuke's own code does,
// since AWS refuses to delete a snapshot a registered AMI uses.
func TestASnapshotsDeleteDeregistersTheAMIsThatUseItFirst(t *testing.T) {
	user := image("ami-1", "snap-1")
	r := registered(t, "ebs-snapshot", []clouddriver.Resource{snapshot("snap-1"), user, image("ami-2", "snap-9")})
	nukeAll(t, r, "snap-1")
	require.Equal(t, []string{user.ID, snapshot("snap-1").ID}, clouddrivertest.Deleted(t))
}

// A transit gateway's delete first deletes its connect, peering and VPC attachments, as cloud-nuke's
// own code does, since the driver refuses a gateway that has any. A connect attachment names only the
// VPC attachment it runs over.
func TestATransitGatewaysDeleteTakesItsAttachmentsFirst(t *testing.T) {
	const tgw, attach, peering, connect = "AWS::EC2::TransitGateway", "AWS::EC2::TransitGatewayAttachment", "AWS::EC2::TransitGatewayPeeringAttachment", "AWS::EC2::TransitGatewayConnect"
	gw := "aws/" + tgw + "/us-east-1/tgw-1"
	vpcAttach := "aws/" + attach + "/us-east-1/tgw-attach-1"
	peer := "aws/" + peering + "/us-east-1/tgw-attach-2"
	conn := "aws/" + connect + "/us-east-1/tgw-attach-3"
	r := registered(t, "transit-gateway", []clouddriver.Resource{
		{ID: gw, Type: tgw, Scope: "us-east-1", Deletable: true},
		{ID: vpcAttach, Type: attach, Scope: "us-east-1", Deletable: true, References: refs(gw, "TransitGatewayId")},
		{ID: peer, Type: peering, Scope: "us-east-1", Deletable: true, References: refs(gw, "TransitGatewayId")},
		{ID: conn, Type: connect, Scope: "us-east-1", Deletable: true, References: refs(vpcAttach, "TransportTransitGatewayAttachmentId")},
	})
	nukeAll(t, r, "tgw-1")
	require.Equal(t, []string{conn, peer, vpcAttach, gw}, clouddrivertest.Deleted(t))
}

// A SageMaker domain's delete first deletes every MLflow tracking server in the region, then the
// domain's apps, spaces and user profiles, as cloud-nuke's own code does. Once the domain is gone it
// deletes the home EFS file system, after its mount targets, which cloud-nuke's own code has AWS delete
// with the domain.
func TestASageMakerDomainsDeleteTakesWhatItHolds(t *testing.T) {
	const domain, app, space, profile, mlflow = "AWS::SageMaker::Domain", "AWS::SageMaker::App", "AWS::SageMaker::Space", "AWS::SageMaker::UserProfile", "AWS::SageMaker::MlflowTrackingServer"
	const efs, mount = "AWS::EFS::FileSystem", "AWS::EFS::MountTarget"
	d, other := "aws/"+domain+"/us-east-1/d-1", "aws/"+domain+"/us-east-1/d-2"
	a, s, p := "aws/"+app+"/us-east-1/d-1|alice|JupyterServer|default", "aws/"+space+"/us-east-1/d-1|shared", "aws/"+profile+"/us-east-1/d-1|alice"
	m := "aws/" + mlflow + "/us-east-1/tracker"
	home, mt := "aws/"+efs+"/us-east-1/fs-1", "aws/"+mount+"/us-east-1/fsmt-1"
	r := registered(t, "sagemaker-studio", []clouddriver.Resource{
		{ID: d, Type: domain, Scope: "us-east-1", Name: "studio", Deletable: true, Properties: props(map[string]any{"DomainId": "d-1", "HomeEfsFileSystemId": "fs-1"})},
		{ID: other, Type: domain, Scope: "us-east-1", Name: "kept", Deletable: true, Properties: props(map[string]any{"DomainId": "d-2", "HomeEfsFileSystemId": "fs-2"})},
		{ID: a, Type: app, Scope: "us-east-1", Deletable: true, References: refs(d, "DomainId")},
		{ID: s, Type: space, Scope: "us-east-1", Deletable: true, References: refs(d, "DomainId")},
		{ID: p, Type: profile, Scope: "us-east-1", Deletable: true, References: refs(d, "DomainId")},
		{ID: "aws/" + profile + "/us-east-1/d-2|bob", Type: profile, Scope: "us-east-1", Deletable: true, References: refs(other, "DomainId")},
		{ID: m, Type: mlflow, Scope: "us-east-1", Deletable: true},
		{ID: home, Type: efs, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"FileSystemId": "fs-1"})},
		{ID: mt, Type: mount, Scope: "us-east-1", Deletable: true, References: refs(home, "FileSystemId"), Properties: props(map[string]any{"FileSystemId": "fs-1"})},
		{ID: "aws/" + efs + "/us-east-1/fs-2", Type: efs, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"FileSystemId": "fs-2"})},
	})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{SageMakerStudioDomain: config.ResourceType{IncludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^studio$")}}}}})
	require.NoError(t, err)
	require.Equal(t, []string{"d-1"}, ids)
	_, err = r.Nuke(context.Background(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{m, a, s, p, d, mt, home}, clouddrivertest.Deleted(t))
}

// A SageMaker endpoint's delete first deletes its inference components, as cloud-nuke's own code
// does, since the driver refuses an endpoint that has any.
func TestASageMakerEndpointsDeleteTakesItsInferenceComponentsFirst(t *testing.T) {
	const endpoint, component = "AWS::SageMaker::Endpoint", "AWS::SageMaker::InferenceComponent"
	e := "aws/" + endpoint + "/us-east-1/arn:aws:sagemaker:us-east-1:111122223333:endpoint/serve"
	c := "aws/" + component + "/us-east-1/arn:aws:sagemaker:us-east-1:111122223333:inference-component/model"
	r := registered(t, "sagemaker-endpoint", []clouddriver.Resource{
		{ID: e, Type: endpoint, Scope: "us-east-1", Name: "serve", Deletable: true},
		{ID: c, Type: component, Scope: "us-east-1", Name: "model", Deletable: true, References: refs(e, "EndpointArn")},
	})
	nukeAll(t, r, "serve")
	require.Equal(t, []string{c, e}, clouddrivertest.Deleted(t))
}

// An IPAM's delete first releases the allocations in its pools, then deletes its pools, a child
// before its parent, then its scopes, as cloud-nuke's own code has AWS do with a cascading delete.
// As the driver reports them, a pool names only its scope, and an allocation only its pool, so the
// pools go by their PoolDepth, the deepest first. The default scopes go with the IPAM.
func TestAnIPAMsDeleteTakesItsAllocationsPoolsAndScopesFirst(t *testing.T) {
	const ipam, scope, pool, alloc = "AWS::EC2::IPAM", "AWS::EC2::IPAMScope", "AWS::EC2::IPAMPool", "AWS::EC2::IPAMAllocation"
	i := "aws/" + ipam + "/us-east-1/ipam-1"
	def, private := "aws/"+scope+"/us-east-1/ipam-scope-def", "aws/"+scope+"/us-east-1/ipam-scope-2"
	parent, child := "aws/"+pool+"/us-east-1/ipam-pool-1", "aws/"+pool+"/us-east-1/ipam-pool-2"
	inPublic := "aws/" + pool + "/us-east-1/ipam-pool-3"
	a := "aws/" + alloc + "/us-east-1/ipam-pool-2|ipam-pool-alloc-1|10.0.0.0/24"
	r := registered(t, "ipam", []clouddriver.Resource{
		{ID: i, Type: ipam, Scope: "us-east-1", Deletable: true},
		{ID: def, Type: scope, Scope: "us-east-1", NotDeletableReason: "it is its IPAM's default scope", References: refs(i, "IpamId")},
		{ID: private, Type: scope, Scope: "us-east-1", Deletable: true, References: refs(i, "IpamId")},
		{ID: child, Type: pool, Scope: "us-east-1", Deletable: true, References: refs(private, "IpamScopeId"),
			Properties: props(map[string]any{"IpamPoolId": "ipam-pool-2", "SourceIpamPoolId": "ipam-pool-1", "PoolDepth": 2})},
		{ID: parent, Type: pool, Scope: "us-east-1", Deletable: true, References: refs(private, "IpamScopeId"),
			Properties: props(map[string]any{"IpamPoolId": "ipam-pool-1", "PoolDepth": 1})},
		{ID: inPublic, Type: pool, Scope: "us-east-1", Deletable: true, References: refs(def, "IpamScopeId"),
			Properties: props(map[string]any{"IpamPoolId": "ipam-pool-3", "PoolDepth": 1})},
		{ID: a, Type: alloc, Scope: "us-east-1", Deletable: true, References: refs(child, "IpamPoolId")},
	})
	nukeAll(t, r, "ipam-1")
	require.Equal(t, [][]string{{a}, {child}, {parent, inPublic}, {private}, {i}}, clouddrivertest.DeleteCalls(t))
}

// An IAM user's delete first deletes the virtual MFA devices the user holds, as cloud-nuke's own code
// does; the driver's delete would leave them.
func TestAnIAMUsersDeleteTakesItsVirtualMFADevicesFirst(t *testing.T) {
	const user, device = "AWS::IAM::User", "AWS::IAM::VirtualMFADevice"
	u := "aws/" + user + "/global/alice"
	mfa := "aws/" + device + "/global/arn:aws:iam::111122223333:mfa/alice"
	r := registered(t, "iam-user", []clouddriver.Resource{
		{ID: u, Type: user, Scope: "global", Name: "alice", Deletable: true, Properties: props(map[string]any{"UserName": "alice"})},
		{ID: mfa, Type: device, Scope: "global", Deletable: true, Properties: props(map[string]any{"SerialNumber": "arn:aws:iam::111122223333:mfa/alice", "Users": []string{"alice"}})},
		{ID: "aws/" + device + "/global/arn:aws:iam::111122223333:mfa/bob", Type: device, Scope: "global", Deletable: true, Properties: props(map[string]any{"Users": []string{"bob"}})},
		{ID: "aws/" + device + "/global/arn:aws:iam::111122223333:mfa/spare", Type: device, Scope: "global", Deletable: true, Properties: props(map[string]any{})},
	})
	nukeAll(t, r, "alice")
	require.Equal(t, []string{mfa, u}, clouddrivertest.Deleted(t))
}

// An IAM policy's delete first removes it as the permissions boundary of each role and user it
// bounds, as cloud-nuke's own code does, since the driver refuses a policy that is one. The driver
// counts neither a boundary nor a user the policy is attached to as a reference, so the boundary is
// found by its value. A role the policy is only attached to keeps its own boundary, and the driver's
// delete detaches the policy.
func TestAnIAMPolicysDeleteRemovesItAsAPermissionsBoundaryFirst(t *testing.T) {
	const policy, role, user = "AWS::IAM::ManagedPolicy", "AWS::IAM::Role", "AWS::IAM::User"
	arn := "arn:aws:iam::111122223333:policy/boundary"
	p := "aws/" + policy + "/global/" + arn
	bounded, attached, bob := "aws/"+role+"/global/bounded", "aws/"+role+"/global/attached", "aws/"+user+"/global/bob"
	r := registered(t, "iam-policy", []clouddriver.Resource{
		{ID: p, Type: policy, Scope: "global", Name: "boundary", Deletable: true, References: refs(attached, "Roles"),
			Properties: props(map[string]any{"PolicyArn": arn})},
		{ID: bounded, Type: role, Scope: "global", UID: "AROA1", Deletable: true, Properties: props(map[string]any{"RoleName": "bounded", "PermissionsBoundary": arn})},
		{ID: attached, Type: role, Scope: "global", UID: "AROA2", Deletable: true, Properties: props(map[string]any{"RoleName": "attached", "PermissionsBoundary": "arn:aws:iam::111122223333:policy/other"})},
		{ID: bob, Type: user, Scope: "global", UID: "AIDA1", Deletable: true, Properties: props(map[string]any{"UserName": "bob", "PermissionsBoundary": arn})},
	})
	nukeAll(t, r, arn)
	require.Equal(t, []string{
		bounded + ` {"PermissionsBoundary":null} expect {"createdAt":"2020-01-02T03:04:05Z","uid":"AROA1"}`,
		bob + ` {"PermissionsBoundary":null} expect {"createdAt":"2020-01-02T03:04:05Z","uid":"AIDA1"}`,
	}, clouddrivertest.Updated(t))
	require.Equal(t, []string{p}, clouddrivertest.Deleted(t))
}

// A security group's delete first terminates the instances that use it, after releasing their
// Elastic IPs, as cloud-nuke's own code does. A run that does not delete eip leaves the addresses, and
// still terminates the instances.
func TestASecurityGroupsDeleteTerminatesTheInstancesThatUseItFirst(t *testing.T) {
	const sg, instance, eip = "AWS::EC2::SecurityGroup", "AWS::EC2::Instance", "AWS::EC2::EIP"
	g := "aws/" + sg + "/us-east-1/sg-1"
	vm, address := "aws/"+instance+"/us-east-1/i-1", "aws/"+eip+"/us-east-1/1.2.3.4|eipalloc-1"
	fixtures := []clouddriver.Resource{
		{ID: g, Type: sg, Scope: "us-east-1", Name: "web", Deletable: true},
		{ID: vm, Type: instance, Scope: "us-east-1", Deletable: true, References: refs(g, "SecurityGroupIds"), Properties: props(map[string]any{"VpcId": "vpc-def"})},
		{ID: "aws/" + instance + "/us-east-1/i-2", Type: instance, Scope: "us-east-1", Deletable: true},
		{ID: address, Type: eip, Scope: "us-east-1", Deletable: true, References: refs(vm, "InstanceId"), Properties: props(map[string]any{"AllocationId": "eipalloc-1", "InstanceId": "i-1"})},
		{ID: "aws/AWS::EC2::VPC/us-east-1/vpc-def", Type: "AWS::EC2::VPC", Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": true})},
	}
	for _, c := range []struct {
		selects func(string) bool
		deleted []string
	}{
		{func(string) bool { return true }, []string{address, vm, g}},
		{func(rt string) bool { return rt != "eip" }, []string{vm, g}},
	} {
		r := registered(t, "security-group", fixtures)
		ids, err := r.GetAndSetIdentifiers(resources.WithSelection(context.Background(), c.selects), config.Config{})
		require.NoError(t, err)
		require.Equal(t, []string{"sg-1"}, ids)
		results, err := r.Nuke(context.Background(), ids)
		require.NoError(t, err)
		require.NoError(t, results[0].Error)
		require.Equal(t, c.deleted, clouddrivertest.Deleted(t))
	}
}

// A network interface's delete first terminates the instance it is attached to, after releasing its
// Elastic IPs, as cloud-nuke's own code does. A run that does not delete eip leaves the addresses, and
// still terminates the instance.
func TestANetworkInterfacesDeleteReleasesOnlyTheAddressesTheRunWouldRelease(t *testing.T) {
	const eni, instance, eip = "AWS::EC2::NetworkInterface", "AWS::EC2::Instance", "AWS::EC2::EIP"
	n := "aws/" + eni + "/us-east-1/eni-1"
	vm, address := "aws/"+instance+"/us-east-1/i-1", "aws/"+eip+"/us-east-1/1.2.3.4|eipalloc-1"
	fixtures := []clouddriver.Resource{
		{ID: n, Type: eni, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}, Properties: props(map[string]any{"InterfaceType": "interface", "VpcId": "vpc-def"})},
		{ID: vm, NativeID: "i-1", Type: instance, Scope: "us-east-1", Deletable: true, References: refs(n, "NetworkInterfaces.NetworkInterfaceId"), Properties: props(map[string]any{"VpcId": "vpc-def"})},
		{ID: address, Type: eip, Scope: "us-east-1", Deletable: true, References: refs(vm, "InstanceId"), Properties: props(map[string]any{"AllocationId": "eipalloc-1", "InstanceId": "i-1"})},
		{ID: "aws/AWS::EC2::VPC/us-east-1/vpc-def", Type: "AWS::EC2::VPC", Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": true})},
	}
	for _, c := range []struct {
		selects func(string) bool
		deleted []string
	}{
		{func(string) bool { return true }, []string{address, vm, n}},
		{func(rt string) bool { return rt != "eip" }, []string{vm, n}},
	} {
		r := registered(t, "network-interface", fixtures)
		ids, err := r.GetAndSetIdentifiers(resources.WithSelection(context.Background(), c.selects), config.Config{})
		require.NoError(t, err)
		require.Equal(t, []string{"eni-1"}, ids)
		results, err := r.Nuke(context.Background(), ids)
		require.NoError(t, err)
		require.NoError(t, results[0].Error)
		require.Equal(t, c.deleted, clouddrivertest.Deleted(t))
	}
}

// An instance's delete first releases only the Elastic IPs the run would release as eip, as cloud-nuke's
// own code releases them: none when the run does not delete eip, and not one whose cloud-nuke-excluded
// tag or the ElasticIP section's rules keep it, nor one associated with an instance outside a default
// VPC, whose release AWS refuses cloud-nuke's own code. The instance goes all the same, as it does
// through cloud-nuke's own code when a release fails.
func TestAnInstancesDeleteReleasesOnlyTheAddressesTheRunWouldRelease(t *testing.T) {
	const instance, eip, vpc = "AWS::EC2::Instance", "AWS::EC2::EIP", "AWS::EC2::VPC"
	vm := func(id, vpcID string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + instance + "/us-east-1/" + id, Type: instance, Scope: "us-east-1", Deletable: true, Tags: map[string]string{},
			Properties: props(map[string]any{"State": map[string]any{"Name": "running"}, "InstanceId": id, "VpcId": vpcID})}
	}
	inDefault, inOther := vm("i-1", "vpc-def"), vm("i-2", "vpc-other")
	address := func(alloc string, on clouddriver.Resource, tags map[string]string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + eip + "/us-east-1/1.2.3.4|" + alloc, Type: eip, Scope: "us-east-1", Deletable: true, Tags: tags,
			References: refs(on.ID, "InstanceId"), Properties: props(map[string]any{"AllocationId": alloc, "InstanceId": on.NativeID})}
	}
	inDefault.NativeID, inOther.NativeID = "i-1", "i-2"
	plain := address("eipalloc-1", inDefault, map[string]string{})
	excluded := address("eipalloc-2", inDefault, map[string]string{"cloud-nuke-excluded": "true"})
	named := address("eipalloc-3", inDefault, map[string]string{"Name": "keep-me"})
	outside := address("eipalloc-4", inOther, map[string]string{})
	fixtures := []clouddriver.Resource{inDefault, inOther, plain, excluded, named, outside,
		{ID: "aws/" + vpc + "/us-east-1/vpc-def", Type: vpc, Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": true})},
		{ID: "aws/" + vpc + "/us-east-1/vpc-other", Type: vpc, Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": false})},
	}
	cfg := config.Config{ElasticIP: config.ResourceType{ExcludeRule: config.FilterRule{NamesRegExp: []config.Expression{{RE: *regexp.MustCompile("^keep")}}}}}
	for _, c := range []struct {
		selects func(string) bool
		deleted []string
	}{
		{func(string) bool { return true }, []string{plain.ID, inDefault.ID, inOther.ID}},
		{func(rt string) bool { return rt == "ec2" }, []string{inDefault.ID, inOther.ID}},
	} {
		r := registered(t, "ec2", fixtures)
		ids, err := r.GetAndSetIdentifiers(resources.WithSelection(context.Background(), c.selects), cfg)
		require.NoError(t, err)
		require.Equal(t, []string{"i-1", "i-2"}, ids)
		results, err := r.Nuke(context.Background(), ids)
		require.NoError(t, err)
		for _, res := range results {
			require.NoError(t, res.Error, res.Identifier)
		}
		require.Equal(t, c.deleted, clouddrivertest.Deleted(t))
	}
}

// eip fails, without sending it to the driver, an Elastic IP whose release AWS refuses cloud-nuke's own
// code: one associated with an instance outside a default VPC, or with a network interface that no
// instance holds. It releases one associated with an instance in a default VPC, which AWS's own
// release disassociates, and one associated with nothing.
func TestAnElasticIPIsReleasedOnlyWhereAWSWouldReleaseIt(t *testing.T) {
	const instance, eip, vpc, association = "AWS::EC2::Instance", "AWS::EC2::EIP", "AWS::EC2::VPC", "AWS::EC2::EIPAssociation"
	vm := func(id, vpcID string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + instance + "/us-east-1/" + id, NativeID: id, Type: instance, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"VpcId": vpcID})}
	}
	inDefault, inOther := vm("i-1", "vpc-def"), vm("i-2", "vpc-other")
	stamped := map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC))}
	address := func(alloc string, on *clouddriver.Resource) clouddriver.Resource {
		a := clouddriver.Resource{ID: "aws/" + eip + "/us-east-1/1.2.3.4|" + alloc, Type: eip, Scope: "us-east-1", Deletable: true, Tags: stamped,
			Properties: props(map[string]any{"AllocationId": alloc})}
		if on != nil {
			a.References, a.Properties = refs(on.ID, "InstanceId"), props(map[string]any{"AllocationId": alloc, "InstanceId": on.NativeID})
		}
		return a
	}
	released, refused, onInterface, free := address("eipalloc-1", &inDefault), address("eipalloc-2", &inOther), address("eipalloc-3", nil), address("eipalloc-4", nil)
	r := registered(t, "eip", []clouddriver.Resource{inDefault, inOther, released, refused, onInterface, free,
		{ID: "aws/" + vpc + "/us-east-1/vpc-def", Type: vpc, Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": true})},
		{ID: "aws/" + vpc + "/us-east-1/vpc-other", Type: vpc, Scope: "us-east-1", Properties: props(map[string]any{"IsDefault": false})},
		{ID: "aws/" + association + "/us-east-1/eipassoc-3", Type: association, Scope: "us-east-1",
			Properties: props(map[string]any{"AllocationId": "eipalloc-3", "NetworkInterfaceId": "eni-3"})},
	})
	ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"eipalloc-1", "eipalloc-2", "eipalloc-3", "eipalloc-4"}, ids, "every one is listed, as cloud-nuke's own code lists it")
	results, err := r.Nuke(context.Background(), ids)
	require.Error(t, err)
	byID := map[string]error{}
	for _, res := range results {
		byID[res.Identifier] = res.Error
	}
	require.NoError(t, byID["eipalloc-1"])
	require.NoError(t, byID["eipalloc-4"])
	require.ErrorContains(t, byID["eipalloc-2"], "InvalidIPAddress.InUse")
	require.ErrorContains(t, byID["eipalloc-2"], "i-2 in vpc-other, which is not a default VPC")
	require.ErrorContains(t, byID["eipalloc-3"], "InvalidIPAddress.InUse")
	require.ErrorContains(t, byID["eipalloc-3"], "eni-3")
	require.False(t, util.IsWarningError(byID["eipalloc-2"]), "AWS's refusal fails cloud-nuke's own release too")
	require.ElementsMatch(t, []string{released.ID, free.ID}, clouddrivertest.Deleted(t))
}

// A VPC's delete deletes the VPN gateway attached to it once it is detached, as cloud-nuke's own code
// does.
func TestAVPCsDeleteTakesItsVPNGateway(t *testing.T) {
	const vpc, attach, vgw = "AWS::EC2::VPC", "AWS::EC2::VPCGatewayAttachment", "AWS::EC2::VPNGateway"
	v := "aws/" + vpc + "/us-east-1/vpc-1"
	gw, link := "aws/"+vgw+"/us-east-1/vgw-1", "aws/"+attach+"/us-east-1/VPN|vpc-1"
	r := registered(t, "vpc", []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"IsDefault": false})},
		{ID: gw, Type: vgw, Scope: "us-east-1", Deletable: true},
		{ID: "aws/" + vgw + "/us-east-1/vgw-2", Type: vgw, Scope: "us-east-1", Deletable: true},
		{ID: link, Type: attach, Scope: "us-east-1", Deletable: true, References: refs(gw, "VpnGatewayId", v, "VpcId")},
	})
	nukeAll(t, r, "vpc-1")
	require.Equal(t, []string{link, gw, v}, clouddrivertest.Deleted(t))
}

// A VPC's delete revokes the rules by which two of its security groups name each other, then deletes
// the groups one at a time, as cloud-nuke's own code revokes the rules of the VPC's groups before it
// deletes them. A group's rule whose source is the group itself goes with the group, and the default
// group goes with the VPC.
func TestAVPCsDeleteRevokesTheRulesThatLinkItsGroups(t *testing.T) {
	const vpc, sg, ingress = "AWS::EC2::VPC", "AWS::EC2::SecurityGroup", "AWS::EC2::SecurityGroupIngress"
	v := "aws/" + vpc + "/us-east-1/vpc-1"
	a, b, def := "aws/"+sg+"/us-east-1/sg-a", "aws/"+sg+"/us-east-1/sg-b", "aws/"+sg+"/us-east-1/sg-default"
	ab, ba := "aws/"+ingress+"/us-east-1/sgr-ab", "aws/"+ingress+"/us-east-1/sgr-ba"
	r := registered(t, "vpc", []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"IsDefault": false})},
		{ID: a, Type: sg, Scope: "us-east-1", Deletable: true, References: refs(v, "VpcId", b, "SecurityGroupIngress.SourceSecurityGroupId")},
		{ID: b, Type: sg, Scope: "us-east-1", Deletable: true, References: refs(v, "VpcId", a, "SecurityGroupIngress.SourceSecurityGroupId")},
		{ID: def, Type: sg, Scope: "us-east-1", NotDeletableReason: "it is its VPC's default security group", References: refs(v, "VpcId")},
		{ID: ab, Type: ingress, Scope: "us-east-1", Deletable: true, References: refs(a, "GroupId", b, "SourceSecurityGroupId")},
		{ID: ba, Type: ingress, Scope: "us-east-1", Deletable: true, References: refs(b, "GroupId", a, "SourceSecurityGroupId")},
		{ID: "aws/" + ingress + "/us-east-1/sgr-default", Type: ingress, Scope: "us-east-1", Deletable: true, References: refs(def, "GroupId", def, "SourceSecurityGroupId")},
	})
	nukeAll(t, r, "vpc-1")
	require.Equal(t, [][]string{{ab, ba}, {a}, {b}, {v}}, clouddrivertest.DeleteCalls(t))
}

// A REST API's delete first deletes the base path mappings that map it, on a public custom domain
// and on a private one, as cloud-nuke's own code does.
func TestARestAPIsDeleteTakesItsBasePathMappingsFirst(t *testing.T) {
	const api, mapping, mappingV2 = "AWS::ApiGateway::RestApi", "AWS::ApiGateway::BasePathMapping", "AWS::ApiGateway::BasePathMappingV2"
	a := "aws/" + api + "/us-east-1/api-1"
	public := "aws/" + mapping + "/us-east-1/api.example.com|v1"
	private := "aws/" + mappingV2 + "/us-east-1/arn:aws:apigateway:us-east-1:111122223333:/domainnames/internal.example.com+abc123/basepathmappings/v1"
	r := registered(t, "api-gateway", []clouddriver.Resource{
		{ID: a, Type: api, Scope: "us-east-1", Name: "orders", Deletable: true},
		{ID: public, Type: mapping, Scope: "us-east-1", Deletable: true, References: refs(a, "RestApiId")},
		{ID: private, Type: mappingV2, Scope: "us-east-1", Deletable: true, References: refs(a, "RestApiId")},
		{ID: "aws/" + mappingV2 + "/us-east-1/arn:aws:apigateway:us-east-1:111122223333:/domainnames/internal.example.com+abc123/basepathmappings/v2", Type: mappingV2, Scope: "us-east-1", Deletable: true},
	})
	nukeAll(t, r, "api-1")
	require.Equal(t, []string{public, private, a}, clouddrivertest.Deleted(t))
}

// A VPC's delete first deletes the peering connections it accepted as well as those it requested, as
// cloud-nuke's own code does. The driver counts only the requester's VPC as a reference, so the
// accepter's is matched by PeerVpcId.
func TestAVPCsDeleteTakesThePeeringConnectionsItAccepted(t *testing.T) {
	const vpc, pcx = "AWS::EC2::VPC", "AWS::EC2::VPCPeeringConnection"
	v, other := "aws/"+vpc+"/us-east-1/vpc-1", "aws/"+vpc+"/us-east-1/vpc-2"
	requested, accepted := "aws/"+pcx+"/us-east-1/pcx-1", "aws/"+pcx+"/us-east-1/pcx-2"
	r := registered(t, "vpc", []clouddriver.Resource{
		{ID: v, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"VpcId": "vpc-1", "IsDefault": false})},
		{ID: other, Type: vpc, Scope: "us-east-1", Deletable: true, Properties: props(map[string]any{"VpcId": "vpc-2", "IsDefault": false}),
			Tags: map[string]string{"cloud-nuke-excluded": "true"}},
		{ID: requested, Type: pcx, Scope: "us-east-1", Deletable: true, References: refs(v, "VpcId"), Properties: props(map[string]any{"VpcId": "vpc-1", "PeerVpcId": "vpc-2"})},
		{ID: accepted, Type: pcx, Scope: "us-east-1", Deletable: true, References: refs(other, "VpcId"), Properties: props(map[string]any{"VpcId": "vpc-2", "PeerVpcId": "vpc-1"})},
		{ID: "aws/" + pcx + "/us-east-1/pcx-3", Type: pcx, Scope: "us-east-1", Deletable: true, References: refs(other, "VpcId"), Properties: props(map[string]any{"VpcId": "vpc-2", "PeerVpcId": "vpc-9"})},
	})
	nukeAll(t, r, "vpc-1")
	require.Equal(t, []string{requested, accepted, v}, clouddrivertest.Deleted(t))
}

// AWS deletes the Systems Manager parameter that holds a key pair's private key with the key pair,
// which cloud-nuke's own code leaves, so a key pair whose parameter the run keeps, since it does not
// select ssm-parameter, or by the parameter's cloud-nuke-excluded tag or the ssm-parameter section's
// rules, is left out, and so is one whose parameter the driver could not read.
func TestAKeyPairWhoseParameterTheRunKeepsIsLeftOut(t *testing.T) {
	const keyPair, parameter = "AWS::EC2::KeyPair", "AWS::SSM::Parameter"
	key := func(n string) clouddriver.Resource {
		return clouddriver.Resource{ID: "aws/" + keyPair + "/us-east-1/k" + n, Type: keyPair, Scope: "us-east-1", Name: "k" + n, Deletable: true, Tags: map[string]string{},
			Properties: props(map[string]any{"KeyName": "k" + n, "KeyPairId": "key-" + n})}
	}
	param := func(n string, tags map[string]string) clouddriver.Resource {
		name := "/ec2/keypair/key-" + n
		return clouddriver.Resource{ID: "aws/" + parameter + "/us-east-1/" + name, Type: parameter, Scope: "us-east-1", Name: name, NativeID: name, Deletable: true, Tags: tags}
	}
	r := registered(t, "ec2-keypairs", []clouddriver.Resource{
		key("1"), key("2"), key("3"), key("4"), key("5"),
		param("1", nil), param("2", map[string]string{"cloud-nuke-excluded": "true"}), param("3", map[string]string{"team": "core"}),
		{ID: "aws/" + parameter + "/us-east-1//ec2/keypair/key-5", Type: parameter, Scope: "us-east-1", Name: "/ec2/keypair/key-5", NativeID: "/ec2/keypair/key-5",
			ReadError: &clouddriver.Error{Kind: "accessDenied", Message: "denied"}},
	})
	cfg := config.Config{SSMParameter: config.ResourceType{ExcludeRule: config.FilterRule{Tags: map[string]config.Expression{"team": {RE: *regexp.MustCompile("^core$")}}}}}
	ids, err := r.GetAndSetIdentifiers(resources.WithSelection(context.Background(), func(string) bool { return true }), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"key-1", "key-4"}, ids)
	ids, err = r.GetAndSetIdentifiers(resources.WithSelection(context.Background(), func(rt string) bool { return rt == "ec2-keypairs" }), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"key-4"}, ids, "a run that does not delete ssm-parameter keeps every parameter")
}

// What AWS refuses cloud-nuke's own delete of, and the driver's delete would first detach, is not sent
// to the driver: a cluster still in a global database, which rds-global-cluster-membership detaches
// first, a global database that still has a member cluster in any region, and an Elastic IP still
// associated with an instance. Each fails with the error AWS gives cloud-nuke's own delete, which
// warns for a cluster and fails the others.
func TestWhatTheDriversDeleteWouldDetachFirstIsNotSent(t *testing.T) {
	const cluster, global, eip = "AWS::RDS::DBCluster", "AWS::RDS::GlobalCluster", "AWS::EC2::EIP"
	member := clouddriver.Resource{ID: "aws/" + cluster + "/us-east-1/db-1", Type: cluster, Scope: "us-east-1", Deletable: true, Tags: map[string]string{},
		Properties: props(map[string]any{"DBClusterIdentifier": "db-1", "GlobalClusterIdentifier": "g-1"})}
	remote := member
	remote.ID, remote.Scope = "aws/"+cluster+"/eu-west-1/db-2", "eu-west-1"
	for name, c := range map[string]struct {
		fixtures []clouddriver.Resource
		code     string
		warns    bool
	}{
		"rds-cluster": {[]clouddriver.Resource{member}, "InvalidDBClusterStateFault", true},
		"rds-global-cluster": {[]clouddriver.Resource{remote, {ID: "aws/" + global + "/global/g-1", Type: global, Scope: "global", Deletable: true, Tags: map[string]string{},
			Properties: props(map[string]any{"GlobalClusterIdentifier": "g-1"})}}, "InvalidGlobalClusterStateFault", false},
		"eip": {[]clouddriver.Resource{{ID: "aws/" + eip + "/us-east-1/1.2.3.4|eipalloc-1", Type: eip, Scope: "us-east-1", Deletable: true, Tags: map[string]string{util.FirstSeenTagKey: util.FormatTimestamp(time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC))},
			References: refs("aws/AWS::EC2::Instance/us-east-1/i-1", "InstanceId"), Properties: props(map[string]any{"AllocationId": "eipalloc-1", "InstanceId": "i-1"})},
			{ID: "aws/AWS::EC2::Instance/us-east-1/i-1", Type: "AWS::EC2::Instance", Scope: "us-east-1", Properties: props(map[string]any{"VpcId": "vpc-1"})}}, "InvalidIPAddress.InUse", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := registered(t, name, c.fixtures)
			ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
			require.NoError(t, err)
			require.Len(t, ids, 1, "it is listed, as cloud-nuke's own code lists it")
			results, _ := r.Nuke(context.Background(), ids)
			require.Len(t, results, 1)
			require.ErrorContains(t, results[0].Error, c.code)
			require.Equal(t, c.warns, util.IsWarningError(results[0].Error))
			require.Empty(t, clouddrivertest.DeleteCalls(t))
		})
	}
}

// A delete through the driver that its limit ended once AWS had it warns only where cloud-nuke's own
// code's wait warns: where an AWS SDK waiter runs out, as for an EC2 instance, and not where its own
// polling ends in an error of its own, as for a global database, a NAT gateway, a classic load
// balancer or an OpenSearch domain, which fail.
func TestATimedOutDeleteWarnsOnlyWhereCloudNukesOwnWaitWarns(t *testing.T) {
	for name, c := range map[string]struct {
		fixture clouddriver.Resource
		warns   bool
	}{
		"ec2": {clouddriver.Resource{ID: "aws/AWS::EC2::Instance/us-east-1/i-1/slow", Type: "AWS::EC2::Instance", Scope: "us-east-1",
			Properties: props(map[string]any{"State": map[string]any{"Name": "running"}})}, true},
		"rds-global-cluster": {clouddriver.Resource{ID: "aws/AWS::RDS::GlobalCluster/global/g-1/slow", Type: "AWS::RDS::GlobalCluster", Scope: "global",
			Properties: props(map[string]any{"GlobalClusterIdentifier": "g-1"})}, false},
		"nat-gateway":       {clouddriver.Resource{ID: "aws/AWS::EC2::NatGateway/us-east-1/nat-1/slow", Type: "AWS::EC2::NatGateway", Scope: "us-east-1"}, false},
		"elb":               {clouddriver.Resource{ID: "aws/AWS::ElasticLoadBalancing::LoadBalancer/us-east-1/lb-1/slow", Type: "AWS::ElasticLoadBalancing::LoadBalancer", Scope: "us-east-1"}, false},
		"opensearch-domain": {clouddriver.Resource{ID: "aws/AWS::OpenSearchService::Domain/us-east-1/d-1/slow", Type: "AWS::OpenSearchService::Domain", Scope: "us-east-1"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c.fixture.Deletable, c.fixture.Tags = true, map[string]string{}
			r := registered(t, name, []clouddriver.Resource{c.fixture})
			ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
			require.NoError(t, err)
			require.Len(t, ids, 1)
			results, _ := r.Nuke(context.Background(), ids)
			require.Len(t, results, 1)
			require.ErrorContains(t, results[0].Error, "timedOut")
			require.Equal(t, c.warns, util.IsWarningError(results[0].Error))
		})
	}
}

// Only a resource's own error decides whether its failed delete warns. An EKS cluster, or an EFS file
// system, whose delete the driver never began fails, though its error also names a node group, or a
// mount target, that went first and ran out of time.
func TestWhatWentFirstNeverMakesAFailedDeleteWarn(t *testing.T) {
	for name, c := range map[string]struct {
		main, first, property, limit string
	}{
		"eks-cluster": {"AWS::EKS::Cluster", "AWS::EKS::Nodegroup", "ClusterName", "30m0s"},
		"efs":         {"AWS::EFS::FileSystem", "AWS::EFS::MountTarget", "FileSystemId", "5m0s"},
	} {
		t.Run(name, func(t *testing.T) {
			main := clouddriver.Resource{ID: "aws/" + c.main + "/us-east-1/a-1/cancelled", Type: c.main, Scope: "us-east-1", Deletable: true, Tags: map[string]string{}}
			first := clouddriver.Resource{ID: "aws/" + c.first + "/us-east-1/b-1/slow", Type: c.first, Scope: "us-east-1", Deletable: true, Tags: map[string]string{},
				References: refs(main.ID, c.property)}
			r := registered(t, name, []clouddriver.Resource{main, first})
			ids, err := r.GetAndSetIdentifiers(context.Background(), config.Config{})
			require.NoError(t, err)
			results, _ := r.Nuke(context.Background(), ids)
			require.Len(t, results, 1)
			require.False(t, util.IsWarningError(results[0].Error))
			require.ErrorContains(t, results[0].Error, first.ID+" was not deleted: its delete was still running when its limit of "+c.limit+" ran out")
		})
	}
}
