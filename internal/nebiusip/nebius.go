// Package nebiusip moves reserved public IPv4 addresses between Nebius VMs.
package nebiusip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/nebius/gosdk"
	"github.com/nebius/gosdk/config/reader"
	compute "github.com/nebius/gosdk/proto/nebius/compute/v1"
	vpc "github.com/nebius/gosdk/proto/nebius/vpc/v1"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

// Plan discovers the allocation and the interfaces involved in a handover.
func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if !o.IP.Is4() || o.IP.IsPrivate() {
		return route.Plan{}, errors.New("--ip must be a reserved public IPv4 on Nebius")
	}
	if o.TargetIP.Is6() {
		return route.Plan{}, errors.New("use the interface's private IPv4 for --target-ip")
	}
	if o.IgnoreMain || len(o.Tables) != 0 || o.Project != "" || o.Region != "" || o.Zone != "" {
		return route.Plan{}, errors.New("the VM identifies the Nebius project. Omit " +
			"--table, --ignore-main-table, --project, --region and --zone")
	}
	if o.Instance == "" {
		id, err := LocalInstance(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("set --instance to a Nebius VM ID: %w", err)
		}
		o.Instance = id
	}
	if !instanceID.MatchString(o.Instance) {
		return route.Plan{}, errors.New("--instance must be a Nebius computeinstance- ID")
	}

	auth := gosdk.WithConfigReader(reader.NewConfigReader(reader.WithoutBrowserOpen()))
	if token := os.Getenv("NEBIUS_IAM_TOKEN"); token != "" {
		auth = gosdk.WithCredentials(gosdk.IAMToken(token))
	}
	sdk, err := gosdk.New(ctx, auth, gosdk.WithUserAgentPrefix("cloud-floating-ip"))
	if err != nil {
		return route.Plan{}, fmt.Errorf("initialize Nebius SDK: %w", err)
	}
	// The plan uses the same connections through Apply. The command owns the context.
	context.AfterFunc(ctx, func() { _ = sdk.Close() })
	return plan(ctx, sdk, o, op)
}

type endpoint struct{ vm, nic string }

type reservation struct {
	sdk         *gosdk.SDK
	project, id string
	ip          netip.Prefix
}

func getVM(ctx context.Context, sdk *gosdk.SDK, id string) (*compute.Instance, error) {
	vm, err := sdk.Services().Compute().V1().Instance().Get(ctx,
		&compute.GetInstanceRequest{Id: id})
	if err != nil {
		return nil, fmt.Errorf("get VM %s: %w", id, err)
	}
	m := vm.GetMetadata()
	if m.GetId() != id || m.GetParentId() == "" || vm.GetSpec() == nil {
		return nil, fmt.Errorf("incomplete response for VM %s", id)
	}
	return vm, nil
}

func plan(ctx context.Context, sdk *gosdk.SDK, o route.Options, op route.Operation,
) (route.Plan, error) {
	vm, err := getVM(ctx, sdk, o.Instance)
	if err != nil {
		return route.Plan{}, err
	}
	r := reservation{sdk: sdk, project: vm.Metadata.ParentId, ip: o.Destination()}
	a, err := r.find(ctx)
	if err != nil {
		return route.Plan{}, err
	}
	r.id = a.GetMetadata().GetId()
	from, err := r.owner(a)
	if err != nil {
		return route.Plan{}, err
	}
	to, err := r.target(ctx, vm, a, o)
	if err != nil {
		return route.Plan{}, err
	}
	p := route.Plan{Primary: from == to}
	if op == route.Preempt {
		if _, err := ready(vm, to, from); err != nil {
			return route.Plan{}, err
		}
	}
	sourceAction := "detach"
	if from != (endpoint{}) {
		// Check the VM's view too. An automatically allocated static IP needs to
		// be explicitly pinned to its allocation before removing it from the VM.
		source := vm
		if from.vm != o.Instance {
			source, err = getVM(ctx, sdk, from.vm)
			if err != nil {
				return route.Plan{}, err
			}
		}
		i, err := r.source(source, from, a)
		if err != nil {
			return route.Plan{}, err
		}
		if !r.isPinned(source.Spec.NetworkInterfaces[i].PublicIpAddress) {
			sourceAction = "pin and detach"
		}
	}
	if op == route.Status || op == route.Preempt && p.Primary {
		return p, nil
	}
	if from != (endpoint{}) {
		label := fmt.Sprintf("%s %s from %s on %s", sourceAction, o.IP, from.nic, from.vm)
		p.Add(label, func(ctx context.Context) error {
			if op == route.Preempt {
				if _, _, err := r.destination(ctx, to, from, a, o); err != nil {
					return err
				}
			}
			return r.detach(ctx, from)
		})
	}
	if op == route.Preempt {
		p.Add(fmt.Sprintf("attach %s to %s on %s", o.IP, to.nic, to.vm),
			func(ctx context.Context) error { return r.attach(ctx, to, o) })
	}
	return p, nil
}

func (r reservation) find(ctx context.Context) (*vpc.Allocation, error) {
	api := r.sdk.Services().VPC().V1().Allocation()
	req := &vpc.ListAllocationsRequest{ParentId: r.project}
	var found *vpc.Allocation
	for a, err := range api.Filter(ctx, req) {
		if err != nil {
			return nil, fmt.Errorf("list public IP allocations: %w", err)
		}
		if a.GetSpec().GetIpv4Public() == nil ||
			a.GetStatus().GetDetails().GetAllocatedCidr() != r.ip.String() {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("multiple allocations for %s", r.ip)
		}
		found = a
	}
	if found == nil {
		return nil, fmt.Errorf("no public IPv4 allocation for %s in %s",
			r.ip.Addr(), r.project)
	}
	return found, nil
}

func (r reservation) owner(a *vpc.Allocation) (endpoint, error) {
	m, s := a.GetMetadata(), a.GetStatus()
	if m.GetId() == "" || m.GetId() != r.id || m.GetParentId() != r.project ||
		a.GetSpec().GetIpv4Public() == nil ||
		s.GetDetails().GetAllocatedCidr() != r.ip.String() {
		return endpoint{}, errors.New("unexpected public IPv4 allocation")
	}
	if s.State == vpc.AllocationStatus_ALLOCATED && s.Assignment == nil && s.Static {
		return endpoint{}, nil
	}
	n := s.GetAssignment().GetNetworkInterface()
	if s.State != vpc.AllocationStatus_ASSIGNED ||
		n.GetType() != vpc.NetworkInterfaceAssignment_PUBLIC ||
		n.GetInstanceId() == "" || n.GetName() == "" {
		return endpoint{}, fmt.Errorf("allocation %s has no usable public VM "+
			"assignment (%s)", r.id, s.State)
	}
	return endpoint{n.InstanceId, n.Name}, nil
}

func (r reservation) read(ctx context.Context) (*vpc.Allocation, endpoint, error) {
	a, err := r.sdk.Services().VPC().V1().Allocation().Get(ctx,
		&vpc.GetAllocationRequest{Id: r.id})
	if err != nil {
		return nil, endpoint{}, fmt.Errorf("get allocation %s: %w", r.id, err)
	}
	got, err := r.owner(a)
	return a, got, err
}

func (r reservation) current(ctx context.Context, want endpoint) (*vpc.Allocation, error) {
	a, got, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	if got != want {
		return nil, fmt.Errorf("assignment of %s changed. Check status and retry",
			r.ip.Addr())
	}
	return a, nil
}

// Compute can finish an update before VPC reports the new owner.
func (r reservation) confirm(ctx context.Context, from, to endpoint) error {
	for {
		_, got, err := r.read(ctx)
		if err != nil {
			return err
		}
		if got == to {
			return nil
		}
		if got != from {
			return fmt.Errorf("unexpected owner of %s after the update", r.ip.Addr())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
