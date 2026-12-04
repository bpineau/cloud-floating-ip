package nebiusip

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/nebius/gosdk"
	"github.com/nebius/gosdk/conn"
	"github.com/nebius/gosdk/proto/fieldmask/grpcheader"
	"github.com/nebius/gosdk/proto/fieldmask/protobuf"
	common "github.com/nebius/gosdk/proto/nebius/common/v1"
	compute "github.com/nebius/gosdk/proto/nebius/compute/v1"
	vpc "github.com/nebius/gosdk/proto/nebius/vpc/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const addr = "203.0.113.8"

type computeServer struct {
	compute.UnimplementedInstanceServiceServer
	vms        map[string]*compute.Instance
	allocation *vpc.Allocation
	failAttach bool
	lag        bool
	previous   *vpc.Allocation
	async      bool
	writes     []string
}

type vpcServer struct {
	vpc.UnimplementedAllocationServiceServer
	backend *computeServer
}

type subnetServer struct {
	vpc.UnimplementedSubnetServiceServer
}

func (subnetServer) Get(_ context.Context, req *vpc.GetSubnetRequest,
) (*vpc.Subnet, error) {
	cidr := "203.0.113.0/25"
	if req.Id != "subnet" {
		cidr = "203.0.113.128/25"
	}
	return &vpc.Subnet{Status: &vpc.SubnetStatus{Ipv4PublicPools: []*vpc.SubnetStatusPool{
		{PoolId: "shared", Cidrs: []string{cidr}},
	}}}, nil
}

func (s *vpcServer) List(_ context.Context, req *vpc.ListAllocationsRequest,
) (*vpc.ListAllocationsResponse, error) {
	if req.ParentId != "project-test" {
		return nil, status.Error(codes.InvalidArgument, "expected target project")
	}
	if req.PageToken == "" {
		return &vpc.ListAllocationsResponse{NextPageToken: "page2"}, nil
	}
	return &vpc.ListAllocationsResponse{Items: []*vpc.Allocation{s.backend.allocation}}, nil
}

func (s *vpcServer) Get(_ context.Context, req *vpc.GetAllocationRequest,
) (*vpc.Allocation, error) {
	if req.Id != s.backend.allocation.Metadata.Id {
		return nil, status.Error(codes.NotFound, "unknown allocation")
	}
	if s.backend.previous != nil {
		a := s.backend.previous
		s.backend.previous = nil
		return a, nil
	}
	return s.backend.allocation, nil
}

func (s *computeServer) Get(_ context.Context, req *compute.GetInstanceRequest,
) (*compute.Instance, error) {
	if vm := s.vms[req.Id]; vm != nil {
		return vm, nil
	}
	return nil, status.Error(codes.NotFound, "unknown VM")
}

func (s *computeServer) Update(ctx context.Context, req *compute.UpdateInstanceRequest,
) (*common.Operation, error) {
	vm := s.vms[req.GetMetadata().GetId()]
	if vm == nil || req.Metadata.ResourceVersion != vm.Metadata.ResourceVersion {
		return nil, status.Error(codes.Aborted, "stale resource version")
	}
	if vm.Metadata.Id == "target" && s.failAttach {
		return nil, status.Error(codes.FailedPrecondition, "attachment failed")
	}
	if s.async {
		return &common.Operation{Id: "pending", CreatedAt: timestamppb.Now()}, nil
	}
	mask, err := grpcheader.GetResetMaskFromIncomingContext(ctx)
	if err != nil {
		return nil, err
	}
	old := vm.Spec.NetworkInterfaces[1].PublicIpAddress
	if err := protobuf.PatchWithResetMask(vm, req, mask); err != nil {
		return nil, err
	}
	p := vm.Spec.NetworkInterfaces[1].PublicIpAddress
	if s.lag && (p == nil || old == nil) {
		s.previous = proto.CloneOf(s.allocation)
	}
	switch {
	case p == nil:
		if old.GetAllocationId() != "allocation" || !old.GetStatic() {
			return nil, status.Error(codes.FailedPrecondition, "reservation lost")
		}
		s.writes = append(s.writes, "detach "+vm.Metadata.Id)
		s.allocation.Status.Assignment = nil
		s.allocation.Status.State = vpc.AllocationStatus_ALLOCATED
		vm.Status.NetworkInterfaces[1].PublicIpAddress = nil
	case p.GetAllocationId() == "allocation" && p.GetStatic():
		event := "attach "
		if old != nil {
			event = "pin "
		}
		s.writes = append(s.writes, event+vm.Metadata.Id)
		s.allocation.Status.Static = true
		s.allocation.Status.State = vpc.AllocationStatus_ASSIGNED
		s.allocation.Status.Assignment = owner(vm.Metadata.Id)
		vm.Status.NetworkInterfaces[1].PublicIpAddress = &compute.PublicIPAddressStatus{
			AllocationId: "allocation", Address: addr + "/32", Static: true}
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid allocation")
	}
	vm.Metadata.ResourceVersion++
	return &common.Operation{Id: "op", CreatedAt: timestamppb.Now(),
		FinishedAt: timestamppb.Now(), Status: status.New(codes.OK, "").Proto()}, nil
}

type failedOperation struct {
	common.UnimplementedOperationServiceServer
}

func (failedOperation) Get(_ context.Context, req *common.GetOperationRequest,
) (*common.Operation, error) {
	return &common.Operation{Id: req.Id, CreatedAt: timestamppb.Now(),
		FinishedAt: timestamppb.Now(),
		Status:     status.New(codes.Aborted, "concurrent update").Proto()}, nil
}

func owner(id string) *vpc.Assignment {
	return &vpc.Assignment{Type: &vpc.Assignment_NetworkInterface{
		NetworkInterface: &vpc.NetworkInterfaceAssignment{InstanceId: id,
			Name: "eth1", Type: vpc.NetworkInterfaceAssignment_PUBLIC}}}
}

func setup(t *testing.T) (*gosdk.SDK, *computeServer, route.Options) {
	t.Helper()
	a := &vpc.Allocation{Metadata: &common.ResourceMetadata{Id: "allocation",
		ParentId: "project-test"}, Spec: &vpc.AllocationSpec{
		IpSpec: &vpc.AllocationSpec_Ipv4Public{Ipv4Public: &vpc.IPv4PublicAllocationSpec{
			Pool: &vpc.IPv4PublicAllocationSpec_SubnetId{SubnetId: "subnet"},
		}}}, Status: &vpc.AllocationStatus{State: vpc.AllocationStatus_ASSIGNED,
		Details:    &vpc.AllocationDetails{AllocatedCidr: addr + "/32", SubnetId: "subnet"},
		Assignment: owner("source")}}
	s := &computeServer{allocation: a, vms: map[string]*compute.Instance{}}
	for _, id := range []string{"source", "target"} {
		nics := []*compute.NetworkInterfaceSpec{
			{Name: "eth0", SubnetId: "other"}, {Name: "eth1", SubnetId: "subnet"},
		}
		statuses := []*compute.NetworkInterfaceStatus{
			{Name: "eth0"},
			{Name: "eth1", IpAddress: &compute.IPAddressStatus{Address: "10.0.0.5/32"}},
		}
		s.vms[id] = &compute.Instance{
			Metadata: &common.ResourceMetadata{Id: id, ParentId: "project-test",
				Name: id, ResourceVersion: 12,
				Labels: map[string]string{"app": "worker"}},
			Spec: &compute.InstanceSpec{NetworkInterfaces: nics},
			Status: &compute.InstanceStatus{State: compute.InstanceStatus_RUNNING,
				NetworkInterfaces: statuses},
		}
	}
	src := s.vms["source"]
	src.Spec.NetworkInterfaces[1].PublicIpAddress = &compute.PublicIPAddress{Static: true}
	src.Status.NetworkInterfaces[1].PublicIpAddress = &compute.PublicIPAddressStatus{
		Static: true, AllocationId: "allocation", Address: addr + "/32",
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	compute.RegisterInstanceServiceServer(server, s)
	vpc.RegisterAllocationServiceServer(server, &vpcServer{backend: s})
	common.RegisterOperationServiceServer(server, failedOperation{})
	vpc.RegisterSubnetServiceServer(server, subnetServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	sdk, err := gosdk.New(t.Context(), gosdk.WithResolvers(
		conn.NewConstantResolver(conn.Address(listener.Addr().String()))),
		gosdk.WithDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdk.Close() })
	return sdk, s, route.Options{IP: netip.MustParseAddr(addr), Instance: "target",
		Interface: "eth1"}
}

func TestHandover(t *testing.T) {
	sdk, s, o := setup(t)
	apply := func(op route.Operation, dry bool) error {
		p, err := plan(t.Context(), sdk, o, op)
		if err != nil {
			return err
		}
		return p.Apply(t.Context(), io.Discard, dry)
	}
	p, err := plan(t.Context(), sdk, o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	var preview bytes.Buffer
	if err := p.Apply(t.Context(), &preview, true); err != nil || len(s.writes) != 0 ||
		!strings.Contains(preview.String(), addr) {
		t.Fatalf("preview %q, writes %v, error %v", &preview, s.writes, err)
	}
	s.failAttach = true
	if err := apply(route.Preempt, false); err == nil ||
		!slices.Equal(s.writes, []string{"pin source", "detach source"}) {
		t.Fatalf("failed handover: %v, %v", s.writes, err)
	}
	s.failAttach = false
	for _, op := range []route.Operation{route.Preempt, route.Preempt, route.Status} {
		if err := apply(op, false); err != nil {
			t.Fatal(err)
		}
	}
	p, err = plan(t.Context(), sdk, o, route.Status)
	if err != nil || !p.Primary {
		t.Fatalf("status: %+v, %v", p, err)
	}
	o.Instance = "source"
	for range 2 {
		if err := apply(route.Destroy, false); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"pin source", "detach source", "attach target", "detach target"}
	if !slices.Equal(s.writes, want) {
		t.Fatalf("unexpected writes: %v", s.writes)
	}
	for _, vm := range s.vms {
		if vm.Metadata.Labels["app"] != "worker" ||
			vm.Spec.NetworkInterfaces[0].SubnetId != "other" {
			t.Fatal("unrelated VM settings changed")
		}
	}
}

func TestUnsafeHandover(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*computeServer)
	}{
		{"occupied target", func(s *computeServer) {
			s.vms["target"].Spec.NetworkInterfaces[1].PublicIpAddress =
				&compute.PublicIPAddress{}
		}},
		{"another NIC has a public IP", func(s *computeServer) {
			s.vms["target"].Status.NetworkInterfaces[0].PublicIpAddress =
				&compute.PublicIPAddressStatus{Address: "203.0.113.99/32"}
		}},
		{"stopped target", func(s *computeServer) {
			s.vms["target"].Status.State = compute.InstanceStatus_STOPPED
		}},
		{"wrong subnet", func(s *computeServer) {
			s.vms["target"].Spec.NetworkInterfaces[1].SubnetId = "elsewhere"
		}},
		{"dynamic IP", func(s *computeServer) {
			s.vms["source"].Spec.NetworkInterfaces[1].PublicIpAddress.Static = false
		}},
		{"stale source", func(s *computeServer) {
			nic := s.vms["source"].Status.NetworkInterfaces[1]
			nic.PublicIpAddress.AllocationId = "other"
		}},
		{"source in another project", func(s *computeServer) {
			s.vms["source"].Metadata.ParentId = "other"
		}},
		{"load balancer", func(s *computeServer) {
			lb := &vpc.Assignment_LoadBalancer{
				LoadBalancer: &vpc.LoadBalancerAssignment{Id: "lb"}}
			s.allocation.Status.Assignment = &vpc.Assignment{Type: lb}
		}},
		{"no allocation metadata", func(s *computeServer) { s.allocation.Metadata = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdk, s, o := setup(t)
			tc.change(s)
			if _, err := plan(t.Context(), sdk, o, route.Preempt); err == nil {
				t.Fatal("accepted unsafe handover")
			}
		})
	}
}

func TestTargetChangesBeforeDetach(t *testing.T) {
	sdk, s, o := setup(t)
	p, err := plan(t.Context(), sdk, o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	s.vms["target"].Status.State = compute.InstanceStatus_STOPPED
	if err := p.Apply(t.Context(), io.Discard, false); err == nil || len(s.writes) != 0 {
		t.Fatalf("changed source after target stopped: writes %v, error %v", s.writes, err)
	}
}

func TestMissingTargetAddressKeepsSourceAssignment(t *testing.T) {
	sdk, s, o := setup(t)
	p, err := plan(t.Context(), sdk, o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	s.vms["target"].Status.NetworkInterfaces[1].IpAddress = nil
	if err := p.Apply(t.Context(), io.Discard, false); err == nil || len(s.writes) != 0 {
		t.Fatalf("target without a private IPv4: writes %v, error %v", s.writes, err)
	}
}

func TestDependentAllocation(t *testing.T) {
	sdk, s, o := setup(t)
	pub := s.vms["source"].Spec.NetworkInterfaces[1].PublicIpAddress
	pub.Allocation = &compute.PublicIPAddress_AllocationId{AllocationId: "allocation"}
	p, err := plan(t.Context(), sdk, o, route.Destroy)
	if err == nil {
		err = p.Apply(t.Context(), io.Discard, false)
	}
	if err == nil || len(s.writes) != 0 {
		t.Fatalf("detached a dependent allocation: writes %v, error %v", s.writes, err)
	}
}

func TestSharedPool(t *testing.T) {
	sdk, s, o := setup(t)
	s.allocation.Spec.GetIpv4Public().Pool = &vpc.IPv4PublicAllocationSpec_PoolId{
		PoolId: "shared"}
	o.Interface = ""
	if _, err := plan(t.Context(), sdk, o, route.Preempt); err != nil {
		t.Fatal(err)
	}
	o.TargetIP = netip.MustParseAddr("10.0.0.5")
	if _, err := plan(t.Context(), sdk, o, route.Preempt); err != nil {
		t.Fatal(err)
	}
	o.TargetIP = netip.Addr{}
	o.Subnet = "other"
	if _, err := plan(t.Context(), sdk, o, route.Preempt); err == nil {
		t.Fatal("accepted a subnet whose pool range excludes the allocation")
	}
}

func TestDelayedAllocationStatus(t *testing.T) {
	sdk, s, o := setup(t)
	s.lag = true
	p, err := plan(t.Context(), sdk, o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err != nil {
		t.Fatal(err)
	}
	binding := s.allocation.Status.GetAssignment().GetNetworkInterface()
	if got := binding.GetInstanceId(); got != "target" {
		t.Fatalf("final owner: %q", got)
	}
}

func TestFailedOperation(t *testing.T) {
	sdk, s, o := setup(t)
	s.async = true
	p, err := plan(t.Context(), sdk, o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Apply(t.Context(), io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "concurrent update") || len(s.writes) != 0 {
		t.Fatalf("failed pin: %v, %v", err, s.writes)
	}
}
