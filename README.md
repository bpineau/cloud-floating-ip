# cloud-floating-ip

Give clients one private IPv4 address to reach a service as it moves between EC2 instances or
Google Compute Engine VMs. Run `preempt` on the instance that should receive traffic. The CLI
points a host route (`/32`) at that instance's network interface. You or your cluster manager
decide when to switch.

## Install

Download the binary for your operating system and CPU from [GitHub Releases][releases]. The
filenames use `linux` or `darwin` (macOS), and `amd64` or `arm64`. Each release lists the builds
available for that version. Verify the download against the accompanying SHA-256 checksum file,
then install it under the name `cloud-floating-ip` in a directory on your `PATH`.

To build the version in this checkout, use the Go version in `go.mod` and run `make install`.
For a binary in the current directory, run `make build` and invoke `./cloud-floating-ip`.

## Prepare the network and instances

Choose an unused private IPv4 address for the service and reserve it for this purpose.

- **On AWS,** choose an address outside all CIDR blocks assigned to the VPC. Disable
  source/destination checks on each network interface that might receive traffic for the address.
  Identify the route tables used by your clients' subnets. [AWS overlay IP routing][aws-overlay]
- **On Google Cloud,** choose an address outside all subnet ranges and enable IP forwarding
  (`canIpForward`) on each candidate VM. [Google Cloud floating IP patterns][gcp-patterns]

Configure the address on every candidate so the operating system accepts packets for it. On Linux,
the following command adds it to the loopback interface. Make the setting persistent in the host's
network configuration, allow service traffic through the firewalls, and ensure the service listens
on the floating address or on all addresses.

```sh
sudo ip address replace 10.200.0.50/32 dev lo
```

## Move the address

Run these commands on the instance that should take over. The CLI uses instance metadata to
identify the provider and instance. It selects the interface automatically if exactly one
interface has a primary IPv4 address.

```sh
cloud-floating-ip -i 10.200.0.50 preempt --dry-run
cloud-floating-ip -i 10.200.0.50 preempt
cloud-floating-ip -i 10.200.0.50 status
```

The dry run requires read access to the cloud APIs and prints the changes it would make. If the plan
is empty, the routes already point to the target. Once `status` prints `primary`, connect to the
service at the floating address **from a client** to verify that traffic reaches the new instance.

- `status` is the default command. It prints `primary` if every selected route points to the
  target and `standby` otherwise. Both results return exit code 0. An error returns a nonzero
  exit code.
- `preempt` checks that the target is running and allows IP forwarding before changing any routes.
  Keep one writer per floating IP. If a handover stops partway through, rerun `preempt` for the
  intended target. It reads the routes again and applies the remaining changes.
- `destroy` removes the service route from the selected network or tables, **even if another
  instance is primary**. Preview the affected routes with `destroy --dry-run`.

### Target a remote instance or a specific interface

Specify the provider and instance location when running remotely. If several interfaces have
IPv4 addresses, select one with `--interface`, `--subnet`, or `--target-ip`. The last option takes
the interface's own primary IPv4 address. Use `--ip` for the floating address.

```sh
cloud-floating-ip -o aws -r eu-west-1 -t i-0123456789abcdef0 -i 10.200.0.50 \
  --interface eni-0123456789abcdef0 --table rtb-0123456789abcdef0 preempt --dry-run

cloud-floating-ip -o gce -p example-project -z europe-west1-b -t service-b \
  -i 10.200.0.50 --interface nic1 preempt --dry-run
```

On an instance with several interfaces, check that replies from the floating address leave through
the intended interface. On Linux, run `ip route get CLIENT_IP from 10.200.0.50` with the client's
address. On Compute Engine, the guest's default route normally uses `nic0`.
[Routing for additional interfaces][gcp-guest]

## Provider behavior and permissions

### AWS

By default, the CLI manages the host route in every subnet route table in the target interface's
VPC, including the main table. Repeat `--table` to limit changes to specific tables, or use
`--ignore-main-table` to skip the main table. Gateway route tables are excluded. If any requested
table falls outside this scope, the command fails before changing any routes.

EC2 creates missing routes and replaces existing routes in place, one table at a time. Individual
routes have no ownership tags. The CLI treats a static route for the same `/32` to any elastic
network interface (ENI) as its own, including a route in the `blackhole` state. A static route
to another type of target causes a conflict. The CLI skips propagated routes.
[CreateRoute][aws-create] and [ReplaceRoute][aws-replace]

Use an instance role, a named profile (`AWS_PROFILE`), or another credential source supported
by the AWS SDK. If you are upgrading from v0.1.0, remove `aws-access-key-id` and `aws-secret-key`
from your configuration. The CLI uses IMDSv2 for instance discovery. Grant `ec2:DescribeInstances`
and `ec2:DescribeRouteTables` for discovery, plus `ec2:CreateRoute`, `ec2:ReplaceRoute`, or
`ec2:DeleteRoute` for the changes you intend to make. [AWS SDK credentials][aws-auth]

### Google Cloud

The CLI creates the route in the project that owns the network (the host project for a Shared VPC).
The next hop is the selected interface's primary IPv4 address. Routes are named after the floating
address, for example `cloud-floating-ip-rule-for-10-200-0-50`. Reserve that name in the network
project. The CLI also recognizes routes created by earlier versions that use the instance name as
the next hop for `nic0`. [Static routes][gcp-static] and [VMs with multiple interfaces][gcp-nics]

Compute Engine requires deleting and recreating a static route to change its next hop. The CLI
waits for the deletion to finish before creating the replacement. **Traffic can be interrupted
during the switch.** If creation fails, rerun `preempt` to restore the route.
[Compute Engine Routes API][gcp-routes]

Use Application Default Credentials, such as the VM's attached service account. Grant
`compute.instances.get` in the instance project and `compute.routes.get` in the network project.
In the network project, creating a route also requires `compute.routes.create` and
`compute.networks.updatePolicy`, deleting one requires `compute.routes.delete`, and waiting for
either operation requires `compute.globalOperations.get`.
[Create a route][gcp-insert], [delete a route][gcp-delete], and [wait for an operation][gcp-wait]

## Configuration

Command-line flags take precedence over `CFI_` environment variables, which in turn override the
configuration file. The default file is `/etc/cloud-floating-ip.yaml`. To use another file, set
`--config` or `CFI_CONFIG`. Environment variable names use uppercase letters and underscores, so
`--target-ip` becomes `CFI_TARGET_IP`.

For example, with this configuration, `cloud-floating-ip preempt` updates a single AWS route table.

```yaml
hoster: aws
ip: 10.200.0.50
table:
  - rtb-0123456789abcdef0
timeout: 3m
```

Run `cloud-floating-ip --help` for the complete list of options.

## Development and releases

Run `make tools` to install golangci-lint and add the Go binary directory to your `PATH`.
Use `make fmt` to format the code and `make check` to run the same checks as CI. The tests use
local HTTP fixtures and run without cloud credentials.

Pushing a semantic version tag such as `v1.2.3` runs the checks on the tagged commit. Once they
pass, GitHub Actions publishes the four Linux and macOS binaries and their SHA-256 checksums.
A tag such as `v1.2.3-rc.1` publishes a prerelease.

[releases]: https://github.com/bpineau/cloud-floating-ip/releases
[aws-auth]: https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-gosdk.html
[aws-create]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateRoute.html
[aws-replace]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ReplaceRoute.html
[aws-overlay]:
  https://docs.aws.amazon.com/sap/latest/sap-hana/sap-oip-sap-on-aws-high-availability-setup.html
[gcp-patterns]:
  https://cloud.google.com/architecture/patterns-for-floating-ip-addresses-in-compute-engine
[gcp-guest]: https://cloud.google.com/vpc/docs/configure-routing-additional-interface
[gcp-nics]: https://cloud.google.com/vpc/docs/multiple-interfaces-concepts
[gcp-static]: https://cloud.google.com/vpc/docs/static-routes
[gcp-routes]: https://cloud.google.com/compute/docs/reference/rest/v1/routes
[gcp-insert]: https://cloud.google.com/compute/docs/reference/rest/v1/routes/insert
[gcp-delete]: https://cloud.google.com/compute/docs/reference/rest/v1/routes/delete
[gcp-wait]: https://cloud.google.com/compute/docs/reference/rest/v1/globalOperations/wait
