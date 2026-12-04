// Package aliroute manages host routes in Alibaba Cloud vSwitch route tables.
package aliroute

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	ecs "github.com/alibabacloud-go/ecs-20140526/v7/client"
	"github.com/alibabacloud-go/tea/dara"
	vpc "github.com/alibabacloud-go/vpc-20160428/v7/client"
	"github.com/aliyun/credentials-go/credentials"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

var (
	regionID   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	instanceID = regexp.MustCompile(`^i-[A-Za-z0-9]+$`)
)

type clients struct {
	ecs *ecs.Client
	vpc *vpc.Client
}

func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if o.IgnoreMain {
		return route.Plan{}, errors.New("--ignore-main-table applies only to AWS")
	}
	if o.Instance != "" && !instanceID.MatchString(o.Instance) {
		return route.Plan{}, errors.New("--instance must be an ECS instance ID (i-...)")
	}
	if o.Region != "" && !regionID.MatchString(o.Region) {
		return route.Plan{}, fmt.Errorf("invalid Alibaba Cloud --region %q", o.Region)
	}
	if o.Instance == "" || o.Region == "" {
		id, region, err := LocalInstance(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("ECS discovery failed: %w. "+
				"Set --instance and --region", err)
		}
		if o.Instance == "" {
			o.Instance = id
		}
		if o.Region == "" {
			o.Region = region
		}
	}
	cred, err := credentials.NewCredential(nil)
	if err != nil {
		return route.Plan{}, err
	}
	api, err := newClients(&openapi.Config{
		Credential: commandCredential{cred, ctx}, RegionId: &o.Region,
	})
	if err != nil {
		return route.Plan{}, err
	}
	return api.plan(ctx, o, op)
}

// The SDK retrieves credentials without passing the API request's context.
type commandCredential struct {
	credentials.Credential
	ctx context.Context
}

func (c commandCredential) GetCredential() (*credentials.CredentialModel, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		model *credentials.CredentialModel
		err   error
	}
	done := make(chan result, 1)
	go func() {
		model, err := c.Credential.GetCredential()
		done <- result{model, err}
	}()
	select {
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	case r := <-done:
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		return r.model, r.err
	}
}

func newClients(cfg *openapi.Config) (*clients, error) {
	compute, err := ecs.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	network, err := vpc.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &clients{compute, network}, nil
}

func (c *clients) plan(ctx context.Context, o route.Options, op route.Operation,
) (route.Plan, error) {
	nic, target, err := c.target(ctx, o, op)
	if err != nil {
		return route.Plan{}, err
	}
	tables, err := c.tables(ctx, nic.Network, o)
	if err != nil {
		return route.Plan{}, err
	}
	p := route.Plan{Primary: true}
	for _, table := range tables {
		r := hostRoute{c.vpc, o.Region, table, o.Destination(), target}
		if err := r.reconcile(ctx, &p, op); err != nil {
			return route.Plan{}, fmt.Errorf("route table %s: %w", table, err)
		}
	}
	return p, nil
}

type hop struct{ kind, id string }

func (c *clients) target(ctx context.Context, o route.Options, op route.Operation,
) (route.NIC, hop, error) {
	vm, err := c.ecs.DescribeInstancesWithContext(ctx, &ecs.DescribeInstancesRequest{
		RegionId: &o.Region, InstanceIds: dara.String(fmt.Sprintf("[%q]", o.Instance)),
	}, &dara.RuntimeOptions{})
	if err != nil {
		return route.NIC{}, hop{}, fmt.Errorf("get ECS instance %s: %w", o.Instance, err)
	}
	if vm.Body == nil || vm.Body.Instances == nil || len(vm.Body.Instances.Instance) != 1 {
		return route.NIC{}, hop{}, fmt.Errorf("expected one ECS instance %s", o.Instance)
	}
	instance := vm.Body.Instances.Instance[0]
	if instance == nil || dara.StringValue(instance.InstanceId) != o.Instance {
		return route.NIC{}, hop{}, fmt.Errorf("missing ECS instance %s", o.Instance)
	}
	if op == route.Preempt && dara.StringValue(instance.Status) != "Running" {
		return route.NIC{}, hop{}, fmt.Errorf("ECS instance %s must be running", o.Instance)
	}
	req := &ecs.DescribeNetworkInterfacesRequest{RegionId: &o.Region,
		InstanceId: &o.Instance, MaxResults: dara.Int32(100)}
	var nics []route.NIC
	sources := make(map[string]*eniInfo)
	for {
		res, err := c.ecs.DescribeNetworkInterfacesWithContext(ctx, req,
			&dara.RuntimeOptions{})
		if err != nil {
			return route.NIC{}, hop{}, fmt.Errorf("list ENIs: %w", err)
		}
		if res.Body == nil || res.Body.NetworkInterfaceSets == nil {
			return route.NIC{}, hop{}, errors.New("missing ECS network interfaces")
		}
		for _, eni := range res.Body.NetworkInterfaceSets.NetworkInterfaceSet {
			if eni == nil || dara.StringValue(eni.InstanceId) != o.Instance ||
				dara.StringValue(eni.Status) != "InUse" {
				continue
			}
			kind := dara.StringValue(eni.Type)
			if kind != "Primary" && kind != "Secondary" {
				continue
			}
			nic := candidate(eni)
			if nic.Name == "" || nic.Network == "" || nic.Subnet == "" {
				return route.NIC{}, hop{}, errors.New("incomplete ENI")
			}
			sources[nic.Name] = eni
			nics = append(nics, nic)
		}
		if dara.StringValue(res.Body.NextToken) == "" {
			break
		}
		req.NextToken = res.Body.NextToken
	}
	nic, err := o.Select(nics)
	if err != nil {
		return route.NIC{}, hop{}, err
	}
	eni := sources[nic.Name]
	if op == route.Preempt {
		if !nic.CanForward {
			return route.NIC{}, hop{}, fmt.Errorf("disable source/destination checks "+
				"on %s", nic.Name)
		}
		if o.IP.Is6() && !hasSingleIPv6(eni) {
			return route.NIC{}, hop{}, fmt.Errorf("IPv6 next hop %s needs exactly one "+
				"assigned IPv6 address", nic.Name)
		}
	}
	if dara.StringValue(eni.Type) == "Primary" {
		return nic, hop{"Instance", o.Instance}, nil
	}
	return nic, hop{"NetworkInterface", nic.Name}, nil
}

type eniInfo = ecs.DescribeNetworkInterfacesResponseBodyNetworkInterfaceSetsNetworkInterfaceSet

func hasSingleIPv6(eni *eniInfo) bool {
	if eni.Ipv6Sets == nil || len(eni.Ipv6Sets.Ipv6Set) != 1 || eni.Ipv6Sets.Ipv6Set[0] == nil {
		return false
	}
	ip, err := netip.ParseAddr(dara.StringValue(eni.Ipv6Sets.Ipv6Set[0].Ipv6Address))
	return err == nil && ip.Is6() && !ip.Is4In6() && ip.IsGlobalUnicast() && ip.Zone() == ""
}

func candidate(eni *eniInfo) route.NIC {
	nic := route.NIC{
		Name:       dara.StringValue(eni.NetworkInterfaceId),
		Network:    dara.StringValue(eni.VpcId),
		Subnet:     dara.StringValue(eni.VSwitchId),
		CanForward: eni.SourceDestCheck != nil && !*eni.SourceDestCheck,
	}
	nic.AddRange(dara.StringValue(eni.PrivateIpAddress) + "/32")
	if eni.PrivateIpSets != nil {
		for _, a := range eni.PrivateIpSets.PrivateIpSet {
			if a != nil {
				nic.AddRange(dara.StringValue(a.PrivateIpAddress) + "/32")
			}
		}
	}
	if eni.Ipv6Sets != nil {
		for _, a := range eni.Ipv6Sets.Ipv6Set {
			if a != nil {
				nic.AddRange(dara.StringValue(a.Ipv6Address) + "/128")
			}
		}
	}
	if eni.Ipv4PrefixSets != nil {
		for _, p := range eni.Ipv4PrefixSets.Ipv4PrefixSet {
			if p != nil {
				nic.AddRange(dara.StringValue(p.Ipv4Prefix))
			}
		}
	}
	if eni.Ipv6PrefixSets != nil {
		for _, p := range eni.Ipv6PrefixSets.Ipv6PrefixSet {
			if p != nil {
				nic.AddRange(dara.StringValue(p.Ipv6Prefix))
			}
		}
	}
	return nic
}

func (c *clients) tables(ctx context.Context, network string, o route.Options) ([]string, error) {
	req := &vpc.DescribeRouteTableListRequest{RegionId: &o.Region, VpcId: &network,
		PageSize: dara.Int32(50)}
	var selected []string
	var seen int
	for page := int32(1); ; page++ {
		req.PageNumber = &page
		res, err := c.vpc.DescribeRouteTableListWithContext(ctx, req,
			&dara.RuntimeOptions{})
		if err != nil {
			return nil, fmt.Errorf("list vSwitch route tables for %s: %w", network, err)
		}
		if res.Body == nil || res.Body.RouterTableList == nil ||
			res.Body.TotalCount == nil {
			return nil, errors.New("incomplete VPC route table list")
		}
		items := res.Body.RouterTableList.RouterTableListType
		for _, t := range items {
			if t == nil || dara.StringValue(t.VpcId) != network ||
				dara.StringValue(t.AssociateType) != "VSwitch" ||
				t.VSwitchIds == nil || len(t.VSwitchIds.VSwitchId) == 0 {
				continue
			}
			id := dara.StringValue(t.RouteTableId)
			if id == "" || len(o.Tables) > 0 && !slices.Contains(o.Tables, id) {
				continue
			}
			if state := dara.StringValue(t.Status); state != "Available" {
				return nil, fmt.Errorf("route table %s is %s", id, state)
			}
			selected = append(selected, id)
		}
		seen += len(items)
		if seen >= int(*res.Body.TotalCount) {
			break
		}
		if len(items) == 0 {
			return nil, errors.New("incomplete route table pagination")
		}
	}
	for _, id := range o.Tables {
		if !slices.Contains(selected, id) {
			return nil, fmt.Errorf("table %s is outside the scope of %s", id, network)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no vSwitch route tables in %s", network)
	}
	slices.Sort(selected)
	return slices.Compact(selected), nil
}
