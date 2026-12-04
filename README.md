# cloud-floating-ip

Move a private IPv4 address between EC2 or Compute Engine instances by changing the next hop of a
`/32` route. Clients keep using the same address when the active instance changes.

## Prepare the instances

Reserve an unused address for the service. On AWS choose a private address outside every CIDR of
the VPC and disable source/destination checking on each candidate ENI. On Google Cloud choose an
address outside all subnet ranges and enable IP forwarding (`canIpForward`) on each candidate VM.
Allow the service traffic through the applicable firewalls.
[AWS overlay IPs][aws-overlay] · [Google Cloud floating IP patterns][gcp-patterns]

Before a takeover, the CLI checks that the target is running and its interface permits forwarding.
Configure the address on every candidate so its operating system accepts packets for the service.
For example, on Linux, run the following and persist the address in the host network configuration.

```sh
sudo ip address replace 10.200.0.50/32 dev lo
```

## Use

Build from a checkout with `make build`, or install it on your Go binary path with `make install`.
On a candidate instance the CLI discovers its provider and target from metadata.

```sh
cloud-floating-ip -i 10.200.0.50 status
cloud-floating-ip -i 10.200.0.50 preempt --dry-run
cloud-floating-ip -i 10.200.0.50 preempt
```

`status` is the default command. It prints `primary` if every selected route points to the chosen
interface, and `standby` otherwise. Both outcomes exit successfully. Discovery and API errors exit
nonzero. Status reports control-plane configuration. Application health and packet delivery need a
separate check from a client.

To select a remote target, specify the provider and instance location. On a multihomed instance,
select one interface with `--interface`, `--subnet` or `--target-ip` (its primary private IPv4).

```sh
cloud-floating-ip -o aws -r eu-west-1 -t i-0123456789abcdef0 -i 10.200.0.50 \
  --interface eni-0123456789abcdef0 --table rtb-0123456789abcdef0 preempt --dry-run

cloud-floating-ip -o gce -p example-project -z europe-west1-b -t service-b \
  -i 10.200.0.50 --interface nic1 preempt --dry-run
```

On a multihomed VM, configure guest routing so replies from the floating IP leave through the
selected interface. On GCE the guest default route normally uses `nic0`. Verify the return path
with `ip route get CLIENT_IP from 10.200.0.50`. [Routing for additional interfaces][gcp-guest]

`destroy` removes the service route even when another instance is primary. Preview its scope
with `destroy --dry-run`. Use a single writer per floating IP, for example a fenced cluster
manager. The cloud APIs provide no transaction across a handover. After an interruption or a
partial failure, rerun the command with the intended target to reconcile the observed routes.

### AWS

The CLI reads all pages of subnet route tables in the selected ENI's VPC, including the main
table. Use repeatable `--table` to select the client subnets' route tables or `--ignore-main-table`
to skip the main table. Gateway-associated tables are excluded. All requested tables must match.

A missing static route is created. A route to another ENI or a blackholed ENI is replaced in place.
An active route to the selected ENI needs no write. Updates apply one table at a time. Individual
routes have no ownership tag, so reserve the `/32` in those tables for this tool. An existing static
route for that destination with a different target type is reported as a conflict. Propagated routes
are left in place. [CreateRoute][aws-create] · [ReplaceRoute][aws-replace]

Use the AWS SDK credential chain, such as an instance role, `AWS_PROFILE` or standard AWS
environment variables. The old `--aws-access-key-id` and `--aws-secret-key` flags never configured
the SDK and have been removed. Explicit local instance discovery uses IMDSv2.
[AWS SDK configuration][aws-auth]

Read access requires `ec2:DescribeInstances` and `ec2:DescribeRouteTables`. For changes grant
`ec2:CreateRoute`, `ec2:ReplaceRoute` and `ec2:DeleteRoute` as needed.

### Google Cloud

The route lives in the network's project (the host project for Shared VPC). Its next hop is the
selected NIC's primary IPv4 address. The CLI recognizes existing instance-name routes targeting
`nic0` and keeps the original route name, for example `cloud-floating-ip-rule-for-10-200-0-50`.
Reserve one such name per IP per project. A matching name on a different network is a conflict.
[Next hops on multi-NIC VMs][gcp-nics] · [Static routes][gcp-static]

Compute Engine static routes are immutable. To change the next hop, the CLI deletes the existing
route, waits for a successful global operation, inserts its replacement and waits again. Traffic
can be interrupted during this interval. If insertion fails, rerunning `preempt` recreates the
missing route. Keep the destination free of competing routes. [Routes API][gcp-routes]

Use Application Default Credentials, for example an attached service account or local ADC.
Grant `compute.instances.get` in the instance project and `compute.routes.get` in the network
project for discovery. Mutations need `compute.routes.create`, `compute.networks.updatePolicy`,
`compute.routes.delete` and `compute.globalOperations.get` in the network project.
[Insert permissions][gcp-insert] · [Delete permissions][gcp-delete] · [Operation wait][gcp-wait]

## Configuration

Options are read from flags, then `CFI_` environment variables, then `/etc/cloud-floating-ip.yaml`
in descending precedence. Map hyphens to underscores in environment variables, for example
`CFI_TARGET_IP`. Set `--config` or `CFI_CONFIG` to select another file. This example selects
one AWS route table.

```yaml
ip: 10.200.0.50
hoster: aws
table:
  - rtb-0123456789abcdef0
timeout: 3m
```

`--dry-run` performs discovery and prints each planned change with no cloud writes. It requires
read credentials. `--quiet` suppresses change descriptions. See `cloud-floating-ip --help` for
all flags.

## Development

Use the Go version in `go.mod`. Install golangci-lint with `make tools` and put the Go binary
directory on your PATH. Run `make fmt` to format. Both CI and `make check` verify formatting and
module consistency, run vet, race-enabled tests and lint, build a static binary and run govulncheck.
Go lines are limited to 100 columns with tabs counted as eight. The cloud tests use local HTTP
fixtures and run without cloud accounts.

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
