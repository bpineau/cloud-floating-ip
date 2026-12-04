package nebiusip

import (
	"context"
	"fmt"
	"net/netip"

	compute "github.com/nebius/gosdk/proto/nebius/compute/v1"
	vpc "github.com/nebius/gosdk/proto/nebius/vpc/v1"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

func address(s string) netip.Addr {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr()
	}
	ip, _ := netip.ParseAddr(s)
	return ip
}

func observed(vm *compute.Instance, name string) *compute.NetworkInterfaceStatus {
	for _, n := range vm.GetStatus().GetNetworkInterfaces() {
		if n.GetName() == name {
			return n
		}
	}
	return nil
}

func (r reservation) target(ctx context.Context, vm *compute.Instance, a *vpc.Allocation,
	o route.Options,
) (endpoint, error) {
	var matches []string
	for _, n := range vm.GetSpec().GetNetworkInterfaces() {
		if n.GetName() == "" || n.GetSubnetId() == "" {
			return endpoint{}, fmt.Errorf("incomplete interface on %s", o.Instance)
		}
		if o.Interface != "" && n.Name != o.Interface ||
			o.Subnet != "" && n.SubnetId != o.Subnet {
			continue
		}
		private := observed(vm, n.Name).GetIpAddress().GetAddress()
		if o.TargetIP.IsValid() && o.TargetIP != address(private) {
			continue
		}
		ok, err := r.eligible(ctx, n.SubnetId, a)
		if err != nil {
			return endpoint{}, err
		}
		if ok {
			matches = append(matches, n.Name)
		}
	}
	if len(matches) != 1 {
		return endpoint{}, fmt.Errorf("found %d eligible interfaces on %s for %s. "+
			"Check --interface, --subnet or --target-ip",
			len(matches), o.Instance, r.ip.Addr())
	}
	return endpoint{o.Instance, matches[0]}, nil
}

func (r reservation) eligible(ctx context.Context, subnet string, a *vpc.Allocation) (bool, error) {
	public := a.GetSpec().GetIpv4Public()
	if id := public.GetSubnetId(); id != "" {
		return id == subnet, nil
	}
	// An allocation from a shared pool can move between subnets that use that pool.
	pool := public.GetPoolId()
	if pool == "" {
		return false, fmt.Errorf("allocation %s has no public pool or subnet", r.id)
	}
	s, err := r.sdk.Services().VPC().V1().Subnet().Get(ctx, &vpc.GetSubnetRequest{Id: subnet})
	if err != nil {
		return false, fmt.Errorf("get subnet %s: %w", subnet, err)
	}
	for _, p := range s.GetStatus().GetIpv4PublicPools() {
		if p.GetPoolId() != pool {
			continue
		}
		for _, cidr := range p.GetCidrs() {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil {
				return false, fmt.Errorf("invalid subnet pool CIDR %q", cidr)
			}
			if prefix.Contains(r.ip.Addr()) {
				return true, nil
			}
		}
	}
	return false, nil
}

func interfaceIndex(vm *compute.Instance, name string) (int, error) {
	for i, n := range vm.GetSpec().GetNetworkInterfaces() {
		if n.GetName() == name {
			return i, nil
		}
	}
	return -1, fmt.Errorf("VM %s no longer has interface %s", vm.GetMetadata().GetId(), name)
}

func ready(vm *compute.Instance, to, from endpoint) (int, error) {
	if vm.GetStatus().GetState() != compute.InstanceStatus_RUNNING {
		return -1, fmt.Errorf("target VM %s must be running", to.vm)
	}
	ip := address(observed(vm, to.nic).GetIpAddress().GetAddress())
	if !ip.Is4() || !ip.IsGlobalUnicast() {
		return -1, fmt.Errorf("no usable private IPv4 on %s of %s", to.nic, to.vm)
	}
	// Compute allows one public IP per VM, even on a VM with several NICs.
	for _, n := range vm.GetSpec().GetNetworkInterfaces() {
		if n.GetPublicIpAddress() != nil && (endpoint{to.vm, n.GetName()}) != from {
			return -1, fmt.Errorf("VM %s already has a public IP on %s", to.vm,
				n.GetName())
		}
	}
	for _, n := range vm.GetStatus().GetNetworkInterfaces() {
		if n.GetPublicIpAddress() != nil && (endpoint{to.vm, n.GetName()}) != from {
			return -1, fmt.Errorf("VM %s already has a public IP on %s", to.vm,
				n.GetName())
		}
	}
	return interfaceIndex(vm, to.nic)
}

// source verifies the assignment against both the configured and observed VM interface.
// A static IP created with the VM may have no allocation ID yet in its specification.
func (r reservation) source(vm *compute.Instance, from endpoint, a *vpc.Allocation) (int, error) {
	if vm.GetMetadata().GetParentId() != r.project {
		return -1, fmt.Errorf("source VM %s belongs to another project", from.vm)
	}
	i, err := interfaceIndex(vm, from.nic)
	if err != nil {
		return -1, err
	}
	want := vm.Spec.NetworkInterfaces[i].GetPublicIpAddress()
	got := observed(vm, from.nic).GetPublicIpAddress()
	if want == nil || got.GetAllocationId() != r.id ||
		address(got.GetAddress()) != r.ip.Addr() ||
		want.GetAllocationId() != "" && want.GetAllocationId() != r.id {
		return -1, fmt.Errorf("VM %s does not confirm allocation %s on %s",
			from.vm, r.id, from.nic)
	}
	if !a.GetStatus().GetStatic() && (!want.Static || !got.Static) {
		return -1, fmt.Errorf("%s is dynamic. Reserve a static public IPv4 address",
			r.ip.Addr())
	}
	return i, nil
}
