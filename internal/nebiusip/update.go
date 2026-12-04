package nebiusip

import (
	"context"
	"fmt"
	"strconv"

	"github.com/nebius/gosdk/proto/fieldmask/grpcheader"
	"github.com/nebius/gosdk/proto/fieldmask/mask"
	common "github.com/nebius/gosdk/proto/nebius/common/v1"
	compute "github.com/nebius/gosdk/proto/nebius/compute/v1"
	vpc "github.com/nebius/gosdk/proto/nebius/vpc/v1"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

func (r reservation) pinned() *compute.PublicIPAddress {
	return &compute.PublicIPAddress{Static: true,
		Allocation: &compute.PublicIPAddress_AllocationId{AllocationId: r.id}}
}

func (r reservation) isPinned(p *compute.PublicIPAddress) bool {
	return p.GetAllocationId() == r.id && p.GetStatic()
}

func (r reservation) detach(ctx context.Context, from endpoint) error {
	// Pinning and detaching are separate versioned writes. Re-read the VM and
	// allocation between them so a concurrent change cannot detach another IP.
	for attempt := 0; attempt < 2; attempt++ {
		a, err := r.current(ctx, from)
		if err != nil {
			return err
		}
		vm, err := getVM(ctx, r.sdk, from.vm)
		if err != nil {
			return err
		}
		i, err := r.source(vm, from, a)
		if err != nil {
			return err
		}
		public := vm.Spec.NetworkInterfaces[i].PublicIpAddress
		if r.isPinned(public) {
			if !a.GetStatus().GetStatic() {
				return fmt.Errorf("VPC has not confirmed that allocation %s "+
					"will survive detachment", r.id)
			}
			if err := r.update(ctx, vm, i, nil); err != nil {
				return err
			}
			return r.confirm(ctx, from, endpoint{})
		}
		if attempt == 0 {
			if err := r.update(ctx, vm, i, r.pinned()); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("VM %s did not pin allocation %s", from.vm, r.id)
}

func (r reservation) attach(ctx context.Context, to endpoint, o route.Options) error {
	a, err := r.current(ctx, endpoint{})
	if err != nil {
		return err
	}
	vm, i, err := r.destination(ctx, to, endpoint{}, a, o)
	if err != nil {
		return err
	}
	if err := r.update(ctx, vm, i, r.pinned()); err != nil {
		return err
	}
	return r.confirm(ctx, endpoint{}, to)
}

func (r reservation) destination(ctx context.Context, to, from endpoint, a *vpc.Allocation,
	o route.Options,
) (*compute.Instance, int, error) {
	vm, err := getVM(ctx, r.sdk, to.vm)
	if err != nil {
		return nil, -1, err
	}
	got, err := r.target(ctx, vm, a, o)
	if err != nil {
		return nil, -1, err
	}
	if vm.Metadata.ParentId != r.project || got != to {
		return nil, -1, fmt.Errorf("target interface or project changed on %s", to.vm)
	}
	i, err := ready(vm, to, from)
	return vm, i, err
}

func (r reservation) update(ctx context.Context, vm *compute.Instance, index int,
	public *compute.PublicIPAddress,
) error {
	m := vm.Metadata
	if m.ResourceVersion <= 0 {
		return fmt.Errorf("missing resource version for %s", m.Id)
	}
	// Nebius truncates repeated fields to the supplied length. Send every interface
	// name in order and explicitly reset only the selected public address.
	nics := make([]*compute.NetworkInterfaceSpec, len(vm.Spec.NetworkInterfaces))
	for i, n := range vm.Spec.NetworkInterfaces {
		nics[i] = &compute.NetworkInterfaceSpec{Name: n.GetName()}
	}
	nics[index].PublicIpAddress = public
	path := mask.NewFieldPath("spec", "network_interfaces", mask.FieldKey(strconv.Itoa(index)),
		"public_ip_address")
	ctx, err := grpcheader.AddResetMaskToOutgoingContext(ctx, path.ToMask())
	if err != nil {
		return err
	}
	req := &compute.UpdateInstanceRequest{
		Metadata: &common.ResourceMetadata{Id: m.Id, ResourceVersion: m.ResourceVersion},
		Spec:     &compute.InstanceSpec{NetworkInterfaces: nics},
	}
	op, err := r.sdk.Services().Compute().V1().Instance().Update(ctx, req)
	if err != nil {
		return err
	}
	_, err = op.Wait(ctx)
	return err
}
