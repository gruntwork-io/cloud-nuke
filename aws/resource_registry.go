package aws

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gruntwork-io/cloud-nuke/aws/resources"
)

// GetAllRegisteredResources - returns a list of all registered resources without initialization.
// This is useful for listing all resources without initializing them.
func GetAllRegisteredResources() []*resources.AwsResource {
	registeredResources := getRegisteredGlobalResources()
	registeredResources = append(registeredResources, getRegisteredRegionalResources()...)

	return toAwsResourcesPointer(registeredResources)
}

// GetAndInitRegisteredResources - returns a list of all registered resources with initialization.
func GetAndInitRegisteredResources(session aws.Config, region string) []*resources.AwsResource {
	var registeredResources []resources.AwsResource
	if region == GlobalRegion {
		registeredResources = getRegisteredGlobalResources()
	} else {
		registeredResources = getRegisteredRegionalResources()
	}

	return initRegisteredResources(toAwsResourcesPointer(registeredResources), session, region)
}

// GetRegisteredGlobalResources - returns a list of registered global resources.
// Note: The order is important for IAM resources due to dependencies:
// 1. Users (removes itself from groups, detaches its policies)
// 2. Groups (removes remaining users, detaches its policies)
// 3. Roles (deletes instance profiles, detaches policies)
// 4. Service Linked Roles (special AWS-managed roles)
// 5. Instance Profiles (any remaining standalone profiles)
// 6. Policies (now fully detached from all entities)
func getRegisteredGlobalResources() []resources.AwsResource {
	return []resources.AwsResource{
		resources.NewCloudfrontDistributions(),
		resources.DriverBacked(resources.NewDBGlobalClusters(), "AWS::RDS::GlobalCluster", resources.Global()),
		// IAM deletion order: Users -> Groups -> Roles -> ServiceLinkedRoles -> InstanceProfiles -> Policies
		resources.NewIAMUsers(),
		resources.NewIAMGroups(),
		resources.DriverBacked(resources.NewIAMRoles(), "AWS::IAM::Role", resources.Global(), resources.SkipUndeletable(), resources.SkipWhenMatches("RoleName", "OrganizationAccountAccessRole|^AWSServiceRoleFor"), resources.SkipWhenMatches("Arn", "aws-reserved"), resources.AlsoDelete("AWS::IAM::InstanceProfile")),
		resources.NewIAMServiceLinkedRoles(),
		resources.NewIAMInstanceProfiles(),
		resources.NewIAMPolicies(),
		resources.DriverBacked(resources.NewOIDCProviders(), "AWS::IAM::OIDCProvider", resources.Global(), resources.NameFromProperty("Url")),
		resources.NewRoute53HostedZone(),
		resources.DriverBacked(resources.NewRoute53CidrCollections(), "AWS::Route53::CidrCollection", resources.Global()),
		resources.NewRoute53TrafficPolicies(),
		resources.NewS3MultiRegionAccessPoints(),
		resources.DriverBacked(resources.NewS3Buckets(), "AWS::S3::Bucket", resources.Global()),
	}
}

func getRegisteredRegionalResources() []resources.AwsResource {
	// Note: The order is important because it determines the order of nuking resources. Some resources need to
	// be deleted before others (Dependencies between resources exist). For example, we want to delete all EC2
	// instances before deleting the VPC.
	return []resources.AwsResource{
		resources.DriverBacked(resources.NewAccessAnalyzer(), "AWS::AccessAnalyzer::Analyzer", resources.IdentifyByName()),
		resources.NewACM(),
		resources.NewACMPCA(),
		resources.NewAMIs(),
		resources.NewApiGateway(),
		resources.DriverBacked(resources.NewApiGatewayV2(), "AWS::ApiGatewayV2::Api", resources.AlsoDelete("AWS::ApiGatewayV2::ApiMapping")),
		resources.DriverBacked(resources.NewASGroups(), "AWS::AutoScaling::AutoScalingGroup"),
		resources.NewAppRunnerService(),
		resources.DriverBacked(resources.NewBackupPlan(), "AWS::Backup::BackupPlan", resources.NameFromProperty("BackupPlan.BackupPlanName"), resources.AlsoDelete("AWS::Backup::BackupSelection")),
		resources.NewBackupVault(),
		resources.DriverBacked(resources.NewManagedPrometheus(), "AWS::APS::Workspace", resources.IdentifyByProperty("WorkspaceId"), resources.NameFromProperty("Alias")),
		resources.DriverBacked(resources.NewGrafana(), "AWS::Grafana::Workspace", resources.OnlyWhen("Status", "ACTIVE")),
		resources.NewEventBridgeSchedule(),
		resources.DriverBacked(resources.NewEventBridgeScheduleGroup(), "AWS::Scheduler::ScheduleGroup", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewEventBridgeArchive(), "AWS::Events::Archive"),
		resources.NewEventBridgeRule(),
		resources.DriverBacked(resources.NewEventBridge(), "AWS::Events::EventBus", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewCloudtrailTrail(), "AWS::CloudTrail::Trail", resources.IdentifyByProperty("Arn"), resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewCloudFormationStacks(), "AWS::CloudFormation::Stack", resources.IdentifyByName()),
		resources.NewCloudWatchAlarms(),
		resources.NewCloudWatchDashboards(),
		resources.DriverBacked(resources.NewCloudWatchLogGroups(), "AWS::Logs::LogGroup"),
		resources.DriverBacked(resources.NewCloudMapServices(), "AWS::ServiceDiscovery::Service", resources.AlsoDelete("AWS::ServiceDiscovery::Instance")),
		resources.NewCloudMapNamespaces(),
		resources.DriverBacked(resources.NewCodeDeployApplications(), "AWS::CodeDeploy::Application"),
		resources.DriverBacked(resources.NewConfigServiceRecorders(), "AWS::Config::ConfigurationRecorder", resources.SkipUndeletable()),
		resources.NewConfigServiceRules(),
		resources.DriverBacked(resources.NewDataPipeline(), "AWS::DataPipeline::Pipeline"),
		resources.DriverBacked(resources.NewDataSyncTask(), "AWS::DataSync::Task"),
		resources.NewDataSyncLocation(),
		resources.NewDynamoDB(),
		resources.NewEBSVolumes(),
		resources.NewEBApplications(),
		resources.DriverBacked(resources.NewEC2Instances(), "AWS::EC2::Instance", resources.NameFromTag("Name"), resources.SkipUndeletable(), resources.OnlyWhen("State.Name", "running", "pending", "stopped", "stopping"), resources.AlsoDelete("AWS::EC2::EIP")),
		resources.NewEC2DedicatedHosts(),
		resources.DriverBacked(resources.NewEC2KeyPairs(), "AWS::EC2::KeyPair", resources.IdentifyByProperty("KeyPairId")),
		resources.DriverBacked(resources.NewEC2PlacementGroups(), "AWS::EC2::PlacementGroup", resources.FirstSeenAge()),
		resources.NewTransitGateways(),
		resources.NewTransitGatewaysRouteTables(),
		// Note: nuking transitgateway vpc attachement before nuking the vpc since vpc could be associated with it.
		resources.DriverBacked(resources.NewTransitGatewayPeeringAttachment(), "AWS::EC2::TransitGatewayPeeringAttachment"),
		resources.NewTransitGatewaysVpcAttachment(),
		resources.NewVPCPeeringConnection(),
		resources.NewEC2Endpoints(),
		resources.NewECR(),
		resources.NewECSClusters(),
		resources.NewECSServices(),
		resources.DriverBacked(resources.NewEgressOnlyInternetGateway(), "AWS::EC2::EgressOnlyInternetGateway", resources.NameFromTag("Name")),
		resources.NewElasticFileSystem(),
		resources.DriverBacked(resources.NewEIPAddresses(), "AWS::EC2::EIP", resources.IdentifyByProperty("AllocationId"), resources.NameFromTag("Name"), resources.FirstSeenAge()),
		resources.NewEKSClusters(),
		resources.DriverBacked(resources.NewElasticCacheServerless(), "AWS::ElastiCache::ServerlessCache", resources.OnlyWhen("Status", "available")),
		resources.NewElasticaches(),
		resources.DriverBacked(resources.NewElasticacheParameterGroups(), "AWS::ElastiCache::ParameterGroup", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewElasticacheSubnetGroups(), "AWS::ElastiCache::SubnetGroup", resources.SkipUndeletable(), resources.SkipWhenMatches("CacheSubnetGroupName", "^default$")),
		resources.DriverBacked(resources.NewLoadBalancers(), "AWS::ElasticLoadBalancing::LoadBalancer"),
		resources.DriverBacked(resources.NewLoadBalancersV2(), "AWS::ElasticLoadBalancingV2::LoadBalancer"),
		resources.NewGuardDuty(),
		resources.DriverBacked(resources.NewKinesisFirehose(), "AWS::KinesisFirehose::DeliveryStream"),
		resources.NewKinesisStreams(),
		resources.NewKmsCustomerKeys(),
		resources.NewLambdaFunctions(),
		resources.NewLambdaLayers(),
		resources.DriverBacked(resources.NewLaunchConfigs(), "AWS::AutoScaling::LaunchConfiguration"),
		resources.NewLaunchTemplates(),
		resources.NewMacieMember(),
		resources.NewMSKCluster(),
		resources.NewMQBroker(),
		resources.NewNatGateways(),
		resources.NewOpenSearchDomains(),
		resources.NewDBGlobalClusterMemberships(),
		resources.NewDBInstances(),
		resources.DriverBacked(resources.NewDBSubnetGroups(), "AWS::RDS::DBSubnetGroup", resources.FirstSeenAge()),
		resources.NewDBClusters(),
		resources.DriverBacked(resources.NewRdsProxy(), "AWS::RDS::DBProxy"),
		resources.NewRdsSnapshot(),
		resources.NewRdsClusterSnapshot(),
		resources.DriverBacked(resources.NewRdsParameterGroup(), "AWS::RDS::DBParameterGroup", resources.SkipUndeletable()),
		resources.DriverBacked(resources.NewRedshiftClusters(), "AWS::Redshift::Cluster"),
		resources.DriverBacked(resources.NewRedshiftSnapshotCopyGrants(), "AWS::Redshift::SnapshotCopyGrant", resources.IdentifyByName()),
		resources.DriverBacked(resources.NewResourceShares(), "AWS::RAM::ResourceShare"),
		resources.DriverBacked(resources.NewS3AccessPoints(), "AWS::S3::AccessPoint"),
		resources.NewS3ObjectLambdaAccessPoints(),
		resources.NewSageMakerNotebookInstances(),
		resources.NewSageMakerStudio(),
		resources.NewSageMakerEndpoint(),
		resources.DriverBacked(resources.NewSageMakerEndpointConfig(), "AWS::SageMaker::EndpointConfig", resources.IdentifyByName()),
		resources.NewSecretsManagerSecrets(),
		resources.NewSSMParameter(),
		resources.NewSecurityHub(),
		resources.DriverBacked(resources.NewSesConfigurationSet(), "AWS::SES::ConfigurationSet"),
		resources.DriverBacked(resources.NewSesEmailTemplates(), "AWS::SES::Template"),
		resources.DriverBacked(resources.NewSesIdentities(), "AWS::SES::EmailIdentity"),
		resources.NewSesReceiptRule(),
		resources.DriverBacked(resources.NewSesReceiptFilter(), "AWS::SES::ReceiptFilter"),
		resources.NewSnapshots(),
		resources.DriverBacked(resources.NewSNSTopic(), "AWS::SNS::Topic", resources.FirstSeenAge()),
		resources.DriverBacked(resources.NewSqsQueue(), "AWS::SQS::Queue", resources.NameFromProperty("QueueUrl")),
		resources.NewEC2IPAM(),
		resources.NewEC2IPAMScope(),
		resources.NewEC2IPAMResourceDiscovery(),
		resources.NewEC2IPAMPool(),
		resources.NewEC2IPAMByoasn(),
		resources.NewEC2IPAMCustomAllocation(),
		resources.NewNetworkFirewalls(),
		resources.NewNetworkFirewallPolicy(),
		resources.DriverBacked(resources.NewNetworkFirewallRuleGroup(), "AWS::NetworkFirewall::RuleGroup", resources.NameFromTagOrName("Name"), resources.FirstSeenAge(), resources.SkipWhenReferencedBy("AWS::NetworkFirewall::FirewallPolicy")),
		resources.DriverBacked(resources.NewNetworkFirewallTLSConfig(), "AWS::NetworkFirewall::TLSInspectionConfiguration", resources.IdentifyByName(), resources.NameFromTagOrName("Name"), resources.FirstSeenAge()),
		resources.NewNetworkFirewallResourcePolicy(),
		resources.NewVPCLatticeServiceNetwork(),
		resources.NewVPCLatticeService(),
		resources.DriverBacked(resources.NewVPCLatticeTargetGroup(), "AWS::VpcLattice::TargetGroup"),
		// Note: VPC deletion order per AWS docs (https://docs.aws.amazon.com/vpc/latest/userguide/delete-vpc.html):
		// 1. Route Tables (custom route tables must be disassociated and deleted before subnets/VPC)
		resources.NewRouteTable(),
		// 2. Network Interfaces (ENIs must be deleted before security groups and subnets)
		resources.NewNetworkInterface(),
		// 3. Security Groups (must be deleted before VPC, after ENIs that reference them)
		resources.NewSecurityGroup(),
		// 4. Network ACLs (must be deleted before subnets)
		resources.NewNetworkACL(),
		// 5. Subnets (after ENIs, security groups, network ACLs)
		resources.NewEC2Subnet(),
		// 6. Internet Gateways (detach and delete before VPC)
		resources.NewInternetGateway(),
		// 7. VPCs (must be deleted last after all VPC-dependent resources)
		resources.NewEC2VPC(),
		// 8. DHCP Options (can be deleted after VPC since they're just disassociated)
		resources.NewEC2DhcpOptions(),
	}
}

func toAwsResourcesPointer(res []resources.AwsResource) []*resources.AwsResource {
	var awsResourcePointers []*resources.AwsResource
	for i := range res {
		awsResourcePointers = append(awsResourcePointers, &res[i])
	}

	return awsResourcePointers
}

func initRegisteredResources(res []*resources.AwsResource, session aws.Config, region string) []*resources.AwsResource {
	for _, r := range res {
		(*r).Init(session)
	}

	return res
}
