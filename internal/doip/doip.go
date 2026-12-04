// Package doip moves public DigitalOcean Reserved IPs between Droplets.
package doip

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"strings"

	"github.com/digitalocean/godo"
	"golang.org/x/oauth2"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

// Plan checks the target Droplet and builds an assignment or unassignment for a reserved IP.
func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if o.Interface != "" || o.Subnet != "" || o.TargetIP.IsValid() || len(o.Tables) > 0 ||
		o.IgnoreMain || o.Project != "" || o.Zone != "" || o.Region != "" {
		return route.Plan{}, errors.New("DigitalOcean selects a Droplet by ID. " +
			"Omit --interface, --subnet, --target-ip, --table, --ignore-main-table, " +
			"--project, --zone and --region")
	}
	if o.IP.IsPrivate() {
		return route.Plan{}, errors.New("--ip must be a public DigitalOcean Reserved IP")
	}
	var err error
	if o.Instance == "" {
		o.Instance, err = LocalInstance(ctx)
		if err != nil {
			return route.Plan{}, fmt.Errorf("set --instance to a Droplet ID: %w", err)
		}
	}
	id, err := parseID(o.Instance)
	if err != nil {
		return route.Plan{}, errors.New("--instance must be a positive numeric Droplet ID")
	}
	token := strings.TrimSpace(os.Getenv("DIGITALOCEAN_TOKEN"))
	if token == "" {
		return route.Plan{}, errors.New("set DIGITALOCEAN_TOKEN to an API token")
	}
	return plan(ctx, newClient(token), o.IP, id, op)
}

func newClient(token string) *godo.Client {
	// NewFromToken automatically retries even POSTs, which could repeat a handover.
	return godo.NewClient(&http.Client{
		Transport: &oauth2.Transport{
			Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}),
		},
		CheckRedirect: stopRedirect,
	})
}

func plan(ctx context.Context, api *godo.Client, ip netip.Addr, id int,
	op route.Operation,
) (route.Plan, error) {
	vm, _, err := api.Droplets.Get(ctx, id)
	if err != nil {
		return route.Plan{}, fmt.Errorf("get Droplet %d: %w", id, err)
	}
	if vm == nil || vm.ID != id || vm.Region == nil || vm.Region.Slug == "" {
		return route.Plan{}, fmt.Errorf("missing ID or region for Droplet %d", id)
	}
	if op == route.Preempt {
		if vm.Status != "active" || vm.Locked {
			return route.Plan{}, fmt.Errorf("expected an active, unlocked Droplet %d",
				id)
		}
		// Private Droplets cannot receive Reserved IPs of either family. An ordinary
		// public IPv6 address is optional even when the Reserved IP is IPv6.
		if public, _ := vm.PublicIPv4(); public == "" {
			return route.Plan{}, fmt.Errorf("no public interface on Droplet %d", id)
		}
	}
	region := vm.Region.Slug
	owner, err := reservationOwner(ctx, api, ip, region)
	if err != nil {
		return route.Plan{}, err
	}
	p := route.Plan{Primary: owner == id}
	var next int
	var description string
	switch {
	case op == route.Preempt && !p.Primary:
		next = id
		description = fmt.Sprintf("assign %s to Droplet %d", ip, id)
	case op == route.Destroy && owner != 0:
		description = fmt.Sprintf("detach %s from Droplet %d", ip, owner)
	default:
		return p, nil
	}
	p.Add(description, func(ctx context.Context) error {
		if err := assign(ctx, api, ip, next); err != nil {
			return err
		}
		got, err := reservationOwner(ctx, api, ip, region)
		if err != nil {
			return err
		}
		if got != next {
			return fmt.Errorf("DigitalOcean did not confirm the new owner of %s. "+
				"Check status before retrying", ip)
		}
		return nil
	})
	return p, nil
}

func reservationOwner(ctx context.Context, api *godo.Client, ip netip.Addr, region string,
) (int, error) {
	var addr, slug string
	var droplet *godo.Droplet
	if ip.Is4() {
		r, _, err := api.ReservedIPs.Get(ctx, ip.String())
		if err != nil {
			return 0, fmt.Errorf("get reserved IPv4 %s: %w", ip, err)
		}
		if r == nil || r.Region == nil {
			return 0, fmt.Errorf("incomplete reservation for %s", ip)
		}
		if r.Locked {
			return 0, fmt.Errorf("reserved IPv4 %s is locked by another action", ip)
		}
		addr, slug, droplet = r.IP, r.Region.Slug, r.Droplet
	} else {
		r, _, err := api.ReservedIPV6s.Get(ctx, ip.String())
		if err != nil {
			return 0, fmt.Errorf("get reserved IPv6 %s: %w", ip, err)
		}
		if r == nil {
			return 0, fmt.Errorf("incomplete reservation for %s", ip)
		}
		addr, slug, droplet = r.IP, r.RegionSlug, r.Droplet
	}
	if got, err := netip.ParseAddr(addr); err != nil || got != ip {
		return 0, fmt.Errorf("unexpected reserved address %q for %s", addr, ip)
	}
	if slug != region {
		return 0, fmt.Errorf("reserved IP %s is in region %q, target is in %s",
			ip, slug, region)
	}
	if droplet == nil {
		return 0, nil
	}
	if droplet.ID <= 0 {
		return 0, fmt.Errorf("missing owner ID for %s", ip)
	}
	return droplet.ID, nil
}
