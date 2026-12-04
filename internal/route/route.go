// Package route describes changes to a floating IPv4 route.
package route

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// Options contains the target and route-table scope common to all commands.
type Options struct {
	IP         string
	Hoster     string
	Instance   string
	Interface  string
	Subnet     string
	TargetIP   string   `mapstructure:"target-ip"`
	Tables     []string `mapstructure:"table"`
	IgnoreMain bool     `mapstructure:"ignore-main-table"`
	Region     string
	Project    string
	Zone       string
}

func (o Options) Validate() error {
	ip, err := netip.ParseAddr(o.IP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return errors.New("--ip requires a unicast IPv4 address")
	}
	if o.TargetIP != "" {
		if addr, err := netip.ParseAddr(o.TargetIP); err != nil || !addr.Is4() {
			return errors.New("--target-ip requires an IPv4 address")
		}
	}
	if o.Hoster != "" && o.Hoster != "aws" && o.Hoster != "gce" {
		return fmt.Errorf("unknown --hoster %q (choose aws or gce)", o.Hoster)
	}
	if o.Interface != "" && o.Subnet != "" || o.TargetIP != "" &&
		(o.Interface != "" || o.Subnet != "") {
		return errors.New("choose only one of --interface, --subnet and --target-ip")
	}
	return nil
}

// NIC identifies a candidate interface and its primary internal IPv4 address.
type NIC struct {
	Name, Subnet, IP, Network string
	CanForward                bool
}

func (o Options) Select(nics []NIC) (NIC, error) {
	var matches []NIC
	for _, nic := range nics {
		if addr, err := netip.ParseAddr(nic.IP); err != nil || !addr.Is4() {
			continue
		}
		if (o.Interface == "" || o.Interface == nic.Name) &&
			(o.TargetIP == "" || o.TargetIP == nic.IP) &&
			(o.Subnet == "" || o.Subnet == nic.Subnet) {
			matches = append(matches, nic)
		}
	}
	if len(matches) != 1 {
		return NIC{}, fmt.Errorf("matched %d IPv4 interfaces on %q; "+
			"use --interface, --subnet or --target-ip", len(matches), o.Instance)
	}
	return matches[0], nil
}

type Operation string

const (
	Status  Operation = "status"
	Preempt Operation = "preempt"
	Destroy Operation = "destroy"
)

// Plan is a snapshot. Mutations run in order, only after discovery succeeds.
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
	// Finish writing the plan before a broken output pipe could interrupt a handover.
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
