// Package ec2route manages host routes in EC2 subnet route tables.
package ec2route

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

// identity reads the local instance identity document using IMDSv2.
func identity(ctx context.Context, cfg aws.Config) (imds.InstanceIdentityDocument, error) {
	client := imds.NewFromConfig(cfg, func(opts *imds.Options) {
		opts.EnableFallback = aws.FalseTernary
	})
	id, err := client.GetInstanceIdentityDocument(ctx, nil)
	if err != nil {
		return imds.InstanceIdentityDocument{}, err
	}
	if id.InstanceID == "" || id.Region == "" {
		return imds.InstanceIdentityDocument{},
			errors.New("EC2 metadata is missing the instance ID or region")
	}
	return id.InstanceIdentityDocument, nil
}

func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if netip.MustParsePrefix("fd00:ec2::/32").Contains(o.IP) {
		return route.Plan{}, errors.New("AWS reserves fd00:ec2::/32 for its own services")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(o.Region))
	if err != nil {
		return route.Plan{}, err
	}
	if cfg.Region == "" || o.Instance == "" || o.Provider == "" {
		id, err := identity(ctx, cfg)
		if err != nil {
			return route.Plan{}, fmt.Errorf("EC2 discovery failed: %w "+
				"(outside EC2, set --hoster aws, --region, and --instance)", err)
		}
		if cfg.Region == "" {
			cfg.Region = id.Region
		}
		if o.Instance == "" {
			o.Instance = id.InstanceID
		}
	}
	return plan(ctx, ec2.NewFromConfig(cfg), o, op)
}

func plan(
	ctx context.Context, client *ec2.Client, o route.Options, op route.Operation,
) (route.Plan, error) {
	nic, err := target(ctx, client, o, op)
	if err != nil {
		return route.Plan{}, err
	}
	if op == route.Preempt && !nic.CanForward {
		return route.Plan{}, fmt.Errorf("disable source/destination checks on %s", nic.Name)
	}
	input := &ec2.DescribeRouteTablesInput{
		MaxResults: aws.Int32(100),
		Filters: []types.Filter{
			{Name: aws.String("vpc-id"), Values: []string{nic.Network}},
		},
	}
	pages := ec2.NewDescribeRouteTablesPaginator(client, input)
	p := route.Plan{Primary: true}
	selected := make(map[string]bool)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("list route tables in %s: %w",
				nic.Network, err)
		}
		for _, table := range page.RouteTables {
			id := aws.ToString(table.RouteTableId)
			if id == "" || !eligible(table, o, id) {
				continue
			}
			selected[id] = true
			r := tableRoute{client, id, o.Destination(), nic.Name}
			if err := r.reconcile(&p, table.Routes, op); err != nil {
				return route.Plan{}, err
			}
		}
	}
	for _, id := range o.Tables {
		if !selected[id] {
			return route.Plan{}, fmt.Errorf("route table %q is outside the scope "+
				"selected for VPC %s", id, nic.Network)
		}
	}
	if len(selected) == 0 {
		return route.Plan{}, fmt.Errorf("no matching subnet route tables in %s",
			nic.Network)
	}
	return p, nil
}

func eligible(table types.RouteTable, o route.Options, id string) bool {
	servesSubnets := false
	for _, a := range table.Associations {
		main := aws.ToBool(a.Main)
		if a.GatewayId != nil || a.PublicIpv4Pool != nil || o.IgnoreMain && main {
			return false
		}
		servesSubnets = servesSubnets || main || a.SubnetId != nil
	}
	if len(o.Tables) > 0 {
		return slices.Contains(o.Tables, id)
	}
	return servesSubnets
}

func target(
	ctx context.Context, client *ec2.Client, o route.Options, op route.Operation,
) (route.NIC, error) {
	inst, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{o.Instance},
	})
	if err != nil {
		return route.NIC{}, fmt.Errorf("describe instance %s: %w", o.Instance, err)
	}
	if len(inst.Reservations) != 1 || len(inst.Reservations[0].Instances) != 1 {
		return route.NIC{}, fmt.Errorf("expected one EC2 instance with ID %q", o.Instance)
	}
	instance := inst.Reservations[0].Instances[0]
	if aws.ToString(instance.InstanceId) != o.Instance {
		return route.NIC{}, fmt.Errorf("EC2 response is missing instance %q", o.Instance)
	}
	if op == route.Preempt {
		var state types.InstanceStateName
		if instance.State != nil {
			state = instance.State.Name
		}
		if state != types.InstanceStateNameRunning {
			return route.NIC{}, fmt.Errorf("instance %s must be running (state %q)",
				o.Instance, state)
		}
	}
	var nics []route.NIC
	for _, n := range instance.NetworkInterfaces {
		if n.Status != types.NetworkInterfaceStatusInUse ||
			n.NetworkInterfaceId == nil || n.VpcId == nil {
			continue
		}
		nic := route.NIC{
			Name:       aws.ToString(n.NetworkInterfaceId),
			Network:    aws.ToString(n.VpcId),
			Subnet:     aws.ToString(n.SubnetId),
			CanForward: n.SourceDestCheck != nil && !*n.SourceDestCheck,
		}
		nic.AddRange(aws.ToString(n.PrivateIpAddress) + "/32")
		for _, addr := range n.Ipv6Addresses {
			nic.AddRange(aws.ToString(addr.Ipv6Address) + "/128")
		}
		for _, p := range n.Ipv6Prefixes {
			nic.AddRange(aws.ToString(p.Ipv6Prefix))
		}
		nics = append(nics, nic)
	}
	return o.Select(nics)
}
