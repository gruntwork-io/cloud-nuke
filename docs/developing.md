# Developing cloud-nuke

## Running Locally

```bash
go run main.go
```

## Running Tests

> **WARNING:** Many tests run against a real AWS account and create/destroy actual resources. DO NOT hit `CTRL+C` while tests are running — this prevents proper cleanup. We are not responsible for any charges you may incur.

Configure your [AWS credentials](https://docs.aws.amazon.com/cli/latest/userguide/cli-chap-getting-started.html) before running tests.

```bash
# Run all tests
go test -v ./...

# Run tests in a specific package
cd aws
go test -v

# Run a specific test
cd aws
go test -v -run TestListAMIs

# Run a specific test in aws/resources
cd aws/resources
go test -v -run TestLambdaFunction_GetAll

# Opt-in to expensive tests via env vars
TEST_ACMPCA_EXPENSIVE_ENABLE=1 go test -v ./...
```

## Running Types Through a Cloud Driver

A cloud driver is a separate program that lists and deletes one cloud's resources. Its protocol is JSON-RPC over standard input and output. When `CLOUD_NUKE_DRIVER_AWS` names an AWS driver binary, the AWS types that [`aws/resource_registry.go`](../aws/resource_registry.go) registers with `moved`, which wraps each in `resources.DriverBacked`, list and delete through it. Only those types use the driver. Unset, every type runs cloud-nuke's own code. No driver is released yet, so this is for development only.

```bash
CLOUD_NUKE_DRIVER_AWS=/path/to/cloud-driver-aws go run main.go inspect-aws --region us-east-1 --resource-type rds-parameter-group
```

A driver-backed type keeps its name, its config section and the identifiers its report shows, and the config's filters run on the name, creation time and tags the driver reports. A type moves to the driver only when the driver lists and deletes it as cloud-nuke's own code does, and its options cover where the two name or skip resources differently. [Adding or Moving a Type](#adding-or-moving-a-type) lists every option. A registered type still keeps cloud-nuke's own code in a run whose driver does not report its driver type, or a type its `AlsoList` names, as one it both lists and deletes, since some of its resources could then not be found or deleted, or a type it reads to judge what AWS would refuse, as `eip` reads Elastic IP associations, as one it both lists and gets. It keeps it too when its own code filters on tags and the driver reports no tags for a type it lists, since through the driver no tag, `cloud-nuke-excluded` among them, could keep one of its resources. A debug line says which. These checks cover a type registered with `nativeWhen` too. `tagsOf` in the registry names the types whose code filters on no tags of their own, which move all the same.

A command starts the driver with only what it needs: reading, and updating to stamp a first-seen tag, for `inspect-aws`, `inspect-gcp` and a run with `--dry-run`, which may only read under `--exclude-first-seen`; and deleting and turning off protections too only for a run that deletes. The command stops the driver before it exits.

A failure keeps the error code AWS gave the driver, so it warns or fails as it does through cloud-nuke's own code: a `DependencyViolation` or a service control policy's deny warns, and a `DeleteConflict` or `TrafficPolicyInUse` fails. A dependency the driver reports with no code warns, and a throttled call pauses the run. Some results still differ:

- A type whose tags cloud-nuke's own code never reads, such as an SES configuration set, honors its tags, including `cloud-nuke-excluded`.
- A CloudFormation stack's delete waits until the stack is gone and fails if its delete fails.
- A delete that something still depends on, such as a security group an interface outside the run uses, may take about 15 minutes to warn, while Cloud Control retries it, where cloud-nuke's own code warns at once.
- A resource already gone counts as deleted rather than a warning.
- A `--dry-run` shows what the driver says it can delete, rather than the result of AWS's dry-run permission check, which some types' own code runs before it lists a resource as deletable.
- A region the driver cannot read fails the type rather than skipping the resources it cannot read.
- A resource whose first-seen tag the driver cannot stamp, or whose tag does not parse, is left out with a warning, where cloud-nuke's own code fails the type's list.
- A CloudWatch composite alarm that another composite alarm watches fails its delete until the other is gone, where cloud-nuke's own code first clears its rule.
- A private CA is deleted with AWS's default restore window of 30 days, where cloud-nuke's own code asks for 7.
- A resource the driver lists but cannot read, such as one whose policy denies the credentials, is left out with a warning, where cloud-nuke's own code fails the type's whole list.
- A config recorder that only Control Tower or another AWS service may delete is left out, where cloud-nuke's own code lists it and its delete warns.
- An ElastiCache parameter group still in use warns, as an RDS one does, where cloud-nuke's own code fails its delete.
- A region where Cloud Control does not offer the type is skipped with a warning, where cloud-nuke's own code may still find its resources there.
- An EventBridge archive is listed and deleted. cloud-nuke's own code skips every archive, since AWS refuses to read an archive's tags.
- A delete carries the uid and creation time its list read, so a resource replaced by another of the same name since the list is left alone and its delete fails.
- A delete call may run as long as cloud-nuke's own code waits for the type's resources to go, and at least 5 minutes, as for EKS clusters and CloudFront distributions. A type it never waits for, or whose delete first empties it, such as an S3 bucket, an ECR repository or a Backup vault, has no limit. A call with a limit holds no more resources than the driver deletes at once, so none of them waits behind another of its call; every region's and type's calls share the driver, though, so one may still wait for it, and the limit counts that wait. A delete still running then warns or fails as cloud-nuke's own wait does when it runs out: it warns where an AWS SDK waiter runs out, as for EC2 instances and RDS databases, and fails where cloud-nuke's own polling gives up, as for global databases, NAT gateways and OpenSearch domains. Either way a later round sends it again. A delete the limit ended before the driver began it, as when other regions' deletes keep the driver busy, fails, and a later round sends it again.
- A resource that another resource being deleted references is not sent while that one is not deleted, since AWS would refuse it. It fails the run unless a later round deletes it, where cloud-nuke's own code tries its delete and AWS's `DependencyViolation` warns.
- An Amazon Managed Service for Prometheus workspace is listed whatever its status, where cloud-nuke's own code lists only active ones.
- A Route 53 hosted zone is reported by its zone ID, such as `Z0123456789`, where cloud-nuke's own code reports `/hostedzone/Z0123456789|example.com.`.
- A Route 53 traffic policy is deleted with all its versions in one run, where cloud-nuke's own code deletes its latest version each run.
- A Lambda layer version is reported by its ARN and aged by its own creation time, where cloud-nuke's own code reports `name:version` and ages every version by its layer's newest.
- AWS Support's service-linked role, which AWS lets no one delete, is left out, where cloud-nuke's own code lists it and its delete fails.
- A VPC's delete does not detach a network interface from an instance first, so one still attached fails the VPC's delete, where cloud-nuke's own code force-detaches it.
- An EventBridge rule another AWS service manages fails its delete, where cloud-nuke's own code deletes it with `Force`.
- A KMS key is scheduled for deletion with its own pending window, 30 days by default, where cloud-nuke's own code asks for 7.
- A resource aged by its first-seen tag that the config leaves out by name or tag gets no tag, where cloud-nuke's own code stamps it for every such type but `ecs-cluster` and `rds-subnet-group`, so a later run that takes it ages it from that run.
- CloudWatch dashboards are listed once, in `global`, since a dashboard belongs to no region, where cloud-nuke's own code lists them in each region. A run whose `--region` leaves out `global` leaves them alone.
- A key pair's delete also deletes the Systems Manager parameter `/ec2/keypair/<KeyPairId>` that holds its private key, which AWS made with it, where cloud-nuke's own code leaves the parameter. A key pair with such a parameter is left out unless the run deletes the parameter too: the run selects `ssm-parameter`, and the parameter passes every rule of the `SSMParameter` section, dated by when it last changed. One whose parameter the driver cannot read is left out with a warning.
- AWS Config rules, transit gateways, MSK clusters and Amazon MQ brokers are listed whatever their state, which the driver does not report for them, where cloud-nuke's own code leaves out a rule that is not `ACTIVE`, a gateway being deleted or deleted, a cluster being created, being deleted or in maintenance, and a broker being created or deleted or whose creation failed.
- A route table associated with an internet or virtual private gateway fails its delete, and so does its VPC's, since the driver cannot list such an association, where cloud-nuke's own code first removes it.
- In the organization's delegated Security Hub administrator account, a hub's delete warns before it changes anything, where cloud-nuke's own code first tries to remove the hub's member accounts and AWS then refuses to disable Security Hub.
- An organization trail, and an AWS Control Tower trail, whose name starts with `aws-controltower-`, are left out, where cloud-nuke's own code lists them and tries their delete, which AWS allows for an organization trail only in the organization's management account or its CloudTrail delegated administrator.
- The default DB subnet group, and an Auto Scaling group whose `DeletionProtection` is `prevent-force-deletion`, are left out, where cloud-nuke's own code lists them and AWS refuses their delete.
- `ipam-custom-allocation` applies the config's rules, such as a time filter, where cloud-nuke's own code lists every custom allocation whatever the config says.
- An IPAM pool with provisioned CIDRs is deleted, where cloud-nuke's own code's delete fails until they are deprovisioned.
- A VPC's delete warns of each rejected, failed or expired peering connection with it, which AWS keeps for a while and lets no one delete, where cloud-nuke's own code passes over them.
- An OpenSearch domain still being created is listed, since the driver reports no state for a domain, where cloud-nuke's own code lists only domains whose creation has finished.
- An Elastic IP that `ec2`, `network-interface` or `security-group` would release before an instance goes is left when the run keeps it as `eip`: the run does not select `eip`, or the `ElasticIP` section's rules leave it out, its `cloud-nuke-excluded` tag among them. cloud-nuke's own code releases every address of the instance whatever the filters say. The instance goes all the same, as it does through cloud-nuke's own code when a release fails.
- `ec2`'s time filters read an instance's `LaunchTime`, which the AWS driver reports from release v0.1.0-alpha.12. With an older driver, a time filter leaves every instance alone, and the run says so once.

`CLOUD_NUKE_DRIVER_GCP` does the same for the GCP types registered with `resources.DriverBacked` in [`gcp/resource_registry.go`](../gcp/resource_registry.go). Unless a [GCP option](#adding-or-moving-a-type) says otherwise, such a type reports each resource by its relative name, such as `projects/p/locations/us-central1/services/api`, the config's filters match the short name, creation time and labels the driver reports, and `--region` keeps a resource in a zone of a region it names, and one in a region or a multi-region, such as `us`, only when it names that location. A resource the driver says cannot be deleted is left out. Some results differ from cloud-nuke's own code:

- A location the driver cannot read is warned of and the others are listed, and the type fails only when the driver can read none of the locations `--region` keeps. cloud-nuke's own code does this only for Cloud Run services and Artifact Registry repositories, and fails the other types.
- A location the driver cannot list the type in, such as one an organization policy forbids the project, or one where the type's API is off while another location was read, is warned of, and any resources there are left alone. A location where Google does not offer the type is not. cloud-nuke's own code lists every location in one call and never says which it missed.
- With the Compute Engine API off, the driver cannot learn the project's regions and zones. `compute-instance` then fails as cloud-nuke's own code does when its API is off: a run skips it, and one whose `--resource-type` names it reports the error, with or without `--region`. A type whose own API lists its locations is still listed in each of them.
- A Cloud Run service already being deleted is left out.
- A Compute Engine VM that a managed instance group owns is left out, where cloud-nuke's own code deletes it and the group makes it again.

### Adding or Moving a Type

Find the case that fits the type:

1. The driver lists and deletes it as cloud-nuke's own code does, given the options in the table below. Register a cloud-nuke resource with `moved(resource, driverType, options...)` in [`aws/resource_registry.go`](../aws/resource_registry.go). If its code filters on no tags of its own, add its driver type to `tagsOf` there. To move a type cloud-nuke already has, that line is the only change. A type new to cloud-nuke also needs its file in `aws/resources/`, which gives its name, batch size, config section, and the list and delete that run without a driver, and a field in `config.Config` in `config/config.go`, added to `allResourceTypes` too. Its place in the registry sets when it is deleted. When no option covers a rule, add one to `aws/resources/driver_backed.go`, with a test against the stand-in driver in `driver_backed_test.go`.
2. The driver cannot list the type yet, or its delete needs steps the driver lacks. Keep a plain `resources.NewXxx()` entry. When only some runs need cloud-nuke's own code, register it with `nativeWhen(resource, use, driverType, options...)`, which wraps it in `resources.NativeWhen` and runs cloud-nuke's own code when `use` returns true for the run's config, and the driver otherwise, as `security-group` does for `default_only` and `acm` for a time filter.

The options:

| Option | What it does | Example |
|---|---|---|
| `AlsoList(types...)` | Lists the resources of more driver types as resources of this one. | `cloudwatch-alarm` |
| `DefaultsBy(flag, path, skipNormally)` | When `flag` finds `default_only` set, keeps only resources whose property at `path` is true; with `skipNormally`, any other run leaves those out. | `vpc` |
| `DefaultsByVPC(flag, path...)` | When `flag` finds `default_only` set, keeps only resources that reference a default VPC, or, given `path`, that hold one's ID in the property at `path`, for a type whose VPC the driver does not count as a reference. | `nat-gateway`, `network-interface` |
| `TimeFromProperty(path)` | Dates a resource by the time at `path`, or by its creation time when it has none there. | `secrets-manager` |
| `IgnoreCreationTime(since)` | Has `TimeFromProperty` date a resource only by its property, so one with no time there has no age. A run with a time filter says once when the driver reports the property for none of the type's resources in a region, naming `since`, the first driver release that reports it. | `ec2` |
| `IdentifyByProperty(paths...)` | Reports a resource by these properties joined by `:`. The delete still uses the driver's ID. | `ec2-keypairs` |
| `NoName()` | Has `names_regex` match an empty name. | `ebs-snapshot` |
| `JoinedIdentity(sep, paths...)` | Reports a resource by these properties joined by `sep`, and has `names_regex` match the same. | `event-bridge-rule` |
| `SkipTypeWhenSet(type, path)` | Leaves out a resource of `type`, one `AlsoList` lists, whose property at `path` is set. | `elasticache` |
| `SkipWhenNamedBy(type, path, condPath, condValue)` | Leaves out a resource whose identifier a resource of `type` in the same region holds at `path`, when that resource's `condPath` is `condValue`. | `ec2-dhcp-option` |
| `NameFromTagOrName(key)` | Has `names_regex` match the tag `key`, or the name when the tag is missing. | `network-firewall` |
| `SkipWhenMatches(path, pattern)` | Leaves out a resource whose property at `path` matches `pattern`. | `iam-role` |
| `SkipWhenSet(path)` | Leaves out a resource whose property at `path` is set and not empty. | `acm` |
| `SkipWhenReferencedBy(type)` | Leaves out a resource that a resource of `type` in the same region references. | `network-firewall-policy` |
| `FirstSeenAge()` | Dates a resource the driver reports no creation time for by its `cloud-nuke-first-seen` tag, which the first run that sees it stamps through the driver. | `sns-topic` |
| `FirstSeenAgeFromNextRun()` | Dates as `FirstSeenAge` does, and leaves a resource out of the run that stamps it. | `ecs-cluster` |
| `FirstSeenAgeFromNextRunWhenTimed()` | Dates as `FirstSeenAge` does, and, when the config sets a time filter, leaves a resource out of the run that stamps it. | `opensearch-domain` |
| `FirstSeenAgeOnly()` | Dates as `FirstSeenAge` does, even a resource the driver reports a creation time for. | `ec2-endpoint` |
| `NameFromProperty(path, prefixes...)` | Has `names_regex` match the property at `path`, less the first of `prefixes` it starts with. | `sqs`, `oidc-provider` |
| `OnlyWhen(path, values...)` | Lists a resource only when its property at `path` is one of `values`. | `grafana` |
| `SkipWhen(path, values...)` | Leaves out a resource whose property at `path` is one of `values`. | `rds-cluster-snapshot` |
| `SkipWhenTagged(key, values...)` | Leaves out a resource whose tag `key` is one of `values`, or, with no `values`, that carries the tag `key` at all. | `ami`, `ebs-snapshot` |
| `SkipWhenCascadeKept(type, prefix, path, cascade, timePath)` | Leaves out a resource whose delete AWS cascades to the resource of `type` named `prefix` and its property at `path`, unless the run selects the cloud-nuke type `cascade` and that resource passes every rule of `cascade`'s config section, dated by its property at `timePath`. One whose cascade the driver could not read is left out with a warning. | `ec2-keypairs` |
| `TagsFromParent(type, path)` | Gives a resource the tags of the resource of `type` it names at `path`, by a reference or by that resource's identifier or name, under its own. One whose parent the driver did not list or could not read is left out. | `lambda-layer` |
| `AlsoDelete(type)` | First deletes, through the driver, each resource of `type` in the region that references one being deleted, or that references, or is named by, one of another such type it deletes. A failure there is logged and the delete goes on, and a delete that then fails names it. | `eks-cluster` |
| `AlsoDeleteNamedBy(type, properties...)` | Does what `AlsoDelete` does, but only for a resource that names one being deleted in one of `properties`, other than one that also names it otherwise, as a group's own rule whose source is the group. One that names a resource another `AlsoDelete` reaches goes only when what it belongs to goes too, as a rule of one of a VPC's groups. | `security-group`, `vpc` |
| `AlsoDeleteAs(type, as, opts...)` | Does what `AlsoDelete` does, but only for a resource of `type` the run would delete as the cloud-nuke type `as`, registered with `opts`: the run selects `as`, the resource passes every rule of `as`'s config section, on the name, time and tags `opts` read, and no refusal in `opts` fails it. Any other is left, and the delete goes on. | `ec2` |
| `DeepestFirst(type, path)` | Has `AlsoDelete` delete the resources of `type` by the number at `path`, the highest first, each in calls of its own. | `ipam` |
| `OneAtATime(type)` | Has `AlsoDelete` send at most one resource of `type` for each resource being deleted in a call, for a service that deletes one at a time per parent. | `eks-cluster` |
| `AlsoDeleteMatching(type, theirs, ours, spare...)` | First deletes, through the driver, each resource of `type` in the region whose property at `theirs` holds a value one being deleted holds at `ours`, unless a `spare` function finds it. Either path may pass through lists. A failure there is logged and the delete goes on, and a delete that then fails names it. | `ebs-snapshot` |
| `ThenDelete(type, theirs, ours)` | After the delete, deletes through the driver each resource of `type` in the region whose property at `theirs` holds a value a deleted resource held at `ours`, unless a resource of this type still holds it, or the driver could not read one. A failure there is logged. | `ami` |
| `AlsoUnset(property, ours, types...)` | First removes the top-level `property` from each resource of `types` in the region that holds there a value one being deleted holds at `ours`. A failure there is logged and the delete goes on, and a delete that then fails names it. | `iam-policy` |
| `AlsoDeleteAllOf(type)` | First deletes, through the driver, every resource of `type` in the region, for a type whose resources do not reference the one being deleted. A failure there is logged and the delete goes on, and a delete that then fails names it. | `sagemaker-studio` |
| `RefuseWhenSet(path, code)` | Fails the delete of a resource whose property at `path` still holds a value when the delete starts and reads it again, with AWS's error `code`, without sending it to the driver. | `rds-cluster` |
| `RefuseInUseAddress()` | Fails the release of an Elastic IP associated with an instance outside a default VPC, or with a network interface no instance holds, with `InvalidIPAddress.InUse`, without sending it to the driver, as AWS refuses cloud-nuke's own release. It reads the address, its instance, the region's VPCs and its `AWS::EC2::EIPAssociation`s again when the delete starts, and fails one it cannot judge. | `eip` |
| `RefuseWhileHeld(code, theirs, ours, types...)` | Fails the delete of a resource while a resource of `types`, in any region, holds at `theirs` the value it holds at `ours`, with AWS's error `code`, without sending it to the driver. When the driver cannot list them all, every delete fails. | `rds-global-cluster` |
| `LiftProtections()` | Has the delete first turn off the protections the driver can lift. | `dynamodb` |
| `Global()` | Lists the type once, in the global scope, rather than in each region. | `route53-cidr-collection` |
| `IdentifyByName()` | Reports a resource by its name. The delete still uses the driver's ID. | `cloudformation-stack` |
| `NameFromTag(key)` | Has `names_regex` match the tag `key`. | `egress-only-internet-gateway` |
| `SkipUndeletable()` | Leaves out a resource the driver says AWS refuses to delete, unless `LiftProtections` can lift what blocks it. Without it, such a resource is listed and its delete fails. | `rds-parameter-group` |
| `NamesFromReferencing(type, property, prefix, unnamed)` | Has `names_regex` match the names of the resources of `type` in the same region whose `property` holds this one's cloud ID, or an ARN that ends in it, each with and without `prefix`: every name must pass the exclude rules, and one the include rules. A resource none names is left out, unless `unnamed` finds its config flag set; the name rules then pass it. | `kms-customer-key` |

To prove a move, in a sandbox account:

1. List the type with cloud-nuke's own code and through the driver, and compare the identifiers and their count:

   ```bash
   go run main.go inspect-aws --region us-east-1 --resource-type rds-parameter-group
   CLOUD_NUKE_DRIVER_AWS=/path/to/cloud-driver-aws go run main.go inspect-aws --region us-east-1 --resource-type rds-parameter-group
   ```

2. Run both again with a `--config` whose `names_regex` matches a name, and check that both list the same resources.
3. Delete a test resource through the driver, with `aws` and a `--config` that matches only it, and list again to see it gone.

Where the two differ, add the option that matches cloud-nuke's own code, or write the difference in the list of result differences above. A type that no run has deleted through the driver stays on cloud-nuke's own code. App Runner services and S3 Object Lambda access points are the exception: AWS has closed both to new customers, so no test resource can be made. Their lists were compared, and a delete of a missing one through the driver answered already gone, but no run has deleted one.

A GCP type moves the same way in [`gcp/resource_registry.go`](../gcp/resource_registry.go): wrap it in `resources.DriverBacked(resource, driverType, options...)` from `gcp/resources`, with these options. To prove the move, compare `inspect-gcp --project-id my-project --resource-type cloud-run-service` with and without `CLOUD_NUKE_DRIVER_GCP`, as the steps above do for AWS.

| GCP option | What it does | Example |
|---|---|---|
| `NameFromRelativeName()` | Has `names_regex` match the relative name, such as `projects/p/locations/l/functions/f`, rather than the short name. | `cloud-function` |
| `TimeFromProperty(path)` | Dates a resource by the time at `path`, or by its creation time when it has none there. The list reads each resource once more. | `cloud-function` |
| `IdentifyByName()` | Reports a resource by its short name. The delete still uses the driver's ID. | `gcs-bucket` |
| `LocationFromProperty(path)` | Has `--region` match the location at `path`, in any case, rather than the driver's scope. Every scope then counts as one `--region` keeps, so one the driver cannot read is warned of whatever `--region` names. The list reads each resource once more. | `gcs-bucket` |
| `SkipNamed(names...)` | Leaves out a resource whose short name is one of `names`. | `artifact-registry` |
| `FirstSeenAge()` | Dates a resource the driver reports no creation time for by its `cloud-nuke-first-seen` label, in seconds since 1970, which the first run that sees it stamps through the driver's update of its `labels`. `--exclude-first-seen` turns the label off. | `gcp-pubsub-topic` |
| `IgnoreLabels()` | Has the config's filters see no labels, so `cloud-nuke-excluded` leaves nothing out and an include tag rule takes nothing. | `gcs-bucket` |
| `WarnProtected(path, noun, product)` | Warns once of the resources left out because their deletion protection, the boolean at `path`, is on. A list that reads no properties reads only those resources once more. | `compute-instance` |
| `DeleteDeepestFirst(path)` | Deletes in rounds, one driver delete call each, the deepest first, where a resource's depth is how many resources of its type it reaches through the property at `path`, which names another by its name, after any prefix that ends in `:`. Warns when the run leaves out a resource that names one it deletes. The list reads each resource once more. | `cloud-sql-instance` |

## Formatting

Every source file should be formatted with `go fmt`.

## Releasing New Versions

We follow the release process defined in our [Coding Methodology](https://www.notion.so/gruntwork/Gruntwork-Coding-Methodology-02fdcd6e4b004e818553684760bf691e#08b68ee0e19143e89523dcf483d2bf48).

### Choosing a Release Tag

If the release includes new resource types, bump the **minor version** (`X` in `v0.X.Y`). Since `v0.2.0`, cloud-nuke automatically includes new resources (opt-out model), so new resource types are inherently backward-incompatible for users with CI pipelines around cloud-nuke.

### Creating a Release

Go to the [Releases Page](https://github.com/gruntwork-io/cloud-nuke/releases) and create a new release. CircleCI will automatically detect the tag, build binaries for every OS, and upload them to the GitHub release.
