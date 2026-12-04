// Package route describes changes to a floating IP host route.
package route

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// Options identifies the target instance, interface, and route tables for a command.
type Options struct {
	IP         netip.Addr
	Provider   string `mapstructure:"hoster"`
	Instance   string
	Interface  string
	Subnet     string
	TargetIP   netip.Addr `mapstructure:"target-ip"`
	Tables     []string   `mapstructure:"table"`
	IgnoreMain bool       `mapstructure:"ignore-main-table"`
	Region     string
	Project    string
	Zone       string
}

func (o Options) Validate() error {
	if !routable(o.IP) {
		return errors.New("--ip requires a unicast IPv4 or IPv6 address")
	}
	if o.TargetIP.IsValid() && !routable(o.TargetIP) {
		return errors.New("--target-ip requires a unicast IPv4 or IPv6 address")
	}
	switch o.Provider {
	case "", "alibaba", "aws", "azure", "digitalocean", "gce", "nebius", "oci":
	default:
		return fmt.Errorf("unknown provider %q (choose alibaba, aws, azure, "+
			"digitalocean, gce, nebius, or oci)", o.Provider)
	}
	if o.Interface != "" && o.Subnet != "" || o.TargetIP.IsValid() &&
		(o.Interface != "" || o.Subnet != "") {
		return errors.New("specify only one of --interface, --subnet, or --target-ip")
	}
	return nil
}

func routable(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.Is4In6() && ip.Zone() == ""
}

func (o Options) Destination() netip.Prefix {
	return netip.PrefixFrom(o.IP, o.IP.BitLen())
}

// NIC describes the addresses a provider can route to on one interface.
type NIC struct {
	Name, Subnet, Network string
	CanForward            bool
	addresses             []netip.Prefix
}

func (n *NIC) AddRange(cidr string) {
	if p, err := netip.ParsePrefix(cidr); err == nil && routable(p.Addr()) {
		n.addresses = append(n.addresses, p)
	}
}

func (n NIC) HasAddress(ip netip.Addr) bool {
	for _, p := range n.addresses {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (n NIC) NextHop(destination netip.Addr) netip.Addr {
	for _, p := range n.addresses {
		if p.Addr().BitLen() == destination.BitLen() {
			return p.Addr()
		}
	}
	return netip.Addr{}
}

func (o Options) Select(nics []NIC) (NIC, error) {
	var matches []NIC
	for _, nic := range nics {
		if !nic.NextHop(o.IP).IsValid() {
			continue
		}
		if (o.Interface == "" || o.Interface == nic.Name) &&
			(!o.TargetIP.IsValid() || nic.HasAddress(o.TargetIP)) &&
			(o.Subnet == "" || o.Subnet == nic.Subnet) {
			matches = append(matches, nic)
		}
	}
	if len(matches) != 1 {
		return NIC{}, fmt.Errorf("expected one interface on %q for %s, found %d. "+
			"Check --interface, --subnet, or --target-ip", o.Instance, o.IP,
			len(matches))
	}
	return matches[0], nil
}

type Operation string

const (
	Status  Operation = "status"
	Preempt Operation = "preempt"
	Destroy Operation = "destroy"
)

// Plan records the current route status and the changes to apply in order.
type Plan struct {
	Primary bool
	changes []change
}

type change struct {
	description string
	apply       func(context.Context) error
}

func (p *Plan) Add(description string, apply func(context.Context) error) {
	p.changes = append(p.changes, change{description, apply})
}

func (p Plan) Apply(ctx context.Context, out io.Writer, dryRun bool) error {
	// Print the entire plan first so a broken pipe cannot interrupt a handover.
	for _, step := range p.changes {
		if _, err := fmt.Fprintln(out, step.description); err != nil {
			return err
		}
	}
	if dryRun {
		return ctx.Err()
	}
	for _, step := range p.changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step.apply(ctx); err != nil {
			return fmt.Errorf("%s: %w", step.description, err)
		}
	}
	return nil
}
