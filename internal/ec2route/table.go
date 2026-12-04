package ec2route

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

type tableRoute struct {
	client *ec2.Client
	id     string
	cidr   netip.Prefix
	eni    string
}

func (r tableRoute) reconcile(p *route.Plan, routes []types.Route, op route.Operation) error {
	var existing *types.Route
	for i := range routes {
		entry := &routes[i]
		dest := entry.DestinationCidrBlock
		if r.cidr.Addr().Is6() {
			dest = entry.DestinationIpv6CidrBlock
		}
		if p, err := netip.ParsePrefix(aws.ToString(dest)); err != nil || p != r.cidr {
			continue
		}
		if entry.Origin == types.RouteOriginEnableVgwRoutePropagation ||
			entry.Origin == types.RouteOriginAdvertisement {
			continue
		}
		if entry.Origin != types.RouteOriginCreateRoute || entry.NetworkInterfaceId == nil {
			return fmt.Errorf("expected the route for %s in %s to target an ENI",
				r.cidr, r.id)
		}
		existing = entry
		break
	}
	current := existing != nil && aws.ToString(existing.NetworkInterfaceId) == r.eni &&
		existing.State == types.RouteStateActive
	p.Primary = p.Primary && current
	label := fmt.Sprintf("%s in %s", r.cidr, r.id)
	switch {
	case op == route.Destroy && existing != nil:
		p.Add("delete "+label, r.remove)
	case op == route.Preempt && existing == nil:
		p.Add("create "+label+" via "+r.eni, r.create)
	case op == route.Preempt && !current:
		p.Add("replace "+label+" via "+r.eni, r.replace)
	}
	return nil
}

// EC2 requires exactly one of the two destination fields on each route request.
func (r tableRoute) destinations() (ipv4, ipv6 *string) {
	cidr := r.cidr.String()
	if r.cidr.Addr().Is6() {
		return nil, &cidr
	}
	return &cidr, nil
}

func (r tableRoute) create(ctx context.Context) error {
	v4, v6 := r.destinations()
	_, err := r.client.CreateRoute(ctx, &ec2.CreateRouteInput{
		RouteTableId: &r.id, NetworkInterfaceId: &r.eni,
		DestinationCidrBlock: v4, DestinationIpv6CidrBlock: v6,
	})
	return err
}

func (r tableRoute) replace(ctx context.Context) error {
	v4, v6 := r.destinations()
	_, err := r.client.ReplaceRoute(ctx, &ec2.ReplaceRouteInput{
		RouteTableId: &r.id, NetworkInterfaceId: &r.eni,
		DestinationCidrBlock: v4, DestinationIpv6CidrBlock: v6,
	})
	return err
}

func (r tableRoute) remove(ctx context.Context) error {
	v4, v6 := r.destinations()
	_, err := r.client.DeleteRoute(ctx, &ec2.DeleteRouteInput{
		RouteTableId: &r.id, DestinationCidrBlock: v4, DestinationIpv6CidrBlock: v6,
	})
	return err
}
