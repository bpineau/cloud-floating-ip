// Package ociip moves reserved service addresses between VNICs in an OCI subnet.
package ociip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

type clients struct {
	compute core.ComputeClient
	network core.VirtualNetworkClient
}

// Plan discovers the reservation, its owner, and an eligible VNIC on the target instance.
// localID is the result of automatic provider detection, if it has already run.
func Plan(ctx context.Context, o route.Options, op route.Operation, localID string,
) (route.Plan, error) {
	if len(o.Tables) > 0 || o.IgnoreMain {
		return route.Plan{}, errors.New("OCI address assignment does not use " +
			"--table or --ignore-main-table")
	}
	if o.Instance != "" && !instanceID.MatchString(o.Instance) {
		return route.Plan{}, errors.New("--instance must be an OCI instance OCID")
	}
	if o.Instance == "" && localID == "" {
		id, err := LocalInstance(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("set --instance to an instance OCID: %w",
				err)
		}
		localID = id
	}
	if o.Instance == "" {
		o.Instance = localID
	}
	api, err := connect(ctx, o.Region, localID != "")
	if err != nil {
		return route.Plan{}, fmt.Errorf("configure OCI clients: %w", err)
	}
	return api.plan(ctx, o, op)
}

func newClients(cfg common.ConfigurationProvider, region string) (clients, error) {
	compute, err := core.NewComputeClientWithConfigurationProvider(cfg)
	if err != nil {
		return clients{}, err
	}
	network, err := core.NewVirtualNetworkClientWithConfigurationProvider(cfg)
	if err != nil {
		return clients{}, err
	}
	if region != "" {
		compute.SetRegion(region)
		network.SetRegion(region)
	}
	return clients{compute, network}, nil
}

func (c *clients) plan(ctx context.Context, o route.Options, op route.Operation,
) (route.Plan, error) {
	vm, err := c.compute.GetInstance(ctx, core.GetInstanceRequest{InstanceId: &o.Instance})
	if err != nil {
		return route.Plan{}, fmt.Errorf("get OCI instance %s: %w", o.Instance, err)
	}
	if value(vm.Id) != o.Instance || value(vm.CompartmentId) == "" {
		return route.Plan{}, errors.New("OCI returned incomplete instance information")
	}
	if op == route.Preempt && vm.LifecycleState != core.InstanceLifecycleStateRunning {
		return route.Plan{}, fmt.Errorf("instance %s must be running", o.Instance)
	}
	nics, err := c.interfaces(ctx, o, vm.CompartmentId)
	if err != nil {
		return route.Plan{}, err
	}
	var target core.Vnic
	var id string
	for _, vnic := range nics {
		match, err := c.lookup(ctx, o.IP, vnic.SubnetId)
		if err != nil {
			return route.Plan{}, err
		}
		if match == "" {
			continue
		}
		if id != "" {
			return route.Plan{}, fmt.Errorf("multiple interfaces match %s. "+
				"select one with --interface or --target-ip", o.IP)
		}
		target, id = vnic, match
	}
	if id == "" {
		return route.Plan{}, fmt.Errorf("no reservation for %s on a matching interface "+
			"of %s. Reserve the address in the target subnet", o.IP, o.Instance)
	}
	return c.reconcile(ctx, o.IP, target, id, op)
}

func (c *clients) interfaces(ctx context.Context, o route.Options, compartment *string,
) ([]core.Vnic, error) {
	req := core.ListVnicAttachmentsRequest{CompartmentId: compartment, InstanceId: &o.Instance}
	var nics []core.Vnic
	for {
		page, err := c.compute.ListVnicAttachments(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("list VNIC attachments for %s: %w", o.Instance, err)
		}
		for _, a := range page.Items {
			if a.LifecycleState != core.VnicAttachmentLifecycleStateAttached ||
				value(a.InstanceId) != o.Instance ||
				o.Interface != "" && value(a.VnicId) != o.Interface {
				continue
			}
			res, err := c.network.GetVnic(ctx, core.GetVnicRequest{VnicId: a.VnicId})
			if err != nil {
				return nil, fmt.Errorf("get VNIC %s: %w", value(a.VnicId), err)
			}
			v := res.Vnic
			if value(v.Id) != value(a.VnicId) || value(v.Id) == "" {
				return nil, errors.New("OCI returned an unexpected VNIC")
			}
			if v.LifecycleState == core.VnicLifecycleStateAvailable &&
				value(v.SubnetId) != "" &&
				(o.Subnet == "" || o.Subnet == *v.SubnetId) &&
				matchesIP(v, o.TargetIP) {
				nics = append(nics, v)
			}
		}
		if page.OpcNextPage == nil {
			return nics, nil
		}
		req.Page = page.OpcNextPage
	}
}

func matchesIP(v core.Vnic, selector netip.Addr) bool {
	if !selector.IsValid() {
		return true
	}
	if selector.String() == value(v.PrivateIp) {
		return true
	}
	for _, raw := range v.Ipv6Addresses {
		if ip, err := netip.ParseAddr(raw); err == nil && ip == selector {
			return true
		}
	}
	return false
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
