# cloud-floating-ip

Give clients a stable IPv4 or IPv6 address as a service moves between VMs. Run `preempt`
on the instance that should receive traffic. On Alibaba Cloud, AWS, Azure, and Google Cloud,
the CLI points a host route at that instance. On DigitalOcean and Nebius, it moves a reserved
public address. On Oracle Cloud Infrastructure (OCI), it moves a reserved private address.
Each command manages one address. Nebius supports public IPv4 only.

## Install

Download the binary for your operating system and CPU from [GitHub Releases][releases]. The
filenames use `linux` or `darwin` (macOS), and `amd64` or `arm64`. Each release lists the builds
available for that version. Verify the download against the accompanying SHA-256 checksum file,
then install it under the name `cloud-floating-ip` in a directory on your `PATH`.

Alibaba Cloud, Azure, DigitalOcean, Nebius, OCI, and IPv6 support were added after v0.1.0.
To build this checkout, use the Go version in `go.mod` and run `make install`.
For a binary in the current directory, run `make build` and invoke `./cloud-floating-ip`.

## Prepare the network and instances

Choose a dedicated service address that the provider can deliver to every candidate VM.

- **On Alibaba Cloud,** choose an address outside your vSwitch CIDR blocks. Disable
  source/destination checks on each candidate network interface. For IPv6, enable IPv6 on the
  VPC and vSwitch, and assign exactly one IPv6 address to the next-hop interface.
  [ENI source/destination checks][ali-forward] and [IPv6 routes][ali-ipv6]
- **On AWS,** choose an address outside all CIDR blocks assigned to the VPC. Disable
  source/destination checks on each network interface that might receive traffic for the address.
  Identify the route tables used by your clients' subnets. AWS reserves `fd00:ec2::/32` for its
  own services. [AWS subnet route tables][aws-tables] and [overlay IP routing][aws-overlay]
- **On Azure,** choose a service address outside the subnet ranges. Enable IP forwarding on each
  candidate VM's network interface and associate a route table with each client subnet. For an
  IPv6 service, use dual-stack VMs and subnets. [Azure routing][azure-routing] and
  [IPv6 networking][azure-ipv6]
- **On DigitalOcean,** reserve a public address in the same datacenter as the candidate Droplets.
  A Droplet can take one Reserved IP or BYOIP address at a time, across both IP families.
  [Availability][do-availability] and [Reserved IP limits][do-limits]
- **On Google Cloud,** choose an address outside the subnet ranges visible to the VPC and enable
  IP forwarding (`canIpForward`) on each candidate VM. [Google Cloud route interactions][gcp-order]
- **On Nebius,** reserve one public IPv4 address in the project that owns the VMs. The simplest
  setup uses a subnet-scoped allocation and two VMs in that subnet. Leave the standby VM's public
  IP unassigned. Nebius maps the public address to the active interface's private IPv4 address
  through one-to-one NAT. [VM networking][nebius-network]
- **On OCI,** reserve a single private IPv4 or IPv6 address **inside the subnet** shared by the
  candidate VNICs. Use a dedicated secondary address. After takeover, configure the address on
  the active guest's VNIC and remove it from the previous guest. [OCI reservations][oci-reserve]
  and [guest network configuration][oci-guest]

On Alibaba Cloud, AWS, Azure, and Google Cloud, each candidate interface needs an address
of the same family as the service address.
Configure the floating address on every candidate so the operating system accepts packets for it.
On Linux, use the command for your address family to add it to the loopback interface and make
the address persistent in the host's network configuration.

```sh
sudo ip address replace 10.200.0.50/32 dev lo
sudo ip -6 address replace fd42:1234:5678::50/128 dev lo
```

Allow service traffic through the host and cloud firewalls. Verify that the service listens on
the address where the guest receives packets, or on all addresses.

## Move the address

Run these commands on the instance that should take over. The CLI uses instance metadata to
identify the provider and instance. It selects the interface automatically if exactly one
is eligible for the floating address.

```sh
cloud-floating-ip -i fd42:1234:5678::50 preempt --dry-run
cloud-floating-ip -i fd42:1234:5678::50 preempt
cloud-floating-ip -i fd42:1234:5678::50 status
```

The dry run requires read access to the cloud APIs and prints the changes it would make. If the plan
is empty on takeover, the target already owns the address. Once `status` prints `primary`, connect
to the service at the floating address **from a client** to verify that traffic reaches the new VM.

- `status` is the default command. It prints `primary` if the target owns the reserved address
  or every selected route points to it. Otherwise it prints `standby`. Both results return exit
  code 0. An error returns a nonzero exit code.
- `preempt` checks that the target is running and, for routed addresses, allows IP forwarding.
  Keep one writer per floating IP. If a handover stops partway through, rerun `preempt` for the
  intended target. It reads the current state and applies the remaining changes.
- `destroy` removes the service route or detaches the reserved address, **even if another
  instance is primary**. Preview the change with `destroy --dry-run`.

### Target a remote instance or a specific interface

Specify the provider and target instance when running remotely. DigitalOcean takes a numeric
Droplet ID and discovers its location. For other providers, if several interfaces support
the floating address's IP version, select one with `--interface`, `--subnet`, or `--target-ip`.
Use the interface's private IPv4 address or one of its assigned IPv6 addresses for
`--target-ip`. Either can identify a dual-stack interface. Use `--ip` for the floating address.
On AWS, Google Cloud, and OCI, use the primary private address for an IPv4 selector.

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

### Automate takeover with Keepalived

On two Linux EC2 instances, Keepalived can elect which VM should receive traffic for
`10.200.0.50`. Configure the address on loopback on both VMs and disable source/destination
checks as described [above](#prepare-the-network-and-instances). Give each VM an instance role
with the [EC2 route permissions](#aws). Use the same
[`/etc/cloud-floating-ip.yaml`](#configuration) on both, with the service IP and client route
table. Omit `instance` so each VM targets itself through metadata.

Install the binary at `/usr/local/bin/cloud-floating-ip` and create an unprivileged
`keepalived_script` account that can read the configuration. On each VM, preview the takeover
as that account. Check that any planned changes name the expected route table and interface.

```sh
sudo -u keepalived_script /usr/local/bin/cloud-floating-ip preempt --dry-run
```

For Keepalived 2.2.8 or later, put the following in `/etc/keepalived/keepalived.conf` on VM A.
Replace `eth0` and the two private peer addresses with your own. Allow VRRP (IP protocol 112)
between the peers in both directions in the security groups and host firewalls.

```conf
global_defs {
    enable_script_security
    script_user keepalived_script
}

vrrp_instance SERVICE {
    state BACKUP
    interface eth0
    version 2
    virtual_router_id 51
    priority 150
    advert_int 1
    unicast_src_ip 10.0.1.10
    unicast_peer {
        10.0.1.11
    }
    no_virtual_ipaddress
    notify_master "/usr/local/bin/cloud-floating-ip preempt"
}
```

On VM B, swap the source and peer addresses and set `priority 100`. Both start in `BACKUP`.
The elected `MASTER` runs `preempt`. The service address stays on both loopbacks. Leave
`destroy` out of the backup, fault, and stop hooks. A late notification from the former master
could otherwise delete the route after its peer has taken over. If the peers lose contact,
both can elect themselves. If you need to guarantee a single writer during a network partition,
use fencing to prevent the isolated VM from changing the route. To trigger a handover when the
local application fails, add a service health check with `track_script`.
[Keepalived configuration reference][keepalived-conf]

Run `sudo keepalived --config-test` on both VMs before starting the daemons. Once VM A reports
`primary`, stop Keepalived on A. Confirm that `cloud-floating-ip status` on B reports `primary`
and that a client reaches the service on B at `10.200.0.50`. Restart Keepalived on A to test
failback to the higher-priority VM. If a cloud API call fails, check which VM is still `MASTER`
before rerunning `preempt` there.

## Provider behavior and permissions

### Alibaba Cloud

On ECS, the CLI gets the instance ID and region from IMDSv2. For a remote target, pass both
`--instance` and `--region`. Authenticate with an ECS instance RAM role or the Go SDK's
credential chain. For example, set `ALIBABA_CLOUD_PROFILE` to a configured CLI profile.
[SDK credentials][ali-auth]

```sh
cloud-floating-ip -o alibaba -r eu-central-1 -t "$ECS_INSTANCE_ID" -i fd42:1234:5678::50 \
  --interface "$ENI_ID" --table "$ROUTE_TABLE_ID" preempt --dry-run
```

By default, the CLI updates the route tables associated with vSwitches in the target VPC.
Repeat `--table` to select just the tables used by your clients. The next hop is the ECS
instance for its primary interface, or the ENI itself for a secondary interface. The CLI
creates a host route and identifies it by its destination and its `cloud-floating-ip-` name.
An existing route for the same destination with a different owner stops the plan before any
writes. [VPC route tables][ali-tables]

During takeover, the CLI updates the next hop in place and waits for each table to report
the new target. Some regions restrict next-hop changes, particularly for IPv6. If the API
rejects an update, the CLI reports the error and preserves the existing route in that table.
[ModifyRouteEntry][ali-modify]

Grant `ecs:DescribeInstances`, `ecs:DescribeNetworkInterfaces`, `vpc:DescribeRouteTableList`,
and `vpc:DescribeRouteEntryList` for discovery. Takeover also needs `vpc:CreateRouteEntry`
and `vpc:ModifyRouteEntry`. Removal needs `vpc:DeleteRouteEntry`.

### AWS

By default, the CLI manages the main route table and tables associated with a subnet in the
target interface's VPC. Repeat `--table` to select specific tables, including an unassociated
table you are preparing for a subnet. Use `--ignore-main-table` to skip the main table.
Gateway route tables are excluded. If any requested table falls outside this scope, the command
fails before changing any routes.

EC2 creates missing routes and replaces existing routes in place, one table at a time. Individual
routes have no ownership tags. The CLI treats a static host route for the floating address to any
elastic network interface (ENI) as its own, including a route in the `blackhole` state.
A static route to another type of target causes a conflict. The CLI skips propagated routes.
[CreateRoute][aws-create] and [ReplaceRoute][aws-replace]

Use an instance role, a named profile (`AWS_PROFILE`), or another credential source supported
by the AWS SDK. If you are upgrading from v0.1.0, remove `aws-access-key-id` and `aws-secret-key`
from your configuration. The CLI uses IMDSv2 for instance discovery. Grant `ec2:DescribeInstances`
and `ec2:DescribeRouteTables` for discovery, plus `ec2:CreateRoute`, `ec2:ReplaceRoute`, or
`ec2:DeleteRoute` for the changes you intend to make. [AWS SDK credentials][aws-auth]

On an IPv6-only host, set `AWS_USE_DUALSTACK_ENDPOINT=true` to reach the EC2 API over IPv6.
To use IPv6 for instance discovery and role credentials, enable the instance's IPv6 metadata
endpoint and set `AWS_EC2_METADATA_SERVICE_ENDPOINT_MODE=IPv6`.
[SDK endpoint settings][aws-endpoints] and [IMDS settings][aws-imds]

### Azure

On an Azure VM, the CLI reads the local VM's resource ID from the Instance Metadata Service.
To target a remote VM, pass its full Azure Resource Manager ID to `--instance`. Use a managed
identity on Azure or sign in with `az login` for local use. The CLI uses the Azure SDK's
`DefaultAzureCredential`. The provider supports standalone VMs in the Azure public cloud.
[VM metadata][azure-metadata] and [Azure SDK authentication][azure-auth]

By default, the CLI updates every distinct route table associated with a subnet in the selected
interface's virtual network. Subnets without a route table keep their system routes. To limit the
scope, repeat `--table` with the full IDs of the client route tables. A table can be shared across
virtual networks. Updating it affects **all** its associated subnets, so each client subnet must
be able to reach the next hop. The VM, interfaces, and tables can be in different resource groups.
[Route table associations][azure-tables]

```sh
vm=$(az vm show -g app-rg -n service-b --query id -o tsv)
table=$(az network route-table show -g net-rg -n clients --query id -o tsv)
cloud-floating-ip -o azure -t "$vm" --table "$table" -i fd42:1234:5678::50 preempt --dry-run
```

The CLI creates or updates a single user-defined route in each selected table. Its next hop is
`VirtualAppliance` with the selected interface's private IP address of the matching family.
Reserve route names beginning with `cloud-floating-ip-` for the CLI. A conflicting name or another
route with the same destination stops the command before any writes. After each change, the CLI
waits for Azure to finish the operation. [Routes API][azure-routes]

For discovery, grant read access to the VM and its instance view, its network interfaces, the
virtual network's subnets, and the routes in the selected tables. Takeover requires
`Microsoft.Network/routeTables/routes/write`. Removal requires
`Microsoft.Network/routeTables/routes/delete`.
For both operations, the identity also needs permission to read the asynchronous operation status
and result. Grant those permissions at a scope that covers the operation URL Azure returns.
[Networking permissions][azure-rbac] and [tracking asynchronous operations][azure-async]

### DigitalOcean

Set `DIGITALOCEAN_TOKEN` to an API token for the team that owns the Reserved IP and Droplets.
On a Droplet, the CLI discovers its ID from metadata. From another machine, pass the target's
numeric ID. Use the actual reserved address in place of the example below.

```sh
cloud-floating-ip -o digitalocean -t 12345678 -i 203.0.113.50 preempt --dry-run
```

`preempt` reassigns the existing reservation directly to the target Droplet. `destroy` detaches
it and leaves the address reserved in your account. The CLI waits for the action to complete and
checks the resulting assignment. A detached address reports `standby`. Allow `reserved_ip:read`
for status and dry runs, and add `reserved_ip:update` for changes. Include the prerequisite
read scopes listed by DigitalOcean. [Reassign a Reserved IP][do-modify] and [token scopes][do-iam]

For IPv4, configure the service to accept traffic on the Droplet's anchor IP or on all addresses.
Custom images receive this traffic on the public IPv4 address. For IPv6, configure the reserved
address on the public interface after assignment, including after failover. Include that guest
network change in your failover scripts.
[Guest network configuration][do-guest] and [anchor IP requirements][do-limits]

### Google Cloud

The CLI creates the route in the project that owns the network (the host project for a Shared VPC).
For IPv4, the next hop is the interface's primary internal IPv4 address. For IPv6, the CLI uses
the address Compute Engine reports for the interface's internal or external `/96`. An existing
route to any address in that same range already points to the interface. [Static routes][gcp-static]

Route names start with `cloud-floating-ip-rule-for-`. The suffix is the IPv4 address with hyphens
in place of dots (for example, `10-200-0-50`) or the IPv6 address as 32 lowercase hex digits.
Reserve that name in the network project. The CLI also recognizes older IPv4 routes that use
the instance name as the next hop for `nic0`. [VMs with multiple interfaces][gcp-nics]

`status` checks the named route. If another static route to the same host points to a different
VM, a higher priority can send traffic to that VM, and an equal priority can split traffic
between them. Reserve the host prefix for the service or give fallback routes a lower priority
(a larger numeric value). [Google Cloud routing order][gcp-routing-order]

Compute Engine requires deleting and recreating a static route to change its next hop. The CLI
waits for the deletion to finish before creating the replacement. **Traffic can be interrupted
during the switch.** If creation fails after deletion, rerun `preempt` to restore the route
at the default priority of 1000 with an empty description. If your service requires a custom
priority, recreate the named route with that priority before retrying.
[Compute Engine Routes API][gcp-routes]

Use Application Default Credentials, such as the VM's attached service account. Grant
`compute.instances.get` in the instance project and `compute.routes.get` in the network project.
In the network project, creating a route also requires `compute.routes.create` and
`compute.networks.updatePolicy`, deleting one requires `compute.routes.delete`, and waiting for
either operation requires `compute.globalOperations.get`.
[Create a route][gcp-insert], [delete a route][gcp-delete], and [wait for an operation][gcp-wait]

On an IPv6-only VM, set `GCE_METADATA_HOST=metadata.google.internal` so instance discovery and
service account credentials use the metadata server's DNS name. [Metadata endpoints][gcp-metadata]

### Nebius AI Cloud

Use the VM's attached service account or a configured Nebius CLI profile. Set `NEBIUS_PROFILE`
to select a named profile. For a short-lived IAM token, set `NEBIUS_IAM_TOKEN`. On a Nebius VM,
the CLI gets the instance ID from metadata. For a remote target, pass its full instance ID.
The CLI discovers the project from that VM. [SDK authentication][nebius-auth] and
[VM metadata][nebius-metadata]

```sh
cloud-floating-ip -o nebius -t "$NEBIUS_INSTANCE_ID" -i 203.0.113.8 preempt --dry-run
```

Use a static public IPv4 allocation. For a subnet-scoped allocation, the candidate interface must
be in that subnet. For an allocation from a shared pool, the candidate subnet must have access to
that address in the pool. If several interfaces qualify, pass an interface name, such as
`--interface eth1`, a subnet ID, or the interface's private IPv4 address with `--target-ip`.
A VM can have only one public IP across all its interfaces. [Allocations][nebius-allocation] and
[VM networking][nebius-network]

`preempt` first checks that the target interface has a private IPv4 for NAT. If Nebius created
the static address with the source VM, the CLI pins the allocation by ID so it survives
detachment. It detaches the address, then attaches the same allocation to the target.
**Traffic is interrupted between those two operations.**
If attachment fails, rerun `preempt` for the intended target. `destroy` detaches the address
and keeps its allocation. Nebius may reclaim a public address after 30 days without an
assignment. [Migrate a static public IP][nebius-network]

Grant access to read both VMs and list and read VPC allocations in their project. For shared
pools, the CLI also reads the candidate subnets. Changes require permission to update the
affected VMs and read their operation results. [Nebius API reference][nebius-api]

### Oracle Cloud Infrastructure

Reserve the service address in the subnet's **IP administration** tab. Both VNICs must belong
to that subnet. A regional subnet lets the instances run in different availability domains.
OCI delivers traffic to the VNIC that owns the address, so the client subnets need no route
changes. [Reserved addresses][oci-reserve] and [moving an address between VNICs][oci-move]

On an OCI instance, run `cloud-floating-ip -o oci -i 10.0.0.50 preempt --dry-run` to preview
a takeover by the local VM. The CLI discovers the instance through IMDSv2 and authenticates
with its instance principal. For a remote target, pass its OCID to `--instance` and configure
the OCI Go SDK's default profile in `~/.oci/config`. The SDK uses the configured region unless
you override it with `--region`. Use a VNIC OCID for `--interface` or a subnet OCID for
`--subnet`. [Instance metadata][oci-imds] and [instance principals][oci-auth]

```sh
cloud-floating-ip -o oci -t "$INSTANCE_OCID" -r us-phoenix-1 \
  -i fd42:1234:5678::50 --interface "$VNIC_OCID" preempt --dry-run
```

`preempt` assigns the reservation to the selected VNIC in one API call. `destroy` detaches it
from its current owner and keeps it reserved for the next takeover. A detached reservation
reports `standby`. For IPv6, the CLI waits for provisioning to finish and checks the resulting
VNIC assignment. A missing reservation is a configuration error. Both writes check the
reservation's ETag. If another writer changed it, rerun `status` before retrying.
Configure the guest separately when ownership changes. [Moving an IPv6 address][oci-ipv6]

Grant the calling identity access to read the instance, its VNIC attachments, the VNICs, and
the address in its subnet. Takeover calls `UpdatePrivateIp` or `UpdateIpv6` and needs permission
to assign and unassign addresses on the affected VNICs. Detachment calls `PrivateIpVnicDetach`
or `Ipv6VnicDetach`. Scope access to the compartments that contain these resources.
[OCI IAM permissions by API operation][oci-iam]

## Configuration

Command-line flags take precedence over `CFI_` environment variables, which in turn override the
configuration file. The default file is `/etc/cloud-floating-ip.yaml`. To use another file, set
`--config` or `CFI_CONFIG`. Environment variable names use uppercase letters and underscores, so
`--target-ip` becomes `CFI_TARGET_IP`. Omit target selectors to use automatic discovery.
An explicitly empty selector, table list, or `dry-run` setting is a configuration error.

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
local HTTP and gRPC servers and run without cloud credentials.

Pushing a semantic version tag such as `v1.2.3` runs the checks on the tagged commit. Once they
pass, GitHub Actions publishes the four Linux and macOS binaries and their SHA-256 checksums.
A tag such as `v1.2.3-rc.1` publishes a prerelease.

[releases]: https://github.com/bpineau/cloud-floating-ip/releases
[keepalived-conf]: https://keepalived.org/documentation/keepalived-conf/
[nebius-network]: https://docs.nebius.com/compute/virtual-machines/network
[nebius-allocation]: https://docs.nebius.com/cli/reference/vpc/allocation/create
[nebius-metadata]: https://docs.nebius.com/compute/virtual-machines/instance-metadata
[nebius-auth]: https://docs.nebius.com/sdk/go/install-auth
[nebius-api]: https://api.nebius.cloud/openapi
[ali-auth]:
  https://www.alibabacloud.com/help/en/sdk/developer-reference/v2-manage-go-access-credentials
[ali-forward]: https://www.alibabacloud.com/help/en/ecs/user-guide/source-and-destination-check
[ali-ipv6]:
  https://www.alibabacloud.com/help/en/ipv6-gateway/user-guide/create-and-manage-ipv6-routes
[ali-tables]: https://www.alibabacloud.com/help/en/vpc/vpc-route-table/
[ali-modify]:
  https://www.alibabacloud.com/help/en/vpc/developer-reference/api-vpc-2016-04-28-modifyrouteentry
[do-availability]:
  https://docs.digitalocean.com/products/networking/reserved-ips/details/availability/
[do-limits]: https://docs.digitalocean.com/products/networking/reserved-ips/details/limits/
[do-modify]: https://docs.digitalocean.com/products/networking/reserved-ips/how-to/modify/
[do-guest]: https://docs.digitalocean.com/products/networking/reserved-ips/how-to/manually-enable/
[do-iam]: https://docs.digitalocean.com/reference/api/scopes/reserved_ip/update/
[aws-auth]: https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-gosdk.html
[aws-create]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateRoute.html
[aws-replace]: https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ReplaceRoute.html
[aws-tables]: https://docs.aws.amazon.com/vpc/latest/userguide/subnet-route-tables.html
[aws-endpoints]: https://docs.aws.amazon.com/sdkref/latest/guide/feature-endpoints.html
[aws-imds]: https://docs.aws.amazon.com/sdkref/latest/guide/feature-imds-credentials.html
[aws-overlay]:
  https://docs.aws.amazon.com/sap/latest/sap-hana/sap-oip-sap-on-aws-high-availability-setup.html
[azure-auth]: https://learn.microsoft.com/azure/developer/go/sdk/authentication/credential-chains
[azure-metadata]: https://learn.microsoft.com/azure/virtual-machines/instance-metadata-service
[azure-routing]: https://learn.microsoft.com/azure/virtual-network/virtual-networks-udr-overview
[azure-ipv6]: https://learn.microsoft.com/azure/virtual-network/ip-services/ipv6-overview
[azure-tables]: https://learn.microsoft.com/azure/virtual-network/manage-route-table
[azure-routes]: https://learn.microsoft.com/rest/api/virtualnetwork/routes/create-or-update
[azure-rbac]: https://learn.microsoft.com/azure/role-based-access-control/permissions/networking
[azure-async]:
  https://learn.microsoft.com/azure/azure-resource-manager/management/async-operations
[gcp-order]: https://cloud.google.com/vpc/docs/routes#subnet-static-interactions
[gcp-routing-order]: https://docs.cloud.google.com/vpc/docs/routes#routing_order
[gcp-metadata]: https://cloud.google.com/compute/docs/metadata/overview#metadata_server_endpoints
[gcp-guest]: https://cloud.google.com/vpc/docs/configure-routing-additional-interface
[gcp-nics]: https://cloud.google.com/vpc/docs/multiple-interfaces-concepts
[gcp-static]: https://cloud.google.com/vpc/docs/static-routes
[gcp-routes]: https://cloud.google.com/compute/docs/reference/rest/v1/routes
[gcp-insert]: https://cloud.google.com/compute/docs/reference/rest/v1/routes/insert
[gcp-delete]: https://cloud.google.com/compute/docs/reference/rest/v1/routes/delete
[gcp-wait]: https://cloud.google.com/compute/docs/reference/rest/v1/globalOperations/wait
[oci-reserve]: https://docs.oracle.com/en-us/iaas/Content/Network/Tasks/reserved-ipv4-ipv6.htm
[oci-move]:
  https://docs.oracle.com/en-us/iaas/Content/Network/Tasks/private-ip-address-move-vnic.htm
[oci-ipv6]: https://docs.oracle.com/en-us/iaas/Content/Network/Concepts/ipv6.htm
[oci-imds]: https://docs.oracle.com/en-us/iaas/Content/Compute/Tasks/gettingmetadata.htm
[oci-auth]:
  https://docs.oracle.com/en-us/iaas/Content/Identity/Tasks/callingservicesfrominstances.htm
[oci-guest]:
  https://docs.oracle.com/en-us/iaas/Content/Network/Tasks/managingIPaddresses_topic-Linux_Details_about_Secondary_IP_Addresses.htm
[oci-iam]: https://docs.oracle.com/en-us/iaas/Content/Identity/Reference/corepolicyreference.htm
