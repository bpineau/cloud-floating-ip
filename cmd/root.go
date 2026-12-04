// Package cmd implements the cloud-floating-ip CLI.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/spf13/cobra"

	"github.com/bpineau/cloud-floating-ip/internal/ec2route"
	"github.com/bpineau/cloud-floating-ip/internal/gceroute"
	"github.com/bpineau/cloud-floating-ip/internal/route"
)

var version = "dev"

func Execute(ctx context.Context) error {
	return newCommand().ExecuteContext(ctx)
}

func newCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "cloud-floating-ip",
		Short:         "Route a floating IPv4 address to a cloud instance",
		Args:          cobra.NoArgs,
		RunE:          run,
		Version:       version,
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	for _, c := range []struct {
		op   route.Operation
		help string
	}{
		{route.Status, "Print primary or standby (default)"},
		{route.Preempt, "Route the floating IP to the selected interface"},
		{route.Destroy, "Remove the floating IP route from the selected network or tables"},
	} {
		root.AddCommand(&cobra.Command{
			Use: string(c.op), Short: c.help, Args: cobra.NoArgs, RunE: run,
		})
	}
	f := root.PersistentFlags()
	f.StringP("config", "c", "", "config file (default /etc/cloud-floating-ip.yaml)")
	f.StringP("ip", "i", "", "floating IPv4 address")
	f.StringP("hoster", "o", "", "cloud provider (aws or gce)")
	f.StringP("instance", "t", "", "EC2 instance ID or GCE instance name")
	f.StringP("interface", "f", "", "ENI ID or GCE interface name")
	f.StringP("subnet", "s", "", "subnet ID (AWS) or name (GCE)")
	f.StringP("target-ip", "g", "", "primary private IPv4 address of the interface")
	f.StringP("region", "r", "", "AWS region")
	f.StringSliceP("table", "b", nil, "AWS route table ID (repeatable)")
	f.BoolP("ignore-main-table", "m", false, "skip the main AWS route table")
	f.StringP("project", "p", "", "GCE instance project")
	f.StringP("zone", "z", "", "GCE instance zone")
	f.BoolP("dry-run", "d", false, "show changes without applying them")
	f.BoolP("quiet", "q", false, "suppress change descriptions")
	f.Duration("timeout", 5*time.Minute, "deadline for discovery and route operations")
	return root
}

func run(cmd *cobra.Command, _ []string) error {
	cfg, err := readConfig(cmd.Root().PersistentFlags())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), cfg.Timeout)
	defer cancel()
	op := route.Operation(cmd.Name())
	if cmd == cmd.Root() {
		op = route.Status
	}
	p, err := discover(ctx, cfg.Options, op)
	if err != nil {
		return err
	}
	if op == route.Status {
		status := "standby"
		if p.Primary {
			status = "primary"
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), status)
		return err
	}
	out := cmd.OutOrStdout()
	if cfg.Quiet {
		out = io.Discard
	}
	return p.Apply(ctx, out, cfg.DryRun)
}

func discover(ctx context.Context, o route.Options, op route.Operation) (route.Plan, error) {
	if o.Hoster == "gce" || o.Hoster == "" && metadata.OnGCEWithContext(ctx) {
		if len(o.Tables) > 0 || o.IgnoreMain {
			return route.Plan{}, errors.New("route table filters require AWS")
		}
		return gceroute.Plan(ctx, o, op)
	}
	return ec2route.Plan(ctx, o, op)
}
