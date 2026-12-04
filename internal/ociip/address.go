package ociip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/oracle/oci-go-sdk/v65/core"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

// OCI uses separate resources for IPv4 and IPv6. Scope both lookups to the VNIC's subnet
// because different virtual networks can use the same address.
func (c *clients) lookup(ctx context.Context, ip netip.Addr, subnet *string) (string, error) {
	addr := ip.String()
	var page *string
	for {
		if ip.Is4() {
			res, err := c.network.ListPrivateIps(ctx, core.ListPrivateIpsRequest{
				SubnetId: subnet, IpAddress: &addr, Page: page,
			})
			if err != nil {
				return "", fmt.Errorf("find %s in %s: %w", ip, *subnet, err)
			}
			for _, item := range res.Items {
				if value(item.IpAddress) == addr &&
					value(item.SubnetId) == *subnet {
					return value(item.Id), nil
				}
			}
			page = res.OpcNextPage
		} else {
			res, err := c.network.ListIpv6s(ctx, core.ListIpv6sRequest{
				SubnetId: subnet, IpAddress: &addr, Page: page,
			})
			if err != nil {
				return "", fmt.Errorf("find %s in %s: %w", ip, *subnet, err)
			}
			for _, item := range res.Items {
				found, _ := netip.ParseAddr(value(item.IpAddress))
				if found == ip && value(item.SubnetId) == *subnet {
					return value(item.Id), nil
				}
			}
			page = res.OpcNextPage
		}
		if page == nil {
			return "", nil
		}
	}
}

type reservation struct {
	id, subnet, address, owner *string
	etag                       *string
	bits                       *int
	state, lifetime            string
}

func (c *clients) reservation(ctx context.Context, ip netip.Addr, id string) (reservation, error) {
	if ip.Is4() {
		r, err := c.network.GetPrivateIp(ctx, core.GetPrivateIpRequest{PrivateIpId: &id})
		if err != nil {
			return reservation{}, err
		}
		if r.IsPrimary != nil && *r.IsPrimary ||
			r.IsPrimary == nil && value(r.VnicId) != "" {
			return reservation{}, fmt.Errorf("%s must be a secondary private IPv4", ip)
		}
		return reservation{r.Id, r.SubnetId, r.IpAddress, r.VnicId, r.Etag,
			r.CidrPrefixLength, string(r.IpState), string(r.Lifetime)}, nil
	}
	r, err := c.network.GetIpv6(ctx, core.GetIpv6Request{Ipv6Id: &id})
	if err != nil {
		return reservation{}, err
	}
	if r.LifecycleState != core.Ipv6LifecycleStateAvailable {
		return reservation{}, fmt.Errorf("IPv6 %s is %s", ip, r.LifecycleState)
	}
	return reservation{r.Id, r.SubnetId, r.IpAddress, r.VnicId, r.Etag,
		r.CidrPrefixLength, string(r.IpState), string(r.Lifetime)}, nil
}

func (c *clients) reconcile(ctx context.Context, ip netip.Addr, target core.Vnic, id string,
	op route.Operation,
) (route.Plan, error) {
	r, err := c.reservation(ctx, ip, id)
	if err != nil {
		return route.Plan{}, fmt.Errorf("get reservation %s: %w", id, err)
	}
	addr, _ := netip.ParseAddr(value(r.address))
	if value(r.id) != id || value(r.subnet) != *target.SubnetId || addr != ip ||
		r.bits != nil && *r.bits != ip.BitLen() || r.lifetime != "RESERVED" {
		return route.Plan{}, fmt.Errorf("%s must be a reserved host address in %s",
			ip, *target.SubnetId)
	}
	owner := value(r.owner)
	wantState := "AVAILABLE"
	if owner != "" {
		wantState = "ASSIGNED"
	}
	if r.state != wantState {
		return route.Plan{}, fmt.Errorf("unexpected OCI assignment state %q for %s",
			r.state, ip)
	}
	p := route.Plan{Primary: owner == *target.Id}
	var next *string
	var desc string
	switch {
	case op == route.Preempt && !p.Primary:
		next = target.Id
		desc = fmt.Sprintf("assign %s to %s", ip, *next)
	case op == route.Destroy && owner != "":
		desc = fmt.Sprintf("detach %s from %s", ip, owner)
	default:
		return p, nil
	}
	if value(r.etag) == "" {
		return route.Plan{}, errors.New("missing OCI reservation ETag")
	}
	p.Add(desc, func(ctx context.Context) error {
		return c.assign(ctx, ip, r, next)
	})
	return p, nil
}

func (c *clients) assign(ctx context.Context, ip netip.Addr, r reservation, next *string) error {
	confirm := func(id, owner *string, state string, err error) error {
		if err != nil {
			return err
		}
		want := "ASSIGNED"
		if next == nil {
			want = "AVAILABLE"
		}
		if value(id) != *r.id || value(owner) != value(next) || state != want {
			return fmt.Errorf("OCI did not confirm the requested assignment for %s. "+
				"Check status before retrying", ip)
		}
		return nil
	}
	confirmIPv6 := func(addr core.Ipv6, err error) error {
		if err != nil {
			return err
		}
		for addr.LifecycleState == core.Ipv6LifecycleStateProvisioning &&
			value(addr.Id) == *r.id {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			res, err := c.network.GetIpv6(ctx, core.GetIpv6Request{Ipv6Id: r.id})
			if err != nil {
				return err
			}
			addr = res.Ipv6
		}
		if addr.LifecycleState != core.Ipv6LifecycleStateAvailable {
			return fmt.Errorf("IPv6 %s is %q after the assignment change",
				ip, addr.LifecycleState)
		}
		return confirm(addr.Id, addr.VnicId, string(addr.IpState), nil)
	}
	switch {
	case ip.Is4() && next != nil:
		res, err := c.network.UpdatePrivateIp(ctx, core.UpdatePrivateIpRequest{
			PrivateIpId: r.id, IfMatch: r.etag,
			UpdatePrivateIpDetails: core.UpdatePrivateIpDetails{VnicId: next},
		})
		return confirm(res.Id, res.VnicId, string(res.IpState), err)
	case ip.Is4():
		res, err := c.network.PrivateIpVnicDetach(ctx, core.PrivateIpVnicDetachRequest{
			PrivateIpId: r.id, IfMatch: r.etag,
		})
		return confirm(res.Id, res.VnicId, string(res.IpState), err)
	case next != nil:
		res, err := c.network.UpdateIpv6(ctx, core.UpdateIpv6Request{
			Ipv6Id: r.id, IfMatch: r.etag,
			UpdateIpv6Details: core.UpdateIpv6Details{VnicId: next},
		})
		return confirmIPv6(res.Ipv6, err)
	default:
		res, err := c.network.Ipv6VnicDetach(ctx, core.Ipv6VnicDetachRequest{
			Ipv6Id: r.id, IfMatch: r.etag,
		})
		return confirmIPv6(res.Ipv6, err)
	}
}
