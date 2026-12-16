package aws

import (
	"context"
	"maps"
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
	registeredResources := getRegisteredGlobalResources()
	registeredResources = append(registeredResources, getRegisteredRegionalResources()...)

	return toAwsResourcesPointer(registeredResources)
}

// GetAndInitRegisteredResources - returns a list of all registered resources with initialization.
// accountID is the account the session belongs to, or empty when it could not be read.
func GetAndInitRegisteredResources(session aws.Config, region, accountID string) []*resources.AwsResource {
	var registeredResources []resources.AwsResource
	if region == GlobalRegion {
		registeredResources = getRegisteredGlobalResources()
	} else {
		registeredResources = getRegisteredRegionalResources()
	}

	return initRegisteredResources(toAwsResourcesPointer(registeredResources), session, accountID)
}

// getRegisteredGlobalResources returns cloud-nuke's own global resource types, then the generic ones.
func getRegisteredGlobalResources() []resources.AwsResource {
	return append(globalResources(), genericResources(true)...)
}

// getRegisteredRegionalResources returns cloud-nuke's own regional resource types, then the generic
// ones, which come last since no order is known for them: a delete that fails on what still depends
// on it succeeds on a later run.
func getRegisteredRegionalResources() []resources.AwsResource {
	return append(regionalResources(), genericResources(false)...)
}

// globalResources returns cloud-nuke's own global resource types.
// Note: The order is important for IAM resources due to dependencies:
// 1. Users (removes itself from groups, detaches its policies)
// 2. Groups (removes remaining users, detaches its policies)
// 3. Roles (deletes instance profiles, detaches policies)
// 4. Service Linked Roles (special AWS-managed roles)
// 5. Instance Profiles (any remaining standalone profiles)
// 6. Policies (now fully detached from all entities)
func globalResources() []resources.AwsResource {
	global := []resources.AwsResource{
		resources.DriverBacked(resources.NewCloudfrontDistributions(), "AWS::CloudFront::Distribution", resources.Global(), resources.LiftProtections()),
		resources.DriverBacked(resources.NewDBGlobalClusters(), "AWS::RDS::GlobalCluster", resources.Global(), resources.AlsoList("AWS::DocDB::GlobalCluster", "AWS::Neptune::GlobalCluster")),
		// IAM deletion order: Users -> Groups -> Roles -> ServiceLinkedRoles -> InstanceProfiles -> Policies
		resources.DriverBacked(resources.NewIAMUsers(), "AWS::IAM::User", resources.Global(), resources.AlsoDeleteMatching("AWS::IAM::VirtualMFADevice", "Users", "UserName")),
		resources.DriverBacked(resources.NewIAMGroups(), "AWS::IAM::Group", resources.Global()),
		resources.DriverBacked(resources.NewIAMRoles(), "AWS::IAM::Role", resources.Global(), resources.SkipUndeletable(), resources.SkipWhenMatches("RoleName", "OrganizationAccountAccessRole|^AWSServiceRoleFor"), resources.SkipWhenMatches("Arn", "aws-reserved"), resources.AlsoDelete("AWS::IAM::InstanceProfile")),
		resources.DriverBacked(resources.NewIAMServiceLinkedRoles(), "AWS::IAM::ServiceLinkedRole", resources.Global(), resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewIAMInstanceProfiles(), "AWS::IAM::InstanceProfile", resources.Global()),
		resources.DriverBacked(resources.NewIAMPolicies(), "AWS::IAM::ManagedPolicy", resources.Global(), resources.AlsoUnset("PermissionsBoundary", "PolicyArn", "AWS::IAM::Role", "AWS::IAM::User")),
		resources.DriverBacked(resources.NewOIDCProviders(), "AWS::IAM::OIDCProvider", resources.Global(), resources.NameFromPropertyWithout("Url", "https://")),
		resources.DriverBacked(resources.NewRoute53HostedZone(), "AWS::Route53::HostedZone", resources.Global(), resources.SkipUndeletable(), resources.AlsoDelete("AWS::Route53::TrafficPolicyInstance"), resources.AlsoDeleteMatching("AWS::Route53::RecordSet", "HostedZoneId", "Id", resources.ZoneApexNS)),
		resources.DriverBacked(resources.NewRoute53CidrCollections(), "AWS::Route53::CidrCollection", resources.Global()),
		resources.DriverBacked(resources.NewRoute53TrafficPolicies(), "AWS::Route53::TrafficPolicy", resources.Global(), resources.IdentifyByProperty("Id", "Version")),
		resources.DriverBacked(resources.NewS3MultiRegionAccessPoints(), "AWS::S3::MultiRegionAccessPoint", resources.Global()),
		resources.DriverBacked(resources.NewS3Buckets(), "AWS::S3::Bucket", resources.Global()),
	}
	// The driver lists CloudWatch dashboards once, for the account; cloud-nuke's own code lists them in
	// each region, so they stay in the regional list without a driver.
	if clouddriver.Path("aws") != "" {
		global = slices.Insert(global, 2, resources.DriverBacked(resources.NewCloudWatchDashboards(), "AWS::CloudWatch::Dashboard", resources.Global(), resources.TimeFromProperty("LastModified")))
	}
	return global
}

func regionalResources() []resources.AwsResource {
	// Note: The order is important because it determines the order of nuking resources. Some resources need to
	// be deleted before others (Dependencies between resources exist). For example, we want to delete all EC2
	// instances before deleting the VPC.
	regional := []resources.AwsResource{
		resources.DriverBacked(resources.NewAccessAnalyzer(), "AWS::AccessAnalyzer::Analyzer", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewACM(), "AWS::CertificateManager::Certificate", resources.NameFromProperty("DomainName"), resources.SkipWhenSet("InUseBy")),
		resources.DriverBacked(resources.NewACMPCA(), "AWS::ACMPCA::CertificateAuthority", resources.NoName(), resources.LiftProtections(), resources.TimeFromProperty("LastStateChangeAt"), resources.SkipWhen("Status", "DELETED")),
		resources.DriverBacked(resources.NewAMIs(), "AWS::EC2::Image", resources.IdentifyByProperty("ImageId"), resources.SkipWhenMatches("Name", "^AwsBackup"), resources.SkipWhenTagged("aws-managed", "true"), resources.ThenDelete("AWS::EC2::Snapshot", "SnapshotId", "BlockDeviceMappings.Ebs.SnapshotId")),
		resources.DriverBacked(resources.NewApiGateway(), "AWS::ApiGateway::RestApi", resources.AlsoDelete("AWS::ApiGateway::BasePathMapping"), resources.AlsoDelete("AWS::ApiGateway::BasePathMappingV2")),
		resources.DriverBacked(resources.NewApiGatewayV2(), "AWS::ApiGatewayV2::Api", resources.AlsoDelete("AWS::ApiGatewayV2::ApiMapping")),
		resources.DriverBacked(resources.NewASGroups(), "AWS::AutoScaling::AutoScalingGroup"),
		resources.DriverBacked(resources.NewAppRunnerService(), "AWS::AppRunner::Service"),
		resources.DriverBacked(resources.NewBackupPlan(), "AWS::Backup::BackupPlan", resources.NameFromProperty("BackupPlan.BackupPlanName"), resources.AlsoDelete("AWS::Backup::BackupSelection")),
		resources.DriverBacked(resources.NewBackupVault(), "AWS::Backup::BackupVault", resources.SkipUndeletable(), resources.SkipWhenMatches("BackupVaultName", "(?i)^default$")),
		resources.DriverBacked(resources.NewManagedPrometheus(), "AWS::APS::Workspace", resources.IdentifyByProperty("WorkspaceId"), resources.NameFromProperty("Alias")),
		resources.DriverBacked(resources.NewGrafana(), "AWS::Grafana::Workspace", resources.OnlyWhen("Status", "ACTIVE")),
		resources.DriverBacked(resources.NewEventBridgeSchedule(), "AWS::Scheduler::Schedule", resources.JoinedIdentity("|", "GroupName", "Name")),
		resources.DriverBacked(resources.NewEventBridgeScheduleGroup(), "AWS::Scheduler::ScheduleGroup", resources.SkipUndeletable(), resources.OnlyWhen("State", "ACTIVE")),
		resources.DriverBacked(resources.NewEventBridgeArchive(), "AWS::Events::Archive"),
		resources.DriverBacked(resources.NewEventBridgeRule(), "AWS::Events::Rule", resources.JoinedIdentity("|", "EventBusName", "Name")),
		resources.DriverBacked(resources.NewEventBridge(), "AWS::Events::EventBus", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewCloudtrailTrail(), "AWS::CloudTrail::Trail", resources.IdentifyByProperty("Arn"), resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewCloudFormationStacks(), "AWS::CloudFormation::Stack", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewCloudWatchAlarms(), "AWS::CloudWatch::CompositeAlarm", resources.AlsoList("AWS::CloudWatch::Alarm"), resources.TimeFromProperty("AlarmConfigurationUpdatedTimestamp")),
		resources.DriverBacked(resources.NewCloudWatchLogGroups(), "AWS::Logs::LogGroup"),
		resources.DriverBacked(resources.NewCloudMapServices(), "AWS::ServiceDiscovery::Service", resources.AlsoDelete("AWS::ServiceDiscovery::Instance")),
		resources.DriverBacked(resources.NewCloudMapNamespaces(), "AWS::ServiceDiscovery::PrivateDnsNamespace", resources.AlsoList("AWS::ServiceDiscovery::PublicDnsNamespace", "AWS::ServiceDiscovery::HttpNamespace")),
		resources.DriverBacked(resources.NewCodeDeployApplications(), "AWS::CodeDeploy::Application"),
		resources.DriverBacked(resources.NewConfigServiceRecorders(), "AWS::Config::ConfigurationRecorder", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewConfigServiceRules(), "AWS::Config::ConfigRule", resources.AlsoDelete("AWS::Config::RemediationConfiguration")),
		resources.DriverBacked(resources.NewDataPipeline(), "AWS::DataPipeline::Pipeline"),
		resources.DriverBacked(resources.NewDataSyncTask(), "AWS::DataSync::Task"),
		resources.DriverBacked(resources.NewDataSyncLocation(), "AWS::DataSync::LocationS3", resources.NameFromProperty("LocationUri"), resources.AlsoList("AWS::DataSync::LocationAzureBlob", "AWS::DataSync::LocationEFS", "AWS::DataSync::LocationFSxLustre", "AWS::DataSync::LocationFSxONTAP", "AWS::DataSync::LocationFSxOpenZFS", "AWS::DataSync::LocationFSxWindows", "AWS::DataSync::LocationHDFS", "AWS::DataSync::LocationNFS", "AWS::DataSync::LocationObjectStorage", "AWS::DataSync::LocationSMB")),
		resources.DriverBacked(resources.NewDynamoDB(), "AWS::DynamoDB::Table", resources.LiftProtections()),
		resources.DriverBacked(resources.NewEBSVolumes(), "AWS::EC2::Volume", resources.NameFromTag("Name"), resources.OnlyWhen("State", "available", "creating", "error")),
		resources.DriverBacked(resources.NewEBApplications(), "AWS::ElasticBeanstalk::Application", resources.AlsoDelete("AWS::ElasticBeanstalk::Environment")),
		resources.DriverBacked(resources.NewEC2Instances(), "AWS::EC2::Instance", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.OnlyWhen("State.Name", "running", "pending", "stopped", "stopping"), resources.AlsoDelete("AWS::EC2::EIP")),
		resources.DriverBacked(resources.NewEC2DedicatedHosts(), "AWS::EC2::Host", resources.NameFromTag("Name"), resources.OnlyWhen("State", "available", "under-assessment", "permanent-failure"), resources.SkipWhenSet("Instances")),
		resources.DriverBacked(resources.NewEC2KeyPairs(), "AWS::EC2::KeyPair", resources.IdentifyByProperty("KeyPairId"), resources.SkipWhenCascadeKept("AWS::SSM::Parameter", "/ec2/keypair/", "KeyPairId", func(c config.Config) config.ResourceType { return c.SSMParameter })),
		resources.DriverBacked(resources.NewEC2PlacementGroups(), "AWS::EC2::PlacementGroup", resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewTransitGateways(), "AWS::EC2::TransitGateway", resources.NameFromTag("Name"), resources.AlsoDelete("AWS::EC2::TransitGatewayConnect"), resources.AlsoDelete("AWS::EC2::TransitGatewayPeeringAttachment"), resources.AlsoDelete("AWS::EC2::TransitGatewayAttachment")),
		resources.DriverBacked(resources.NewTransitGatewaysRouteTables(), "AWS::EC2::TransitGatewayRouteTable", resources.NoName(), resources.SkipUndeletable()),
		// Note: nuking transitgateway vpc attachement before nuking the vpc since vpc could be associated with it.
		resources.DriverBacked(resources.NewTransitGatewayPeeringAttachment(), "AWS::EC2::TransitGatewayPeeringAttachment"),
		resources.DriverBacked(resources.NewTransitGatewaysVpcAttachment(), "AWS::EC2::TransitGatewayVpcAttachment", resources.NoName()),
		resources.DriverBacked(resources.NewVPCPeeringConnection(), "AWS::EC2::VPCPeeringConnection", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewEC2Endpoints(), "AWS::EC2::VPCEndpoint", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAgeOnly(), resources.DefaultsByVPC(func(c config.Config) bool { return c.EC2Endpoint.DefaultOnly })),
		resources.DriverBacked(resources.NewECR(), "AWS::ECR::Repository"),
		resources.DriverBacked(resources.NewECSClusters(), "AWS::ECS::Cluster", resources.IdentifyByProperty("Arn"), resources.FirstSeenAgeFromNextRun()),
		resources.DriverBacked(resources.NewECSServices(), "AWS::ECS::Service", resources.IdentifyByProperty("ServiceArn")),
		resources.DriverBacked(resources.NewEgressOnlyInternetGateway(), "AWS::EC2::EgressOnlyInternetGateway", resources.NameFromTag("Name")),
		resources.DriverBacked(resources.NewElasticFileSystem(), "AWS::EFS::FileSystem", resources.NameFromTag("Name"), resources.AlsoDelete("AWS::EFS::AccessPoint"), resources.AlsoDelete("AWS::EFS::MountTarget")),
		resources.DriverBacked(resources.NewEIPAddresses(), "AWS::EC2::EIP", resources.IdentifyByProperty("AllocationId"), resources.NameFromTag("Name"), resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewEKSClusters(), "AWS::EKS::Cluster", resources.AlsoDelete("AWS::EKS::Nodegroup"), resources.AlsoDelete("AWS::EKS::FargateProfile")),
		resources.DriverBacked(resources.NewElasticCacheServerless(), "AWS::ElastiCache::ServerlessCache", resources.OnlyWhen("Status", "available")),
		resources.DriverBacked(resources.NewElasticaches(), "AWS::ElastiCache::ReplicationGroup", resources.AlsoList("AWS::ElastiCache::CacheCluster"), resources.SkipTypeWhenSet("AWS::ElastiCache::CacheCluster", "ReplicationGroupId")),
		resources.DriverBacked(resources.NewElasticacheParameterGroups(), "AWS::ElastiCache::ParameterGroup", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewElasticacheSubnetGroups(), "AWS::ElastiCache::SubnetGroup", resources.SkipUndeletable(), resources.SkipWhenMatches("CacheSubnetGroupName", "default")),
		resources.DriverBacked(resources.NewLoadBalancers(), "AWS::ElasticLoadBalancing::LoadBalancer"),
		resources.DriverBacked(resources.NewLoadBalancersV2(), "AWS::ElasticLoadBalancingV2::LoadBalancer"),
		resources.DriverBacked(resources.NewGuardDuty(), "AWS::GuardDuty::Detector", resources.NoName()),
		resources.DriverBacked(resources.NewKinesisFirehose(), "AWS::KinesisFirehose::DeliveryStream"),
		resources.DriverBacked(resources.NewKinesisStreams(), "AWS::Kinesis::Stream", resources.AlsoDelete("AWS::Kinesis::StreamConsumer")),
		resources.DriverBacked(resources.NewKmsCustomerKeys(), "AWS::KMS::Key", resources.NamesFromReferencing("AWS::KMS::Alias", "TargetKeyId", "alias/", func(c config.Config) bool { return c.KMSCustomerKeys.IncludeUnaliasedKeys }), resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewLambdaFunctions(), "AWS::Lambda::Function", resources.TimeFromProperty("LastModified")),
		resources.DriverBacked(resources.NewLambdaLayers(), "AWS::Lambda::LayerVersion", resources.NameFromProperty("LayerName"), resources.TagsFromParent("AWS::Lambda::Layer", "LayerName")),
		resources.DriverBacked(resources.NewLaunchConfigs(), "AWS::AutoScaling::LaunchConfiguration"),
		resources.DriverBacked(resources.NewLaunchTemplates(), "AWS::EC2::LaunchTemplate", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewMacieMember(), "AWS::Macie::Session", resources.IdentifyByProperty("Status"), resources.NoName(), resources.AlsoDeleteAllOf("AWS::Macie::Member")),
		resources.DriverBacked(resources.NewMSKCluster(), "AWS::MSK::Cluster", resources.AlsoList("AWS::MSK::ServerlessCluster")),
		resources.DriverBacked(resources.NewMQBroker(), "AWS::AmazonMQ::Broker"),
		resources.DriverBacked(resources.NewNatGateways(), "AWS::EC2::NatGateway", resources.NameFromTag("Name"), resources.DefaultsByVPC(func(c config.Config) bool { return c.NATGateway.DefaultOnly })),
		resources.DriverBacked(resources.NewOpenSearchDomains(), "AWS::OpenSearchService::Domain", resources.FirstSeenAge()),
		resources.NewDBGlobalClusterMemberships(),
		// RDS's API serves DocumentDB and Neptune too. cloud-nuke's own code lists every engine's
		// instances, clusters and DB parameter groups, as rds-global-cluster does global clusters, which
		// the driver lists under each service's types.
		resources.DriverBacked(resources.NewDBInstances(), "AWS::RDS::DBInstance", resources.LiftProtections(), resources.AlsoList("AWS::DocDB::DBInstance", "AWS::Neptune::DBInstance")),
		resources.DriverBacked(resources.NewDBSubnetGroups(), "AWS::RDS::DBSubnetGroup", resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewDBClusters(), "AWS::RDS::DBCluster", resources.LiftProtections(), resources.AlsoList("AWS::DocDB::DBCluster", "AWS::Neptune::DBCluster")),
		resources.DriverBacked(resources.NewRdsProxy(), "AWS::RDS::DBProxy"),
		resources.DriverBacked(resources.NewRdsSnapshot(), "AWS::RDS::DBSnapshot", resources.IdentifyByProperty("DBSnapshotIdentifier"), resources.NameFromProperty("DBSnapshotIdentifier"), resources.SkipUndeletable(), resources.OnlyWhen("Status", "available", "failed")),
		resources.DriverBacked(resources.NewRdsClusterSnapshot(), "AWS::RDS::ClusterSnapshot", resources.IdentifyByProperty("DBClusterSnapshotIdentifier"), resources.NameFromProperty("DBClusterSnapshotIdentifier"), resources.OnlyWhen("Status", "available", "failed"), resources.SkipWhen("SnapshotType", "automated", "awsbackup")),
		resources.DriverBacked(resources.NewRdsParameterGroup(), "AWS::RDS::DBParameterGroup", resources.SkipUndeletable(), resources.AlsoList("AWS::Neptune::DBParameterGroup")),
		resources.DriverBacked(resources.NewRedshiftClusters(), "AWS::Redshift::Cluster"),
		resources.DriverBacked(resources.NewRedshiftSnapshotCopyGrants(), "AWS::Redshift::SnapshotCopyGrant", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewResourceShares(), "AWS::RAM::ResourceShare"),
		resources.DriverBacked(resources.NewS3AccessPoints(), "AWS::S3::AccessPoint"),
		resources.DriverBacked(resources.NewS3ObjectLambdaAccessPoints(), "AWS::S3ObjectLambda::AccessPoint"),
		resources.DriverBacked(resources.NewSageMakerNotebookInstances(), "AWS::SageMaker::NotebookInstance", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewSageMakerStudio(), "AWS::SageMaker::Domain", resources.AlsoDeleteAllOf("AWS::SageMaker::MlflowTrackingServer"), resources.AlsoDelete("AWS::SageMaker::App"), resources.AlsoDelete("AWS::SageMaker::Space"), resources.AlsoDelete("AWS::SageMaker::UserProfile"), resources.ThenDelete("AWS::EFS::MountTarget", "FileSystemId", "HomeEfsFileSystemId"), resources.ThenDelete("AWS::EFS::FileSystem", "FileSystemId", "HomeEfsFileSystemId")),
		resources.DriverBacked(resources.NewSageMakerEndpoint(), "AWS::SageMaker::Endpoint", resources.IdentifyByName(), resources.AlsoDelete("AWS::SageMaker::InferenceComponent")),
		resources.DriverBacked(resources.NewSageMakerEndpointConfig(), "AWS::SageMaker::EndpointConfig", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewSecretsManagerSecrets(), "AWS::SecretsManager::Secret", resources.TimeFromProperty("LastAccessedDate")),
		resources.DriverBacked(resources.NewSSMParameter(), "AWS::SSM::Parameter", resources.TimeFromProperty("LastModifiedDate")),
		resources.DriverBacked(resources.NewSecurityHub(), "AWS::SecurityHub::Hub", resources.NoName()),
		resources.DriverBacked(resources.NewSesConfigurationSet(), "AWS::SES::ConfigurationSet"),
		resources.DriverBacked(resources.NewSesEmailTemplates(), "AWS::SES::Template"),
		resources.DriverBacked(resources.NewSesIdentities(), "AWS::SES::EmailIdentity"),
		resources.DriverBacked(resources.NewSesReceiptRule(), "AWS::SES::ReceiptRuleSet", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewSesReceiptFilter(), "AWS::SES::ReceiptFilter"),
		resources.DriverBacked(resources.NewSnapshots(), "AWS::EC2::Snapshot", resources.NoName(), resources.IdentifyByProperty("SnapshotId"), resources.OnlyWhen("State", "completed", "error"), resources.SkipWhenTagKey("aws:backup:source-resource"), resources.SkipUndeletable(), resources.AlsoDeleteMatching("AWS::EC2::Image", "BlockDeviceMappings.Ebs.SnapshotId", "SnapshotId")),
		resources.DriverBacked(resources.NewSNSTopic(), "AWS::SNS::Topic", resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewSqsQueue(), "AWS::SQS::Queue", resources.NameFromProperty("QueueUrl")),
		resources.DriverBacked(resources.NewEC2IPAM(), "AWS::EC2::IPAM", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::IPAMAllocation"), resources.AlsoDelete("AWS::EC2::IPAMPool"), resources.DeepestFirst("AWS::EC2::IPAMPool", "PoolDepth"), resources.AlsoDelete("AWS::EC2::IPAMScope")),
		resources.DriverBacked(resources.NewEC2IPAMScope(), "AWS::EC2::IPAMScope", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewEC2IPAMResourceDiscovery(), "AWS::EC2::IPAMResourceDiscovery", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewEC2IPAMPool(), "AWS::EC2::IPAMPool", resources.NameFromTag("Name"), resources.OnlyWhen("State", "create-complete"), resources.FirstSeenAge()),
		resources.NewEC2IPAMByoasn(),
		resources.DriverBacked(resources.NewEC2IPAMCustomAllocation(), "AWS::EC2::IPAMAllocation", resources.NoName(), resources.IdentifyByProperty("IpamPoolAllocationId")),
		resources.DriverBacked(resources.NewNetworkFirewalls(), "AWS::NetworkFirewall::Firewall", resources.IdentifyByName(), resources.NameFromTagOrName("Name"), resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewNetworkFirewallPolicy(), "AWS::NetworkFirewall::FirewallPolicy", resources.IdentifyByName(), resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.SkipWhenReferencedBy("AWS::NetworkFirewall::Firewall")),
		resources.DriverBacked(resources.NewNetworkFirewallRuleGroup(), "AWS::NetworkFirewall::RuleGroup", resources.NameFromTagOrName("Name"), resources.FirstSeenAge(), resources.SkipWhenReferencedBy("AWS::NetworkFirewall::FirewallPolicy")),
		resources.DriverBacked(resources.NewNetworkFirewallTLSConfig(), "AWS::NetworkFirewall::TLSInspectionConfiguration", resources.IdentifyByName(), resources.NameFromTagOrName("Name"), resources.FirstSeenAge()),
		resources.NewNetworkFirewallResourcePolicy(),
		resources.DriverBacked(resources.NewVPCLatticeServiceNetwork(), "AWS::VpcLattice::ServiceNetwork", resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkServiceAssociation"), resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkVpcAssociation"), resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkResourceAssociation")),
		resources.DriverBacked(resources.NewVPCLatticeService(), "AWS::VpcLattice::Service", resources.AlsoDelete("AWS::VpcLattice::ServiceNetworkServiceAssociation")),
		resources.DriverBacked(resources.NewVPCLatticeTargetGroup(), "AWS::VpcLattice::TargetGroup"),
		// Note: VPC deletion order per AWS docs (https://docs.aws.amazon.com/vpc/latest/userguide/delete-vpc.html):
		// 1. Route Tables (custom route tables must be disassociated and deleted before subnets/VPC)
		resources.DriverBacked(resources.NewRouteTable(), "AWS::EC2::RouteTable", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::SubnetRouteTableAssociation"), resources.DefaultsByVPC(func(c config.Config) bool { return c.RouteTable.DefaultOnly })),
		// 2. Network Interfaces (ENIs must be deleted before security groups and subnets)
		resources.DriverBacked(resources.NewNetworkInterface(), "AWS::EC2::NetworkInterface", resources.NameFromTag("Name"), resources.OnlyWhen("InterfaceType", "interface"), resources.FirstSeenAge(), resources.DefaultsByVPCProperty(func(c config.Config) bool { return c.NetworkInterface.DefaultOnly }, "VpcId"), resources.AlsoDelete("AWS::EC2::EIP"), resources.AlsoDelete("AWS::EC2::Instance")),
		// 3. Security Groups (must be deleted before VPC, after ENIs that reference them)
		resources.NativeWhen(resources.NewSecurityGroup(), func(c config.Config) bool { return c.SecurityGroup.DefaultOnly }, "AWS::EC2::SecurityGroup", resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupIngress", "SourceSecurityGroupId"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupEgress", "DestinationSecurityGroupId"), resources.AlsoDelete("AWS::EC2::EIP"), resources.AlsoDelete("AWS::EC2::Instance")),
		// 4. Network ACLs (must be deleted before subnets)
		resources.DriverBacked(resources.NewNetworkACL(), "AWS::EC2::NetworkAcl", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.FirstSeenAge(), resources.AlsoDelete("AWS::EC2::SubnetNetworkAclAssociation")),
		// 5. Subnets (after ENIs, security groups, network ACLs)
		resources.DriverBacked(resources.NewEC2Subnet(), "AWS::EC2::Subnet", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.EC2Subnet.DefaultOnly }, "DefaultForAz", true)),
		// 6. Internet Gateways (detach and delete before VPC)
		resources.DriverBacked(resources.NewInternetGateway(), "AWS::EC2::InternetGateway", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.InternetGateway.DefaultOnly }, "AttachedToDefaultVpc", false), resources.AlsoDelete("AWS::EC2::VPCGatewayAttachment")),
		// 7. VPCs (must be deleted last after all VPC-dependent resources)
		resources.DriverBacked(resources.NewEC2VPC(), "AWS::EC2::VPC", resources.NameFromTag("Name"), resources.FirstSeenAge(), resources.DefaultsBy(func(c config.Config) bool { return c.VPC.DefaultOnly }, "IsDefault", true), resources.AlsoDelete("AWS::EC2::VPCPeeringConnection"), resources.AlsoDeleteMatching("AWS::EC2::VPCPeeringConnection", "PeerVpcId", "VpcId"), resources.AlsoDelete("AWS::EC2::SubnetRouteTableAssociation"), resources.AlsoDelete("AWS::EC2::RouteTable"), resources.AlsoDelete("AWS::EC2::NetworkInterface"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupIngress", "SourceSecurityGroupId"), resources.AlsoDeleteNamedBy("AWS::EC2::SecurityGroupEgress", "DestinationSecurityGroupId"), resources.AlsoDelete("AWS::EC2::SecurityGroup"), resources.AlsoDelete("AWS::EC2::Subnet"), resources.AlsoDelete("AWS::EC2::VPCGatewayAttachment"), resources.AlsoDelete("AWS::EC2::InternetGateway"), resources.AlsoDelete("AWS::EC2::VPNGateway")),
		// 8. DHCP Options (can be deleted after VPC since they're just disassociated)
		resources.DriverBacked(resources.NewEC2DhcpOptions(), "AWS::EC2::DHCPOptions", resources.SkipWhenNamedBy("AWS::EC2::VPC", "DhcpOptionsId", "IsDefault", "true"), resources.AlsoDelete("AWS::EC2::VPCDHCPOptionsAssociation")),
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

// nativeDriverTypes are the driver types that cloud-nuke's own code, not the driver, lists and
// deletes for one of the types above, which no generic resource type takes as well. It is empty
// while every such type lists and deletes through the driver.
var nativeDriverTypes = map[string]bool{}

// listedUnder are the driver types whose resources one of the types above, or a generic type, already
// lists under the other driver type each names, so no generic resource type takes them again.
var listedUnder = map[string]string{
	// RDS, DocumentDB and Neptune share their DB subnet groups and event subscriptions, which the driver
	// lists under each service's type.
	"AWS::DocDB::DBSubnetGroup":       "AWS::RDS::DBSubnetGroup",
	"AWS::Neptune::DBSubnetGroup":     "AWS::RDS::DBSubnetGroup",
	"AWS::Neptune::EventSubscription": "AWS::RDS::EventSubscription",
	// A Lambda layer is its versions, which lambda-layer lists, and goes with the last of them.
	"AWS::Lambda::Layer": "AWS::Lambda::LayerVersion",
	// A Macie member account belongs to the region's Macie session, which macie-member lists, and its
	// delete takes every member first.
	"AWS::Macie::Member": "AWS::Macie::Session",
}

// genericResources returns a generic resource type for each generic driver type in the global
// scope, when global is set, or in regions.
func genericResources(global bool) []resources.AwsResource {
	types, err := genericTypes()
	if err != nil {
		// genericTypes logged it, and GetAllResources fails the run on it.
		return nil
	}
	var out []resources.AwsResource
	for _, t := range types {
		if t.Global() == global {
			out = append(out, resources.NewGeneric(t))
		}
	}
	return out
}

// genericTypes are the AWS driver's types that get a resource type of their own: each it lists and
// deletes, whose resources carry tags, that none of cloud-nuke's own types covers. It is none
// without a driver, and the driver is asked once a run.
var genericTypes = sync.OnceValues(func() ([]clouddriver.Type, error) {
	if clouddriver.Path("aws") == "" {
		return nil, nil
	}
	types, err := driverTypes()
	if err != nil {
		logging.Warnf("Leaving out the cloud driver's generic resource types: %v", err)
		return nil, err
	}
	return generic(types), nil
})

// generic picks, of the driver's types, the ones that get a resource type of their own: none whose
// resources one of the types above lists as its own, by its driver type, AlsoList or cloud-nuke's own
// code, nor one listedUnder names. A type that one of them only deletes along with its own keeps its
// generic type, so one of its resources left on its own is still deleted.
func generic(types []clouddriver.Type) []clouddriver.Type {
	own := append(globalResources(), regionalResources()...)
	covered := maps.Clone(nativeDriverTypes)
	for t := range listedUnder {
		covered[t] = true
	}
	names := map[string]bool{}
	for _, r := range own {
		names[r.ResourceName()] = true
		if d, ok := r.(interface{ DriverTypes() []string }); ok {
			for _, t := range d.DriverTypes() {
				covered[t] = true
			}
		}
	}
	taken := func(name, key string) bool { return names[name] || config.IsField(key) }
	return clouddriver.Generic(types, covered, taken)
}

// driverDiscoveryTimeout is how long a run waits for the driver to start and describe its types, so
// a driver that never answers fails the run rather than hang it.
const driverDiscoveryTimeout = 2 * time.Minute

// driverTypes asks the AWS driver for its types, with the credentials the global region's session has.
func driverTypes() ([]clouddriver.Type, error) {
	cfg, err := NewSession(GlobalRegion)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), driverDiscoveryTimeout)
	defer cancel()
	return resources.DriverTypes(ctx, cfg)
}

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
