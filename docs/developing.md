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

A cloud driver is a separate program that lists and deletes one cloud's resources. Its protocol is JSON-RPC over standard input and output. When `CLOUD_NUKE_DRIVER_AWS` names an AWS driver binary, the AWS types registered with `resources.DriverBacked` in [`aws/resource_registry.go`](../aws/resource_registry.go) list and delete through it. Unset, every type runs cloud-nuke's own code. No driver is released yet, so this is for development only.

```bash
CLOUD_NUKE_DRIVER_AWS=/path/to/cloud-driver-aws go run main.go inspect-aws --region us-east-1 --resource-type rds-parameter-group
```

A driver-backed type keeps its name, its config section and the identifiers its report shows, and the config's filters run on the name, creation time and tags the driver reports. A type moves to the driver only when the driver lists and deletes it as cloud-nuke's own code does, and its options cover where the two name or skip resources differently:

- `IdentifyByName` reports a type the driver identifies by ARN by its name.
- `NameFromTag` matches `names_regex` on a tag's value.
- `Global` lists a type that lives in no region.
- `SkipUndeletable` leaves out what the driver says AWS refuses to delete, as cloud-nuke's own code leaves out default parameter groups. Without it, such a resource is listed and its delete fails, as a termination-protected stack's does.

A delete the driver says something still depends on warns, a throttled one pauses the run, and any other failure keeps AWS's error code, so a service control policy's deny warns or fails as it does through cloud-nuke's own code. Some results still differ:

- A type whose tags cloud-nuke's own code never reads, such as an SES configuration set, honors its tags, including `cloud-nuke-excluded`.
- A CloudFormation stack's delete waits until the stack is gone and fails if its delete fails.
- A delete that something still depends on, such as a security group an interface outside the run uses, may take about 15 minutes to warn, while Cloud Control retries it, where cloud-nuke's own code warns at once.
- A resource already gone counts as deleted rather than a warning.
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
- An Amazon Managed Service for Prometheus workspace is listed whatever its status, where cloud-nuke's own code lists only active ones.
- A Route 53 hosted zone is reported by its zone ID, such as `Z0123456789`, where cloud-nuke's own code reports `/hostedzone/Z0123456789|example.com.`.

### Generic Types

With a driver set, every other type the driver can both list and delete, and whose resources carry tags, becomes a cloud-nuke resource type of its own, built from the driver's `types` answer when the run starts. No code is written per type. `CLOUD_NUKE_DRIVER_GCP` does the same for a Google Cloud project, beside cloud-nuke's seven GCP types.

```bash
CLOUD_NUKE_DRIVER_AWS=/path/to/cloud-driver-aws go run main.go aws --list-resource-types
CLOUD_NUKE_DRIVER_GCP=/path/to/cloud-driver-gcp go run main.go inspect-gcp --project-id my-project --resource-type gcp-compute-disk
```

A generic type's name comes from the driver's type name:

| Driver type | `--resource-type` | Config key |
|---|---|---|
| `AWS::EC2::ClientVpnEndpoint` | `ec2-client-vpn-endpoint` | `EC2ClientVpnEndpoint` |
| `compute.googleapis.com/Disk` | `gcp-compute-disk` | `GcpComputeDisk` |

A hyphen goes before each word of the name, except in a few AWS spellings that hold a one-letter word, which stay whole: `AWS::IoT::TopicRule` is `iot-topic-rule`, `FSx` is `fsx`, and `OAuth`, `IPv4`, `OTel` and `AuthZ` likewise. The config key keeps the driver's spelling, `IoTTopicRule`.

Its config section has the fields every section has. `names_regex` matches the driver's name for a resource, or its identifier when the type has no name, and tag and time filters match the driver's tags and creation time. An AWS type whose resources report no creation time is aged by the `cloud-nuke-first-seen` tag, which the first run that sees a resource stamps through the driver's update, so `--older-than` can take the resource only on a later run. `--exclude-first-seen` turns the stamp off. A type with no update method, or whose tags are not in a `Tags` property, has no age, so a time filter leaves its resources out; Google Cloud types are not stamped. A resource the driver says cannot be deleted is left out; one it reports deletable that the cloud refuses, such as an AWS-owned SSM document, fails its delete.

A type that lives in no region is listed once, in the global scope, and every other type in each region. Generic types run after cloud-nuke's own types in no set order, so a delete that fails because something still depends on the resource fails in that run, and succeeds on a later run once what depended on it is gone.

A driver type gets no generic type when a cloud-nuke type already covers it: one a driver-backed type lists, or deletes along with what it lists, such as a VPC's gateway attachments, or one that cloud-nuke's own code deletes, listed in `nativeDriverTypes` in each cloud's registry. A type whose name or config key another type already has is left out with a warning.

A driver type whose resources carry no tags, or no labels on Google Cloud, gets no generic type either: the `cloud-nuke-excluded` tag cannot protect such a resource, and many such types are parts of another resource, such as a route in a route table. Each of cloud-nuke's own types is reviewed by a person; generic types are not.

The config file loads a section that no field of `config.Config` names, and a run refuses any such section that none of its resource types reads, so a misspelled key still fails. `gcp --list-resource-types` shows only cloud-nuke's own GCP types, since the driver needs a project before it describes its types.

## Formatting

Every source file should be formatted with `go fmt`.

## Releasing New Versions

We follow the release process defined in our [Coding Methodology](https://www.notion.so/gruntwork/Gruntwork-Coding-Methodology-02fdcd6e4b004e818553684760bf691e#08b68ee0e19143e89523dcf483d2bf48).

### Choosing a Release Tag

If the release includes new resource types, bump the **minor version** (`X` in `v0.X.Y`). Since `v0.2.0`, cloud-nuke automatically includes new resources (opt-out model), so new resource types are inherently backward-incompatible for users with CI pipelines around cloud-nuke.

### Creating a Release

Go to the [Releases Page](https://github.com/gruntwork-io/cloud-nuke/releases) and create a new release. CircleCI will automatically detect the tag, build binaries for every OS, and upload them to the GitHub release.
