package aliroute

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/alibabacloud-go/tea/dara"
	vpc "github.com/alibabacloud-go/vpc-20160428/v7/client"
	"github.com/google/uuid"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

type hostRoute struct {
	client        *vpc.Client
	region, table string
	cidr          netip.Prefix
	target        hop
}

type entry struct {
	id, state string
	hop       hop
}

func (r hostRoute) name() string {
	return fmt.Sprintf("cloud-floating-ip-%x", r.cidr.Addr().AsSlice())
}

func (r hostRoute) reconcile(ctx context.Context, p *route.Plan, op route.Operation) error {
	found, err := r.lookup(ctx)
	if err != nil {
		return err
	}
	current := found != nil && found.state == "Available" && found.hop == r.target
	p.Primary = p.Primary && current
	if op == route.Status {
		return nil
	}
	if found != nil && found.state != "Available" {
		return fmt.Errorf("route %s is %s. Retry after it settles", found.id, found.state)
	}
	label := fmt.Sprintf("%s in %s", r.cidr, r.table)
	switch {
	case op == route.Destroy && found != nil:
		p.Add("delete "+label, func(ctx context.Context) error {
			_, err := r.client.DeleteRouteEntryWithContext(ctx,
				&vpc.DeleteRouteEntryRequest{RegionId: &r.region,
					RouteEntryId: &found.id, NextHopId: &found.hop.id},
				&dara.RuntimeOptions{})
			if err != nil {
				return err
			}
			return r.wait(ctx, found.id, true)
		})
	case op == route.Preempt && found == nil:
		p.Add("create "+label+" via "+r.target.id, r.create)
	case op == route.Preempt && !current:
		p.Add("replace "+label+" via "+r.target.id, func(ctx context.Context) error {
			_, err := r.client.ModifyRouteEntryWithContext(ctx,
				&vpc.ModifyRouteEntryRequest{
					RegionId: &r.region, RouteEntryId: &found.id,
					NewNextHopId: &r.target.id, NewNextHopType: &r.target.kind},
				&dara.RuntimeOptions{})
			if err != nil {
				return err
			}
			return r.wait(ctx, found.id, false)
		})
	}
	return nil
}

func (r hostRoute) create(ctx context.Context) error {
	res, err := r.client.CreateRouteEntryWithContext(ctx, &vpc.CreateRouteEntryRequest{
		RegionId: &r.region, RouteTableId: &r.table, RouteEntryName: dara.String(r.name()),
		DestinationCidrBlock: dara.String(r.cidr.String()), NextHopId: &r.target.id,
		NextHopType: &r.target.kind, ClientToken: dara.String(uuid.NewString()),
	}, &dara.RuntimeOptions{})
	if err != nil {
		return err
	}
	if res.Body == nil || dara.StringValue(res.Body.RouteEntryId) == "" {
		return errors.New("VPC did not return the new route ID")
	}
	return r.wait(ctx, *res.Body.RouteEntryId, false)
}

func (r hostRoute) lookup(ctx context.Context) (*entry, error) {
	version := "ipv4"
	if r.cidr.Addr().Is6() {
		version = "ipv6"
	}
	req := &vpc.DescribeRouteEntryListRequest{RegionId: &r.region, RouteTableId: &r.table,
		DestinationCidrBlock: dara.String(r.cidr.String()), IpVersion: &version}
	var match *entry
	for {
		res, err := r.client.DescribeRouteEntryListWithContext(ctx, req,
			&dara.RuntimeOptions{})
		if err != nil {
			return nil, err
		}
		if res.Body == nil || res.Body.RouteEntrys == nil {
			return nil, errors.New("missing VPC route entry list")
		}
		for _, e := range res.Body.RouteEntrys.RouteEntry {
			if e == nil || dara.StringValue(e.RouteTableId) != r.table {
				return nil, errors.New("unexpected entry in VPC route table")
			}
			cidr, err := netip.ParsePrefix(dara.StringValue(e.DestinationCidrBlock))
			if err != nil || cidr != r.cidr {
				continue
			}
			origin := dara.StringValue(e.Origin)
			if match != nil || dara.StringValue(e.RouteEntryName) != r.name() ||
				dara.StringValue(e.Type) != "Custom" ||
				dara.StringValue(e.ServiceType) != "" ||
				origin != "" && origin != "CustomCreate" {
				return nil, fmt.Errorf("conflicting route for %s", r.cidr)
			}
			match = &entry{id: dara.StringValue(e.RouteEntryId),
				state: dara.StringValue(e.Status)}
			if match.id == "" || match.state == "" {
				return nil, fmt.Errorf("missing route ID or state for %s", r.cidr)
			}
			if match.state != "Available" {
				continue
			}
			if e.NextHops == nil || len(e.NextHops.NextHop) != 1 ||
				e.NextHops.NextHop[0] == nil {
				return nil, fmt.Errorf("expected a single next hop for %s", r.cidr)
			}
			h := e.NextHops.NextHop[0]
			match.hop = hop{dara.StringValue(h.NextHopType),
				dara.StringValue(h.NextHopId)}
			if match.hop.id == "" || (match.hop.kind != "Instance" &&
				match.hop.kind != "NetworkInterface") {
				return nil, fmt.Errorf("unexpected next hop for %s", r.cidr)
			}
		}
		if dara.StringValue(res.Body.NextToken) == "" {
			return match, nil
		}
		req.NextToken = res.Body.NextToken
	}
}

// A successful write acknowledges the request. Wait for the same route to converge before
// touching the next table, including when reads briefly return the old next hop.
func (r hostRoute) wait(ctx context.Context, id string, deleting bool) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		found, err := r.lookup(ctx)
		if err != nil {
			return err
		}
		if found != nil && found.id != id {
			return fmt.Errorf("route %s was replaced during the handover", id)
		}
		if deleting && found == nil || !deleting && found != nil &&
			found.state == "Available" && found.hop == r.target {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
