// Package azureroute manages Azure user-defined host routes.
package azureroute

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v9"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const (
	vmType     = "Microsoft.Compute/virtualMachines"
	nicType    = "Microsoft.Network/networkInterfaces"
	vnetType   = "Microsoft.Network/virtualNetworks"
	subnetType = vnetType + "/subnets"
	tableType  = "Microsoft.Network/routeTables"
)

// Resource names and resource groups are only meaningful within their full ARM scope.
func resourceID(raw, kind, subscription string) (*arm.ResourceID, error) {
	id, err := arm.ParseResourceID(raw)
	if err != nil {
		return nil, err
	}
	chain := []arm.ResourceType{
		arm.TenantResourceType, arm.SubscriptionResourceType, arm.ResourceGroupResourceType,
	}
	if kind == subnetType {
		chain = append(chain, arm.NewResourceType("Microsoft.Network", "virtualNetworks"))
	}
	resourceType, err := arm.ParseResourceType(kind)
	if err != nil {
		return nil, err
	}
	if err := id.ValidateResourceTypeChain(append(chain, resourceType)); err != nil {
		return nil, fmt.Errorf("expected a %s resource ID, got %q: %w", kind, raw, err)
	}
	if subscription != "" && !strings.EqualFold(id.SubscriptionID, subscription) {
		return nil, fmt.Errorf("%s is outside subscription %s", raw, subscription)
	}
	return id, nil
}

func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if o.IP == netip.MustParseAddr("168.63.129.16") {
		return route.Plan{}, errors.New("168.63.129.16 is reserved by the Azure platform")
	}
	if o.IgnoreMain {
		return route.Plan{}, errors.New("--ignore-main-table applies only to AWS")
	}
	if o.Instance == "" {
		id, err := LocalInstance(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("set --instance to the VM resource ID: %w",
				err)
		}
		o.Instance = id
	}
	vm, err := resourceID(o.Instance, vmType, "")
	if err != nil {
		return route.Plan{}, fmt.Errorf("invalid Azure VM --instance: %w", err)
	}
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return route.Plan{}, err
	}
	return plan(ctx, o, op, vm, cred, arm.ClientOptions{})
}

func plan(ctx context.Context, o route.Options, op route.Operation, vm *arm.ResourceID,
	cred azcore.TokenCredential, opts arm.ClientOptions,
) (route.Plan, error) {
	// Discovery and dry runs must not register resource providers on the subscription.
	opts.DisableRPRegistration = true
	compute, err := armcompute.NewVirtualMachinesClient(vm.SubscriptionID, cred, &opts)
	if err != nil {
		return route.Plan{}, err
	}
	network, err := armnetwork.NewClientFactory(vm.SubscriptionID, cred, &opts)
	if err != nil {
		return route.Plan{}, err
	}
	nic, err := target(ctx, compute, network.NewInterfacesClient(), vm, o, op)
	if err != nil {
		return route.Plan{}, err
	}
	tables, err := selectTables(ctx, network.NewSubnetsClient(), nic.Network, o.Tables)
	if err != nil {
		return route.Plan{}, err
	}
	p := route.Plan{Primary: true}
	for _, id := range tables {
		r := hostRoute{network.NewRoutesClient(), id, o.Destination(), nic}
		if err := r.reconcile(ctx, &p, op); err != nil {
			return route.Plan{}, fmt.Errorf("route table %s: %w", id, err)
		}
	}
	return p, nil
}

func target(ctx context.Context, compute *armcompute.VirtualMachinesClient,
	interfaces *armnetwork.InterfacesClient, vm *arm.ResourceID,
	o route.Options, op route.Operation,
) (route.NIC, error) {
	var opts armcompute.VirtualMachinesClientGetOptions
	if op == route.Preempt {
		opts.Expand = to.Ptr(armcompute.InstanceViewTypesInstanceView)
	}
	result, err := compute.Get(ctx, vm.ResourceGroupName, vm.Name, &opts)
	if err != nil {
		return route.NIC{}, fmt.Errorf("get Azure VM %s: %w", vm, err)
	}
	props := result.Properties
	if props == nil || props.NetworkProfile == nil {
		return route.NIC{}, fmt.Errorf("missing network profile for %s", vm)
	}
	if op == route.Preempt && !running(props.InstanceView) {
		return route.NIC{}, fmt.Errorf("the target VM %s must be running to take over", vm)
	}
	var nics []route.NIC
	sources := make(map[string]networkInterface)
	for _, ref := range props.NetworkProfile.NetworkInterfaces {
		if ref == nil || ref.ID == nil {
			return route.NIC{}, errors.New("missing Azure network interface ID")
		}
		id, err := resourceID(*ref.ID, nicType, vm.SubscriptionID)
		if err != nil {
			return route.NIC{}, err
		}
		if o.Interface != "" && !strings.EqualFold(o.Interface, id.Name) &&
			!strings.EqualFold(o.Interface, id.String()) {
			continue
		}
		res, err := interfaces.Get(ctx, id.ResourceGroupName, id.Name, nil)
		if err != nil {
			return route.NIC{}, fmt.Errorf("get interface %s: %w", id, err)
		}
		source := networkInterface{id, res.Properties}
		nic, err := source.candidate(netip.Addr{})
		if err != nil {
			return route.NIC{}, err
		}
		nics = append(nics, nic)
		sources[nic.Name] = source
	}
	o.Interface = "" // Already matched by name or full resource ID.
	o.Subnet = strings.ToLower(o.Subnet)
	nic, err := o.Select(nics)
	if err != nil {
		return route.NIC{}, err
	}
	source := sources[nic.Name]
	owner := source.props.VirtualMachine
	if owner == nil || owner.ID == nil || !strings.EqualFold(*owner.ID, vm.String()) {
		return route.NIC{}, fmt.Errorf("interface %s is no longer attached to %s",
			nic.Name, vm)
	}
	if op != route.Preempt {
		return nic, nil
	}
	if !nic.CanForward {
		return route.NIC{}, fmt.Errorf("enable IP forwarding on %s", nic.Name)
	}
	if state := source.props.ProvisioningState; state != nil &&
		*state != armnetwork.ProvisioningStateSucceeded {
		return route.NIC{}, fmt.Errorf("interface %s is %s", nic.Name, *state)
	}
	return source.candidate(o.IP)
}

func running(view *armcompute.VirtualMachineInstanceView) bool {
	if view != nil {
		for _, s := range view.Statuses {
			if s != nil && s.Code != nil && *s.Code == "PowerState/running" {
				return true
			}
		}
	}
	return false
}

type networkInterface struct {
	id    *arm.ResourceID
	props *armnetwork.InterfacePropertiesFormat
}

// Include all assigned addresses for NIC selection. For takeover, use only ready next hops.
func (n networkInterface) candidate(readyFor netip.Addr) (route.NIC, error) {
	id, props := n.id, n.props
	if props == nil {
		return route.NIC{}, fmt.Errorf("missing properties for interface %s", id)
	}
	nic := route.NIC{Name: id.String(),
		CanForward: props.EnableIPForwarding != nil && *props.EnableIPForwarding}
	var pending armnetwork.ProvisioningState
	for _, config := range props.IPConfigurations {
		addr := singleAddress(config)
		if !addr.IsValid() {
			continue
		}
		if state := config.Properties.ProvisioningState; readyFor.IsValid() &&
			state != nil && *state != armnetwork.ProvisioningStateSucceeded {
			if addr.BitLen() == readyFor.BitLen() {
				pending = *state
			}
			continue
		}
		sub := config.Properties.Subnet
		if sub == nil || sub.ID == nil {
			return route.NIC{}, fmt.Errorf("missing subnet for %s on %s", addr, id)
		}
		subnet, err := resourceID(*sub.ID, subnetType, id.SubscriptionID)
		if err != nil {
			return route.NIC{}, err
		}
		nic.Subnet, nic.Network = strings.ToLower(subnet.Name), subnet.Parent.String()
		nic.AddRange(netip.PrefixFrom(addr, addr.BitLen()).String())
	}
	if pending != "" && !nic.NextHop(readyFor).IsValid() {
		return route.NIC{}, fmt.Errorf("no ready next hop for %s on %s (state %s)",
			readyFor, id, pending)
	}
	return nic, nil
}

func singleAddress(config *armnetwork.InterfaceIPConfiguration) netip.Addr {
	if config == nil || config.Properties == nil || config.Properties.PrivateIPAddress == nil {
		return netip.Addr{}
	}
	ip := config.Properties
	addr, err := netip.ParseAddr(*ip.PrivateIPAddress)
	if err != nil {
		prefix, err := netip.ParsePrefix(*ip.PrivateIPAddress)
		if err != nil || !prefix.IsSingleIP() {
			return netip.Addr{}
		}
		addr = prefix.Addr()
	}
	if bits := ip.PrivateIPAddressPrefixLength; bits != nil && int(*bits) != addr.BitLen() {
		return netip.Addr{}
	}
	return addr
}
