package azureroute

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

func selectTables(ctx context.Context, client *armnetwork.SubnetsClient, network string,
	requested []string,
) ([]*arm.ResourceID, error) {
	vnet, err := resourceID(network, vnetType, "")
	if err != nil {
		return nil, err
	}
	attached := make(map[string]*arm.ResourceID)
	pages := client.NewListPager(vnet.ResourceGroupName, vnet.Name, nil)
	for pages.More() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list subnets in %s: %w", network, err)
		}
		for _, subnet := range page.Value {
			if subnet == nil || subnet.Properties == nil {
				return nil, fmt.Errorf("missing subnet properties in %s", network)
			}
			ref := subnet.Properties.RouteTable
			if ref == nil {
				continue // Azure's system routes cannot be edited.
			}
			if ref.ID == nil {
				return nil, errors.New("missing Azure route table ID")
			}
			id, err := resourceID(*ref.ID, tableType, vnet.SubscriptionID)
			if err != nil {
				return nil, err
			}
			attached[strings.ToLower(id.String())] = id
		}
	}
	selected := attached
	if len(requested) > 0 {
		selected = make(map[string]*arm.ResourceID)
		for _, raw := range requested {
			key := strings.ToLower(raw)
			if attached[key] == nil {
				return nil, fmt.Errorf("table %q is not attached to a subnet in %s",
					raw, network)
			}
			selected[key] = attached[key]
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no route tables are attached to subnets in %s", network)
	}
	var tables []*arm.ResourceID
	for _, key := range slices.Sorted(maps.Keys(selected)) {
		tables = append(tables, selected[key])
	}
	return tables, nil
}

type hostRoute struct {
	client *armnetwork.RoutesClient
	table  *arm.ResourceID
	dest   netip.Prefix
	nic    route.NIC
}

func (r hostRoute) name() string {
	ip := r.dest.Addr()
	if ip.Is4() {
		return fmt.Sprintf("cloud-floating-ip-%x", ip.As4())
	}
	return fmt.Sprintf("cloud-floating-ip-%x", ip.As16())
}

func (r hostRoute) reconcile(ctx context.Context, p *route.Plan, op route.Operation) error {
	found, current := false, false
	pages := r.client.NewListPager(r.table.ResourceGroupName, r.table.Name, nil)
	for pages.More() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, entry := range page.Value {
			if entry == nil || entry.Name == nil || entry.Properties == nil {
				return errors.New("incomplete Azure route")
			}
			props := entry.Properties
			if props.AddressPrefix == nil {
				return fmt.Errorf("missing address prefix on route %s", *entry.Name)
			}
			// Azure also accepts service tags in place of CIDR prefixes.
			prefix, _ := netip.ParsePrefix(*props.AddressPrefix)
			owned := strings.EqualFold(*entry.Name, r.name())
			if !owned && prefix != r.dest {
				continue
			}
			if !owned || prefix != r.dest || props.NextHopType == nil ||
				*props.NextHopType != armnetwork.RouteNextHopTypeVirtualAppliance {
				return fmt.Errorf("route %s conflicts with %s", *entry.Name, r.dest)
			}
			found = true
			if props.NextHopIPAddress == nil || props.ProvisioningState == nil {
				return fmt.Errorf("missing next hop or state on %s", *entry.Name)
			}
			state := *props.ProvisioningState
			if state != armnetwork.ProvisioningStateSucceeded &&
				state != armnetwork.ProvisioningStateFailed {
				return fmt.Errorf("route %s is %s, retry when it is ready",
					*entry.Name, state)
			}
			ip, err := netip.ParseAddr(*props.NextHopIPAddress)
			current = state == armnetwork.ProvisioningStateSucceeded && err == nil &&
				ip.BitLen() == r.dest.Addr().BitLen() && r.nic.HasAddress(ip)
		}
	}
	p.Primary = p.Primary && current
	label := fmt.Sprintf("%s in %s", r.dest, r.table)
	switch {
	case op == route.Destroy && found:
		p.Add("delete "+label, r.remove)
	case op == route.Preempt && !current:
		verb := "create "
		if found {
			verb = "replace "
		}
		p.Add(verb+label+" via "+r.nic.NextHop(r.dest.Addr()).String(), r.put)
	}
	return nil
}

func (r hostRoute) put(ctx context.Context) error {
	entry := armnetwork.Route{Properties: &armnetwork.RoutePropertiesFormat{
		AddressPrefix:    to.Ptr(r.dest.String()),
		NextHopType:      to.Ptr(armnetwork.RouteNextHopTypeVirtualAppliance),
		NextHopIPAddress: to.Ptr(r.nic.NextHop(r.dest.Addr()).String()),
	}}
	poller, err := r.client.BeginCreateOrUpdate(ctx,
		r.table.ResourceGroupName, r.table.Name, r.name(), entry, nil)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{
		Frequency: 2 * time.Second,
	})
	return err
}

func (r hostRoute) remove(ctx context.Context) error {
	poller, err := r.client.BeginDelete(ctx, r.table.ResourceGroupName, r.table.Name,
		r.name(), nil)
	if err != nil {
		return err
	}
	_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{
		Frequency: 2 * time.Second,
	})
	return err
}
