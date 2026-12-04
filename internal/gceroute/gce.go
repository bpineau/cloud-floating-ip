// Package gceroute manages named Compute Engine static routes.
package gceroute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"path"
	"strings"

	"cloud.google.com/go/compute/metadata"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

func Plan(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	// Use instance metadata only for values the caller omitted.
	for _, field := range []struct {
		value *string
		flag  string
		read  func(context.Context) (string, error)
	}{
		{&o.Project, "project", metadata.ProjectIDWithContext},
		{&o.Zone, "zone", metadata.ZoneWithContext},
		{&o.Instance, "instance", metadata.InstanceNameWithContext},
	} {
		if *field.value == "" {
			v, err := field.read(ctx)
			if err != nil {
				return route.Plan{}, fmt.Errorf("set --%s (metadata lookup "+
					"failed): %w", field.flag, err)
			}
			*field.value = v
		}
	}
	svc, err := compute.NewService(ctx, option.WithScopes(compute.ComputeScope))
	if err != nil {
		return route.Plan{}, err
	}
	return plan(ctx, svc, o, op)
}

func plan(
	ctx context.Context, svc *compute.Service, o route.Options, op route.Operation,
) (route.Plan, error) {
	inst, err := svc.Instances.Get(o.Project, o.Zone, o.Instance).Context(ctx).Do()
	if err != nil {
		return route.Plan{}, fmt.Errorf("get instance %s: %w", o.Instance, err)
	}
	var nics []route.NIC
	for _, n := range inst.NetworkInterfaces {
		nic := route.NIC{
			Name: n.Name, Subnet: path.Base(n.Subnetwork),
			Network: n.Network, CanForward: inst.CanIpForward,
		}
		nic.AddRange(n.NetworkIP + "/32")
		// A VM next hop can use any address in the interface's primary IPv6 /96.
		nic.AddRange(n.Ipv6Address + "/96")
		for _, access := range n.Ipv6AccessConfigs {
			nic.AddRange(access.ExternalIpv6 + "/96")
		}
		nics = append(nics, nic)
	}
	nic, err := o.Select(nics)
	if err != nil {
		return route.Plan{}, err
	}
	parts := strings.Split(resourcePath(nic.Network), "/")
	if len(parts) != 5 || parts[0] != "projects" || parts[1] == "" ||
		parts[2] != "global" || parts[3] != "networks" || parts[4] == "" {
		return route.Plan{}, fmt.Errorf("invalid network URL %q for %s",
			nic.Network, nic.Name)
	}
	if op == route.Preempt {
		if inst.Status != "RUNNING" {
			return route.Plan{}, fmt.Errorf("instance %s must be running (state %q)",
				o.Instance, inst.Status)
		}
		if !nic.CanForward {
			return route.Plan{}, fmt.Errorf("enable IP forwarding (canIpForward) on %s",
				o.Instance)
		}
	}

	// In a Shared VPC, the network and the instance can belong to different projects.
	r := staticRoute{svc: svc, project: parts[1], body: &compute.Route{
		Name: routeName(o.IP), Network: nic.Network, Priority: 1000,
		DestRange: o.Destination().String(), NextHopIp: nic.NextHop(o.IP).String(),
	}}
	old, err := svc.Routes.Get(r.project, r.body.Name).Context(ctx).Do()
	var apiErr *googleapi.Error
	switch {
	case errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound:
		old = nil
	case err != nil:
		return route.Plan{}, fmt.Errorf("get route %s: %w", r.body.Name, err)
	}

	p := route.Plan{}
	if old != nil {
		if err := r.checkExisting(old); err != nil {
			return route.Plan{}, err
		}
		hop, err := netip.ParseAddr(old.NextHopIp)
		p.Primary = err == nil && hop.BitLen() == o.IP.BitLen() && nic.HasAddress(hop)
		if old.NextHopInstance != "" {
			// Routes that identify a VM by name deliver packets to nic0.
			p.Primary = nic.Name == "nic0" && inst.SelfLink != "" &&
				resourcePath(old.NextHopInstance) == resourcePath(inst.SelfLink)
		}
		r.body.Priority = old.Priority
		r.body.ForceSendFields = []string{"Priority"} // Zero is a valid priority.
		r.body.Description = old.Description
	}
	label := fmt.Sprintf("%s (%s) in %s", r.body.Name, r.body.DestRange, nic.Network)
	if old != nil && (op == route.Destroy || op == route.Preempt && !p.Primary) {
		p.Add("delete "+label, r.remove)
	}
	if op == route.Preempt && !p.Primary {
		p.Add("create "+label+" via "+r.body.NextHopIp, r.insert)
	}
	return p, nil
}

func routeName(ip netip.Addr) string {
	const prefix = "cloud-floating-ip-rule-for-"
	if ip.Is4() {
		return prefix + strings.ReplaceAll(ip.String(), ".", "-")
	}
	return fmt.Sprintf("%s%x", prefix, ip.As16())
}

// The API accepts both full URLs and project-relative resource paths.
func resourcePath(link string) string {
	if _, tail, ok := strings.Cut(link, "/projects/"); ok {
		return "projects/" + tail
	}
	return link
}
