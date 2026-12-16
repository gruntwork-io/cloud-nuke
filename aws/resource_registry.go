package aws

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/aws/resources"
	"github.com/gruntwork-io/cloud-nuke/clouddriver"
	"github.com/gruntwork-io/cloud-nuke/config"
	"github.com/gruntwork-io/cloud-nuke/logging"
)

// GetAllRegisteredResources - returns a list of all registered resources without initialization.
// This is useful for listing all resources without initializing them.
func GetAllRegisteredResources() []*resources.AwsResource {
	registeredResources := getRegisteredGlobalResources(nil)
	registeredResources = append(registeredResources, getRegisteredRegionalResources(nil)...)

	return toAwsResourcesPointer(registeredResources)
}

// GetAndInitRegisteredResources - returns a list of all registered resources with initialization.
// accountID is the account the session belongs to, or empty when it could not be read.
func GetAndInitRegisteredResources(session aws.Config, region, accountID string) []*resources.AwsResource {
	// GetAllResources fails the run when the driver cannot describe its types.
	types, _ := driverTypes()
	var registeredResources []resources.AwsResource
	if region == GlobalRegion {
		registeredResources = getRegisteredGlobalResources(types)
	} else {
		registeredResources = getRegisteredRegionalResources(types)
	}

	return initRegisteredResources(toAwsResourcesPointer(registeredResources), session, accountID)
}

// getRegisteredGlobalResources returns the global resource types, each moved to the driver as
// moversFor(types) decides.
// Note: The order is important for IAM resources due to dependencies:
// 1. Users (removes itself from groups, detaches its policies)
// 2. Groups (removes remaining users, detaches its policies)
// 3. Roles (deletes instance profiles, detaches policies)
// 4. Service Linked Roles (special AWS-managed roles)
// 5. Instance Profiles (any remaining standalone profiles)
// 6. Policies (now fully detached from all entities)
func getRegisteredGlobalResources(types []clouddriver.Type) []resources.AwsResource {
	moved, _ := moversFor(types)
	global := []resources.AwsResource{
		moved(resources.NewCloudfrontDistributions(), "AWS::CloudFront::Distribution", resources.Global(), resources.LiftProtections()),
		// AWS refuses cloud-nuke's own delete of a global database that still has a member cluster, which
		// the driver's would first detach; rds-global-cluster-membership detaches members, in each region,
		// before the global region runs last.
		moved(resources.NewDBGlobalClusters(), "AWS::RDS::GlobalCluster", resources.Global(), resources.AlsoList("AWS::DocDB::GlobalCluster", "AWS::Neptune::GlobalCluster"),
			resources.RefuseWhileHeld("InvalidGlobalClusterStateFault", "GlobalClusterIdentifier", "GlobalClusterIdentifier", "AWS::RDS::DBCluster", "AWS::DocDB::DBCluster", "AWS::Neptune::DBCluster")),
		// IAM deletion order: Users -> Groups -> Roles -> ServiceLinkedRoles -> InstanceProfiles -> Policies
		moved(resources.NewIAMUsers(), "AWS::IAM::User", resources.Global(), resources.AlsoDeleteMatching("AWS::IAM::VirtualMFADevice", "Users", "UserName")),
		moved(resources.NewIAMGroups(), "AWS::IAM::Group", resources.Global()),
		moved(resources.NewIAMRoles(), "AWS::IAM::Role", resources.Global(), resources.SkipUndeletable(), resources.SkipWhenMatches("RoleName", "OrganizationAccountAccessRole|^AWSServiceRoleFor"), resources.SkipWhenMatches("Arn", "aws-reserved"), resources.AlsoDelete("AWS::IAM::InstanceProfile")),
		moved(resources.NewIAMServiceLinkedRoles(), "AWS::IAM::ServiceLinkedRole", resources.Global(), resources.SkipUndeletable()),
		moved(resources.NewIAMInstanceProfiles(), "AWS::IAM::InstanceProfile", resources.Global()),
		moved(resources.NewIAMPolicies(), "AWS::IAM::ManagedPolicy", resources.Global(), resources.AlsoUnset("PermissionsBoundary", "PolicyArn", "AWS::IAM::Role", "AWS::IAM::User")),
		moved(resources.NewOIDCProviders(), "AWS::IAM::OIDCProvider", resources.Global(), resources.NameFromProperty("Url", "https://")),
		moved(resources.NewRoute53HostedZone(), "AWS::Route53::HostedZone", resources.Global(), resources.SkipUndeletable(), resources.AlsoDelete("AWS::Route53::TrafficPolicyInstance"), resources.AlsoDeleteMatching("AWS::Route53::RecordSet", "HostedZoneId", "Id", resources.ZoneApexRecord)),
		moved(resources.NewRoute53CidrCollections(), "AWS::Route53::CidrCollection", resources.Global()),
		moved(resources.NewRoute53TrafficPolicies(), "AWS::Route53::TrafficPolicy", resources.Global(), resources.IdentifyByProperty("Id", "Version")),
		moved(resources.NewS3MultiRegionAccessPoints(), "AWS::S3::MultiRegionAccessPoint", resources.Global()),
		moved(resources.NewS3Buckets(), "AWS::S3::Bucket", resources.Global()),
	}
	// The driver lists CloudWatch dashboards once, for the account; cloud-nuke's own code lists them in
	// each region, so they stay in the regional list without a driver.
	if clouddriver.Path("aws") != "" {
		global = slices.Insert(global, 2, moved(resources.NewCloudWatchDashboards(), "AWS::CloudWatch::Dashboard", resources.Global(), resources.TimeFromProperty("LastModified")))
	}
	return global
}

// getRegisteredRegionalResources returns the regional resource types, each moved to the driver as
// moversFor(types) decides.
func getRegisteredRegionalResources(types []clouddriver.Type) []resources.AwsResource {
	moved, nativeWhen := moversFor(types)
	// eipOptions are those eip lists and releases an Elastic IP by. ec2, network-interface and
	// security-group judge by them too an address they would release before an instance goes, so only
	// one the run would release as eip goes.
	eipOptions := []resources.DriverBackedOption{resources.IdentifyByProperty("AllocationId"), resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.RefuseInUseAddress()}
	// Note: The order is important because it determines the order of nuking resources. Some resources need to
	// be deleted before others (Dependencies between resources exist). For example, we want to delete all EC2
	// instances before deleting the VPC.
	regional := []resources.AwsResource{
		moved(resources.NewAccessAnalyzer(), "AWS::AccessAnalyzer::Analyzer", resources.IdentifyByName()),
		// cloud-nuke's own code has no creation time for an imported certificate, so a time filter never
		// takes one. The driver dates it by its import and reports nothing that marks it imported, so a
		// run with a time filter lists certificates with cloud-nuke's own code.
		nativeWhen(resources.NewACM(), func(c config.Config) bool { return c.ACM.HasTimeFilter() }, "AWS::CertificateManager::Certificate", resources.NameFromProperty("DomainName"), resources.SkipWhenSet("InUseBy")),
		moved(resources.NewACMPCA(), "AWS::ACMPCA::CertificateAuthority", resources.NoName(), resources.LiftProtections(), resources.TimeFromProperty("LastStateChangeAt"), resources.SkipWhen("Status", "DELETED")),
		moved(resources.NewAMIs(), "AWS::EC2::Image", resources.IdentifyByProperty("ImageId"), resources.SkipWhenMatches("Name", "^AwsBackup"), resources.SkipWhenTagged("aws-managed", "true"), resources.ThenDelete("AWS::EC2::Snapshot", "SnapshotId", "BlockDeviceMappings.Ebs.SnapshotId")),
		moved(resources.NewApiGateway(), "AWS::ApiGateway::RestApi", resources.AlsoDelete("AWS::ApiGateway::BasePathMapping"), resources.AlsoDelete("AWS::ApiGateway::BasePathMappingV2")),
		moved(resources.NewApiGatewayV2(), "AWS::ApiGatewayV2::Api", resources.AlsoDelete("AWS::ApiGatewayV2::ApiMapping")),
		// AWS refuses cloud-nuke's own forced delete of a group whose deletion protection is
		// prevent-force-deletion.
		moved(resources.NewASGroups(), "AWS::AutoScaling::AutoScalingGroup", resources.SkipWhen("DeletionProtection", "prevent-force-deletion")),
		moved(resources.NewAppRunnerService(), "AWS::AppRunner::Service"),
		moved(resources.NewBackupPlan(), "AWS::Backup::BackupPlan", resources.NameFromProperty("BackupPlan.BackupPlanName"), resources.AlsoDelete("AWS::Backup::BackupSelection")),
		moved(resources.NewBackupVault(), "AWS::Backup::BackupVault", resources.SkipUndeletable(), resources.SkipWhenMatches("BackupVaultName", "(?i)^default$")),
		moved(resources.NewManagedPrometheus(), "AWS::APS::Workspace", resources.IdentifyByProperty("WorkspaceId"), resources.NameFromProperty("Alias")),
		moved(resources.NewGrafana(), "AWS::Grafana::Workspace", resources.NameFromProperty("Name"), resources.OnlyWhen("Status", "ACTIVE")),
		moved(resources.NewEventBridgeSchedule(), "AWS::Scheduler::Schedule", resources.JoinedIdentity("|", "GroupName", "Name")),
		moved(resources.NewEventBridgeScheduleGroup(), "AWS::Scheduler::ScheduleGroup", resources.SkipUndeletable(), resources.OnlyWhen("State", "ACTIVE")),
		moved(resources.NewEventBridgeArchive(), "AWS::Events::Archive"),
		moved(resources.NewEventBridgeRule(), "AWS::Events::Rule", resources.JoinedIdentity("|", "EventBusName", "Name")),
		moved(resources.NewEventBridge(), "AWS::Events::EventBus", resources.SkipUndeletable()),
		moved(resources.NewCloudtrailTrail(), "AWS::CloudTrail::Trail", resources.IdentifyByProperty("Arn"), resources.SkipUndeletable()),
		moved(resources.NewCloudFormationStacks(), "AWS::CloudFormation::Stack", resources.IdentifyByName()),
		moved(resources.NewCloudWatchAlarms(), "AWS::CloudWatch::CompositeAlarm", resources.AlsoList("AWS::CloudWatch::Alarm"), resources.TimeFromProperty("AlarmConfigurationUpdatedTimestamp")),
		moved(resources.NewCloudWatchLogGroups(), "AWS::Logs::LogGroup"),
		moved(resources.NewCloudMapServices(), "AWS::ServiceDiscovery::Service", resources.AlsoDelete("AWS::ServiceDiscovery::Instance")),
		moved(resources.NewCloudMapNamespaces(), "AWS::ServiceDiscovery::PrivateDnsNamespace", resources.AlsoList("AWS::ServiceDiscovery::PublicDnsNamespace", "AWS::ServiceDiscovery::HttpNamespace")),
		moved(resources.NewCodeDeployApplications(), "AWS::CodeDeploy::Application"),
		moved(resources.NewConfigServiceRecorders(), "AWS::Config::ConfigurationRecorder", resources.SkipUndeletable()),
		moved(resources.NewConfigServiceRules(), "AWS::Config::ConfigRule", resources.AlsoDelete("AWS::Config::RemediationConfiguration")),
		moved(resources.NewDataPipeline(), "AWS::DataPipeline::Pipeline"),
		moved(resources.NewDataSyncTask(), "AWS::DataSync::Task", resources.NameFromProperty("Name")),
		moved(resources.NewDataSyncLocation(), "AWS::DataSync::LocationS3", resources.NameFromProperty("LocationUri"), resources.AlsoList("AWS::DataSync::LocationAzureBlob", "AWS::DataSync::LocationEFS", "AWS::DataSync::LocationFSxLustre", "AWS::DataSync::LocationFSxONTAP", "AWS::DataSync::LocationFSxOpenZFS", "AWS::DataSync::LocationFSxWindows", "AWS::DataSync::LocationHDFS", "AWS::DataSync::LocationNFS", "AWS::DataSync::LocationObjectStorage", "AWS::DataSync::LocationSMB")),
		moved(resources.NewDynamoDB(), "AWS::DynamoDB::Table", resources.LiftProtections()),
		moved(resources.NewEBSVolumes(), "AWS::EC2::Volume", resources.NameFromTag("Name"), resources.OnlyWhen("State", "available", "creating", "error")),
		moved(resources.NewEBApplications(), "AWS::ElasticBeanstalk::Application", resources.AlsoDelete("AWS::ElasticBeanstalk::Environment")),
		moved(resources.NewEC2Instances(), "AWS::EC2::Instance", resources.NameFromTag("Name"), resources.TimeFromProperty("LaunchTime"), resources.IgnoreCreationTime("v0.1.0-alpha.12"), resources.SkipUndeletable(), resources.OnlyWhen("State.Name", "running", "pending", "stopped", "stopping"), resources.AlsoDeleteAs("AWS::EC2::EIP", resources.NewEIPAddresses(), eipOptions...)),
		moved(resources.NewEC2DedicatedHosts(), "AWS::EC2::Host", resources.NameFromTag("Name"), resources.OnlyWhen("State", "available", "under-assessment", "permanent-failure"), resources.SkipWhenSet("Instances")),
		moved(resources.NewEC2KeyPairs(), "AWS::EC2::KeyPair", resources.IdentifyByProperty("KeyPairId"), resources.SkipWhenCascadeKept("AWS::SSM::Parameter", "/ec2/keypair/", "KeyPairId", resources.NewSSMParameter(), "LastModifiedDate")),
		moved(resources.NewEC2PlacementGroups(), "AWS::EC2::PlacementGroup", resources.FirstSeenAge()),
		moved(resources.NewTransitGateways(), "AWS::EC2::TransitGateway", resources.NameFromTag("Name"), resources.AlsoDelete("AWS::EC2::TransitGatewayConnect"), resources.AlsoDelete("AWS::EC2::TransitGatewayPeeringAttachment"), resources.AlsoDelete("AWS::EC2::TransitGatewayAttachment")),
		moved(resources.NewTransitGatewaysRouteTables(), "AWS::EC2::TransitGatewayRouteTable", resources.NoName(), resources.SkipUndeletable()),
		// Note: nuking transitgateway vpc attachement before nuking the vpc since vpc could be associated with it.
		moved(resources.NewTransitGatewayPeeringAttachment(), "AWS::EC2::TransitGatewayPeeringAttachment"),
		moved(resources.NewTransitGatewaysVpcAttachment(), "AWS::EC2::TransitGatewayVpcAttachment", resources.NoName()),
		moved(resources.NewVPCPeeringConnection(), "AWS::EC2::VPCPeeringConnection", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		moved(resources.NewEC2Endpoints(), "AWS::EC2::VPCEndpoint", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAgeOnly(), resources.DefaultsByVPC(func(c config.Config) bool { return c.EC2Endpoint.DefaultOnly })),
		moved(resources.NewECR(), "AWS::ECR::Repository"),
		moved(resources.NewECSClusters(), "AWS::ECS::Cluster", resources.IdentifyByProperty("Arn"), resources.FirstSeenAgeFromNextRun()),
		moved(resources.NewECSServices(), "AWS::ECS::Service", resources.IdentifyByProperty("ServiceArn")),
		moved(resources.NewEgressOnlyInternetGateway(), "AWS::EC2::EgressOnlyInternetGateway", resources.NameFromTag("Name")),
		moved(resources.NewElasticFileSystem(), "AWS::EFS::FileSystem", resources.NameFromTag("Name"), resources.AlsoDelete("AWS::EFS::AccessPoint"), resources.AlsoDelete("AWS::EFS::MountTarget")),
		// AWS refuses cloud-nuke's own release of an address still associated with an instance, which
		// the driver's delete would first disassociate.
		moved(resources.NewEIPAddresses(), "AWS::EC2::EIP", eipOptions...),
		moved(resources.NewEKSClusters(), "AWS::EKS::Cluster", resources.AlsoDelete("AWS::EKS::Nodegroup"), resources.AlsoDelete("AWS::EKS::FargateProfile"), resources.OneAtATime("AWS::EKS::FargateProfile")),
		moved(resources.NewElasticCacheServerless(), "AWS::ElastiCache::ServerlessCache", resources.OnlyWhen("Status", "available")),
		moved(resources.NewElasticaches(), "AWS::ElastiCache::ReplicationGroup", resources.AlsoList("AWS::ElastiCache::CacheCluster"), resources.SkipTypeWhenSet("AWS::ElastiCache::CacheCluster", "ReplicationGroupId")),
		moved(resources.NewElasticacheParameterGroups(), "AWS::ElastiCache::ParameterGroup", resources.SkipUndeletable()),
		moved(resources.NewElasticacheSubnetGroups(), "AWS::ElastiCache::SubnetGroup", resources.SkipUndeletable(), resources.SkipWhenMatches("CacheSubnetGroupName", "default")),
		moved(resources.NewLoadBalancers(), "AWS::ElasticLoadBalancing::LoadBalancer"),
		moved(resources.NewLoadBalancersV2(), "AWS::ElasticLoadBalancingV2::LoadBalancer"),
		moved(resources.NewGuardDuty(), "AWS::GuardDuty::Detector", resources.NoName()),
		moved(resources.NewKinesisFirehose(), "AWS::KinesisFirehose::DeliveryStream"),
		moved(resources.NewKinesisStreams(), "AWS::Kinesis::Stream", resources.AlsoDelete("AWS::Kinesis::StreamConsumer")),
		moved(resources.NewKmsCustomerKeys(), "AWS::KMS::Key", resources.AlsoList("AWS::KMS::ReplicaKey"), resources.NamesFromReferencing("AWS::KMS::Alias", "TargetKeyId", "alias/", func(c config.Config) bool { return c.KMSCustomerKeys.IncludeUnaliasedKeys }), resources.SkipUndeletable()),
		moved(resources.NewLambdaFunctions(), "AWS::Lambda::Function", resources.TimeFromProperty("LastModified")),
		moved(resources.NewLambdaLayers(), "AWS::Lambda::LayerVersion", resources.NameFromProperty("LayerName"), resources.TagsFromParent("AWS::Lambda::Layer", "LayerName")),
		moved(resources.NewLaunchConfigs(), "AWS::AutoScaling::LaunchConfiguration"),
		moved(resources.NewLaunchTemplates(), "AWS::EC2::LaunchTemplate", resources.IdentifyByName()),
		moved(resources.NewMacieMember(), "AWS::Macie::Session", resources.IdentifyByProperty("Status"), resources.NoName(), resources.AlsoDeleteAllOf("AWS::Macie::Member")),
		moved(resources.NewMSKCluster(), "AWS::MSK::Cluster", resources.AlsoList("AWS::MSK::ServerlessCluster")),
		moved(resources.NewMQBroker(), "AWS::AmazonMQ::Broker"),
		moved(resources.NewNatGateways(), "AWS::EC2::NatGateway", resources.NameFromTag("Name"), resources.DefaultsByVPC(func(c config.Config) bool { return c.NATGateway.DefaultOnly })),
		moved(resources.NewOpenSearchDomains(), "AWS::OpenSearchService::Domain", resources.FirstSeenAgeFromNextRunWhenTimed()),
		resources.NewDBGlobalClusterMemberships(),
		// RDS's API serves DocumentDB and Neptune too. cloud-nuke's own code lists every engine's
		// instances, clusters and DB parameter groups, as rds-global-cluster does global clusters, which
		// the driver lists under each service's types.
		moved(resources.NewDBInstances(), "AWS::RDS::DBInstance", resources.LiftProtections(), resources.AlsoList("AWS::DocDB::DBInstance", "AWS::Neptune::DBInstance")),
		moved(resources.NewDBSubnetGroups(), "AWS::RDS::DBSubnetGroup", resources.SkipUndeletable(), resources.FirstSeenAgeFromNextRunWhenTimed()),
		// AWS refuses cloud-nuke's own delete of a cluster still in a global database, which the driver's
		// would first detach; rds-global-cluster-membership, earlier in the region, detaches it.
		moved(resources.NewDBClusters(), "AWS::RDS::DBCluster", resources.LiftProtections(), resources.AlsoList("AWS::DocDB::DBCluster", "AWS::Neptune::DBCluster"), resources.RefuseWhenSet("GlobalClusterIdentifier", "InvalidDBClusterStateFault")),
		moved(resources.NewRdsProxy(), "AWS::RDS::DBProxy"),
		moved(resources.NewRdsSnapshot(), "AWS::RDS::DBSnapshot", resources.IdentifyByProperty("DBSnapshotIdentifier"), resources.NameFromProperty("DBSnapshotIdentifier"), resources.SkipUndeletable(), resources.OnlyWhen("Status", "available", "failed")),
		moved(resources.NewRdsClusterSnapshot(), "AWS::RDS::ClusterSnapshot", resources.IdentifyByProperty("DBClusterSnapshotIdentifier"), resources.NameFromProperty("DBClusterSnapshotIdentifier"), resources.OnlyWhen("Status", "available", "failed"), resources.SkipWhen("SnapshotType", "automated", "awsbackup")),
		moved(resources.NewRdsParameterGroup(), "AWS::RDS::DBParameterGroup", resources.SkipUndeletable(), resources.AlsoList("AWS::Neptune::DBParameterGroup")),
		moved(resources.NewRedshiftClusters(), "AWS::Redshift::Cluster"),
		moved(resources.NewRedshiftSnapshotCopyGrants(), "AWS::Redshift::SnapshotCopyGrant", resources.IdentifyByName()),
		moved(resources.NewResourceShares(), "AWS::RAM::ResourceShare", resources.OnlyWhen("Status", "ACTIVE")),
		moved(resources.NewS3AccessPoints(), "AWS::S3::AccessPoint"),
		moved(resources.NewS3ObjectLambdaAccessPoints(), "AWS::S3ObjectLambda::AccessPoint"),
		moved(resources.NewSageMakerNotebookInstances(), "AWS::SageMaker::NotebookInstance", resources.IdentifyByName()),
		moved(resources.NewSageMakerStudio(), "AWS::SageMaker::Domain", resources.AlsoDeleteAllOf("AWS::SageMaker::MlflowTrackingServer"), resources.AlsoDelete("AWS::SageMaker::App"), resources.AlsoDelete("AWS::SageMaker::Space"), resources.AlsoDelete("AWS::SageMaker::UserProfile"), resources.ThenDelete("AWS::EFS::MountTarget", "FileSystemId", "HomeEfsFileSystemId"), resources.ThenDelete("AWS::EFS::FileSystem", "FileSystemId", "HomeEfsFileSystemId")),
		moved(resources.NewSageMakerEndpoint(), "AWS::SageMaker::Endpoint", resources.IdentifyByName(), resources.AlsoDelete("AWS::SageMaker::InferenceComponent")),
		moved(resources.NewSageMakerEndpointConfig(), "AWS::SageMaker::EndpointConfig", resources.IdentifyByName()),
		moved(resources.NewSecretsManagerSecrets(), "AWS::SecretsManager::Secret", resources.TimeFromProperty("LastAccessedDate")),
		moved(resources.NewSSMParameter(), "AWS::SSM::Parameter", resources.TimeFromProperty("LastModifiedDate"), resources.SkipWhenMatches("Name", "^/aws/")),
		moved(resources.NewSecurityHub(), "AWS::SecurityHub::Hub", resources.NoName()),
		moved(resources.NewSesConfigurationSet(), "AWS::SES::ConfigurationSet"),
		moved(resources.NewSesEmailTemplates(), "AWS::SES::Template"),
		moved(resources.NewSesIdentities(), "AWS::SES::EmailIdentity"),
		moved(resources.NewSesReceiptRule(), "AWS::SES::ReceiptRuleSet", resources.SkipUndeletable()),
		moved(resources.NewSesReceiptFilter(), "AWS::SES::ReceiptFilter"),
		moved(resources.NewSnapshots(), "AWS::EC2::Snapshot", resources.NoName(), resources.IdentifyByProperty("SnapshotId"), resources.OnlyWhen("State", "completed", "error"), resources.SkipWhenTagged("aws:backup:source-resource"), resources.SkipUndeletable(), resources.AlsoDeleteMatching("AWS::EC2::Image", "BlockDeviceMappings.Ebs.SnapshotId", "SnapshotId")),
		moved(resources.NewSNSTopic(), "AWS::SNS::Topic", resources.FirstSeenAge()),
		moved(resources.NewSqsQueue(), "AWS::SQS::Queue", resources.NameFromProperty("QueueUrl")),
		moved(resources.NewEC2IPAM(), "AWS::EC2::IPAM", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::IPAMAllocation"), resources.AlsoDelete("AWS::EC2::IPAMPool"), resources.DeepestFirst("AWS::EC2::IPAMPool", "PoolDepth"), resources.AlsoDelete("AWS::EC2::IPAMScope")),
		moved(resources.NewEC2IPAMScope(), "AWS::EC2::IPAMScope", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		moved(resources.NewEC2IPAMResourceDiscovery(), "AWS::EC2::IPAMResourceDiscovery", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		moved(resources.NewEC2IPAMPool(), "AWS::EC2::IPAMPool", resources.NameFromTag("Name"), resources.OnlyWhen("State", "create-complete"), resources.FirstSeenAge()),
		resources.NewEC2IPAMByoasn(),
		moved(resources.NewEC2IPAMCustomAllocation(), "AWS::EC2::IPAMAllocation", resources.NoName(), resources.IdentifyByProperty("IpamPoolAllocationId")),
		moved(resources.NewNetworkFirewalls(), "AWS::NetworkFirewall::Firewall", resources.IdentifyByName(), resources.NameFromTagOrName("Name"), resources.FirstSeenAge()),
		moved(resources.NewNetworkFirewallPolicy(), "AWS::NetworkFirewall::FirewallPolicy", resources.IdentifyByName(), resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.SkipWhenReferencedBy("AWS::NetworkFirewall::Firewall")),
		moved(resources.NewNetworkFirewallRuleGroup(), "AWS::NetworkFirewall::RuleGroup", resources.NameFromTagOrName("Name"), resources.FirstSeenAge(), resources.SkipWhenReferencedBy("AWS::NetworkFirewall::FirewallPolicy")),
		moved(resources.NewNetworkFirewallTLSConfig(), "AWS::NetworkFirewall::TLSInspectionConfiguration", resources.IdentifyByName(), resources.NameFromTagOrName("Name"), resources.FirstSeenAge()),
		resources.NewNetworkFirewallResourcePolicy(),
		moved(resources.NewVPCLatticeServiceNetwork(), "AWS::VpcLattice::ServiceNetwork", resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkServiceAssociation"), resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkVpcAssociation"), resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkResourceAssociation")),
		moved(resources.NewVPCLatticeService(), "AWS::VpcLattice::Service", resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkServiceAssociation")),
		moved(resources.NewVPCLatticeTargetGroup(), "AWS::VpcLattice::TargetGroup"),
		// Note: VPC deletion order per AWS docs (https://docs.aws.amazon.com/vpc/latest/userguide/delete-vpc.html):
		// 1. Route Tables (custom route tables must be disassociated and deleted before subnets/VPC)
		moved(resources.NewRouteTable(), "AWS::EC2::RouteTable", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::SubnetRouteTableAssociation"), resources.DefaultsByVPC(func(c config.Config) bool { return c.RouteTable.DefaultOnly })),
		// 2. Network Interfaces (ENIs must be deleted before security groups and subnets)
		moved(resources.NewNetworkInterface(), "AWS::EC2::NetworkInterface", resources.NameFromTag("Name"), resources.OnlyWhen("InterfaceType", "interface"), resources.FirstSeenAge(), resources.DefaultsByVPC(func(c config.Config) bool { return c.NetworkInterface.DefaultOnly }, "VpcId"), resources.AlsoDeleteAs("AWS::EC2::EIP", resources.NewEIPAddresses(), eipOptions...), resources.AlsoDelete("AWS::EC2::Instance")),
		// 3. Security Groups (must be deleted before VPC, after ENIs that reference them)
		nativeWhen(resources.NewSecurityGroup(), func(c config.Config) bool { return c.SecurityGroup.DefaultOnly }, "AWS::EC2::SecurityGroup", resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupIngress", "SourceSecurityGroupId"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupEgress", "DestinationSecurityGroupId"), resources.AlsoDeleteAs("AWS::EC2::EIP", resources.NewEIPAddresses(), eipOptions...), resources.AlsoDelete("AWS::EC2::Instance")),
		// 4. Network ACLs (must be deleted before subnets)
		moved(resources.NewNetworkACL(), "AWS::EC2::NetworkAcl", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::SubnetNetworkAclAssociation")),
		// 5. Subnets (after ENIs, security groups, network ACLs)
		moved(resources.NewEC2Subnet(), "AWS::EC2::Subnet", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.EC2Subnet.DefaultOnly }, "DefaultForAz", true)),
		// 6. Internet Gateways (detach and delete before VPC)
		moved(resources.NewInternetGateway(), "AWS::EC2::InternetGateway", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.InternetGateway.DefaultOnly }, "AttachedToDefaultVpc", false), resources.AlsoDelete("AWS::EC2::VPCGatewayAttachment")),
		// 7. VPCs (must be deleted last after all VPC-dependent resources)
		moved(resources.NewEC2VPC(), "AWS::EC2::VPC", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.VPC.DefaultOnly }, "IsDefault", true), resources.AlsoDelete("AWS::EC2::VPCPeeringConnection"), resources.AlsoDeleteMatching("AWS::EC2::VPCPeeringConnection", "PeerVpcId", "VpcId"), resources.AlsoDelete("AWS::EC2::SubnetRouteTableAssociation"), resources.AlsoDelete("AWS::EC2::RouteTable"), resources.AlsoDelete("AWS::EC2::NetworkInterface"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupIngress", "SourceSecurityGroupId"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupEgress", "DestinationSecurityGroupId"), resources.AlsoDelete("AWS::EC2::SecurityGroup"), resources.AlsoDelete("AWS::EC2::Subnet"), resources.AlsoDelete("AWS::EC2::VPCGatewayAttachment"), resources.AlsoDelete("AWS::EC2::InternetGateway"), resources.AlsoDelete("AWS::EC2::VPNGateway")),
		// 8. DHCP Options (can be deleted after VPC since they're just disassociated)
		moved(resources.NewEC2DhcpOptions(), "AWS::EC2::DHCPOptions", resources.SkipWhenNamedBy("AWS::EC2::VPC", "DhcpOptionsId", "IsDefault", "true"), resources.AlsoDelete("AWS::EC2::VPCDHCPOptionsAssociation")),
	}
	// Without a driver, cloud-nuke's own code lists CloudWatch dashboards in each region, right after
	// the alarms, as it always has.
	if clouddriver.Path("aws") == "" {
		for i, r := range regional {
			if r.ResourceName() == "cloudwatch-alarm" {
				regional = slices.Insert(regional, i+1, resources.NewCloudWatchDashboards())
				break
			}
		}
	}
	return regional
}

// moversFor returns the registry's two ways to move a type to the driver: moved wraps it in
// resources.DriverBacked, and nativeWhen in resources.NativeWhen. Each keeps the type on cloud-nuke's
// own code where ownCodeFor(types) says to.
func moversFor(types []clouddriver.Type) (
	moved func(resources.AwsResource, string, ...resources.DriverBackedOption) resources.AwsResource,
	nativeWhen func(resources.AwsResource, func(config.Config) bool, string, ...resources.DriverBackedOption) resources.AwsResource,
) {
	own := ownCodeFor(types)
	moved = func(r resources.AwsResource, driverType string, opts ...resources.DriverBackedOption) resources.AwsResource {
		if own(r, driverType, opts) {
			return r
		}
		return resources.DriverBacked(r, driverType, opts...)
	}
	nativeWhen = func(r resources.AwsResource, use func(config.Config) bool, driverType string, opts ...resources.DriverBackedOption) resources.AwsResource {
		if own(r, driverType, opts) {
			return r
		}
		return resources.NativeWhen(r, use, driverType, opts...)
	}
	return moved, nativeWhen
}

// ownCodeFor returns whether a type keeps cloud-nuke's own code, given the driver's types: when the
// driver does not report its driver type, or a type its AlsoList names, as one it both lists and
// deletes, since through the driver some of its resources could not be found or deleted; when it does
// not report a type the type reads to judge what AWS would refuse as one it both lists and gets, since
// through the driver it would fail what cloud-nuke's own code deletes; or when its
// cloud-nuke code filters on tags that the driver reports none of, for its driver type or any type
// its AlsoList names, since through the driver no tag, cloud-nuke-excluded among them, could keep
// such a resource. It says why once a type, in a debug line. Without types, every type moves.
func ownCodeFor(types []clouddriver.Type) func(resources.AwsResource, string, []resources.DriverBackedOption) bool {
	known := map[string]clouddriver.Type{}
	for _, t := range types {
		known[t.Type] = t
	}
	keep := func(r resources.AwsResource, format string, args ...any) bool {
		if _, logged := keptOwn.LoadOrStore(r.ResourceName(), true); !logged {
			logging.Debugf("[cloud driver] keeping %s on cloud-nuke's own code: "+format, append([]any{r.ResourceName()}, args...)...)
		}
		return true
	}
	return func(r resources.AwsResource, driverType string, opts []resources.DriverBackedOption) bool {
		if types == nil {
			return false
		}
		listed := resources.ListedDriverTypes(driverType, opts...)
		for _, typ := range listed {
			if t, ok := known[typ]; !ok || !t.ListsAndDeletes() {
				return keep(r, "the driver does not both list and delete %s", typ)
			}
		}
		for _, typ := range resources.ReadDriverTypes(opts...) {
			if t, ok := known[typ]; !ok || !slices.Contains(t.Methods, "list") || !slices.Contains(t.Methods, "get") {
				return keep(r, "the driver does not both list and get %s, which it reads to judge what AWS would refuse", typ)
			}
		}
		// A type whose code filters on its own resources' tags needs them for every type it lists.
		tagged := listed
		if other, ok := tagsOf[driverType]; ok {
			tagged = []string{other}
		}
		for _, typ := range tagged {
			if t, ok := known[typ]; ok && !t.Taggable {
				return keep(r, "the driver reports no tags for %s, so no tag could keep one of its resources", typ)
			}
		}
		return false
	}
}

// keptOwn holds the name of each type ownCodeFor kept on cloud-nuke's own code and said so.
var keptOwn sync.Map

// tagsOf names, for each moved type whose cloud-nuke code does not filter on its own resources' tags,
// the driver type whose tags it filters on instead, or none. Every other moved type's code is taken
// to filter on its own tags.
var tagsOf = map[string]string{
	// Their code reads no tags.
	"AWS::AutoScaling::LaunchConfiguration": "",
	"AWS::CloudWatch::Dashboard":            "",
	"AWS::Config::ConfigurationRecorder":    "",
	"AWS::EC2::IPAMAllocation":              "",
	"AWS::IAM::Group":                       "",
	"AWS::IAM::ServiceLinkedRole":           "",
	"AWS::Route53::CidrCollection":          "",
	"AWS::Route53::TrafficPolicy":           "",
	"AWS::S3::AccessPoint":                  "",
	"AWS::S3::MultiRegionAccessPoint":       "",
	"AWS::S3ObjectLambda::AccessPoint":      "",
	"AWS::SES::ConfigurationSet":            "",
	"AWS::SES::EmailIdentity":               "",
	"AWS::SES::ReceiptFilter":               "",
	"AWS::SES::ReceiptRuleSet":              "",
	"AWS::SES::Template":                    "",
	// AWS refuses to read an archive's tags, so cloud-nuke's own code lists no archive.
	"AWS::Events::Archive": "",
	// A layer version has no tags; lambda-layer filters it on its layer's.
	"AWS::Lambda::LayerVersion": "AWS::Lambda::Layer",
}

// driverDiscoveryTimeout is how long a run waits for the driver to start and describe its types, so
// a driver that never answers fails the run rather than hang it.
const driverDiscoveryTimeout = 2 * time.Minute

// driverTypes are the AWS driver's types, asked once a run with the credentials the global region's
// session has. They are none without a driver.
var driverTypes = sync.OnceValues(func() ([]clouddriver.Type, error) {
	if clouddriver.Path("aws") == "" {
		return nil, nil
	}
	cfg, err := NewSession(GlobalRegion)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), driverDiscoveryTimeout)
	defer cancel()
	return resources.DriverTypes(ctx, cfg)
})

func toAwsResourcesPointer(res []resources.AwsResource) []*resources.AwsResource {
	var awsResourcePointers []*resources.AwsResource
	for i := range res {
		awsResourcePointers = append(awsResourcePointers, &res[i])
	}

	return awsResourcePointers
}

func initRegisteredResources(res []*resources.AwsResource, session aws.Config, accountID string) []*resources.AwsResource {
	for _, r := range res {
		(*r).Init(session, accountID)
	}

	return res
}
