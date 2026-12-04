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

	"github.com/bpineau/cloud-floating-ip/internal/azureroute"
	"github.com/bpineau/cloud-floating-ip/internal/ec2route"
	"github.com/bpineau/cloud-floating-ip/internal/gceroute"
	"github.com/bpineau/cloud-floating-ip/internal/ociip"
	"github.com/bpineau/cloud-floating-ip/internal/route"
)

var version = "dev"

// Execute runs the CLI with the arguments from the command line.
func Execute(ctx context.Context) error {
	return newCommand().ExecuteContext(ctx)
}

func newCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "cloud-floating-ip",
		Short:         "Route a floating IPv4 or IPv6 address to a cloud instance",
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
		{route.Status, "Show whether the target is primary or on standby (default)"},
		{route.Preempt, "Move the floating IP to the selected interface"},
		{route.Destroy, "Remove the route or OCI assignment regardless of its owner"},
	} {
		root.AddCommand(&cobra.Command{
			Use: string(c.op), Short: c.help, Args: cobra.NoArgs, RunE: run,
		})
	}
	f := root.PersistentFlags()
	f.StringP("config", "c", "", "configuration file (defaults to /etc/cloud-floating-ip.yaml)")
	f.StringP("ip", "i", "", "floating IPv4 or IPv6 address")
	f.StringP("hoster", "o", "", "cloud provider (aws, azure, gce, or oci, autodetected)")
	f.StringP("instance", "t", "", "AWS/Azure instance ID, GCE VM name, or OCI instance OCID")
	f.StringP("interface", "f", "", "AWS/OCI interface ID or Azure/GCE interface name")
	f.StringP("subnet", "s", "", "AWS/OCI subnet ID or Azure/GCE subnet name")
	f.StringP("target-ip", "g", "", "private IPv4 or assigned IPv6 address of the interface")
	f.StringP("region", "r", "", "AWS or OCI region")
	f.StringSliceP("table", "b", nil, "AWS or Azure route table ID (repeatable)")
	f.BoolP("ignore-main-table", "m", false, "skip the main AWS route table")
	f.StringP("project", "p", "", "ID of the project that owns the GCE instance")
	f.StringP("zone", "z", "", "zone of the GCE instance")
	f.BoolP("dry-run", "d", false, "preview the changes")
	f.BoolP("quiet", "q", false, "hide the list of planned changes")
	f.Duration("timeout", 5*time.Minute, "time limit for the entire command")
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
	if o.Provider == "" && metadata.OnGCEWithContext(ctx) {
		o.Provider = "gce"
	}
	switch o.Provider {
	case "aws":
		return ec2route.Plan(ctx, o, op)
	case "azure":
		return azureroute.Plan(ctx, o, op)
	case "oci":
		return ociip.Plan(ctx, o, op, "")
	case "gce":
		if len(o.Tables) > 0 || o.IgnoreMain {
			return route.Plan{}, errors.New("GCE does not use route tables")
		}
		return gceroute.Plan(ctx, o, op)
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	id, azureErr := azureroute.LocalInstance(probe)
	cancel()
	if azureErr == nil {
		if o.Instance == "" {
			o.Instance = id
		}
		return azureroute.Plan(ctx, o, op)
	}
	probe, cancel = context.WithTimeout(ctx, 2*time.Second)
	localID, ociErr := ociip.LocalInstance(probe)
	cancel()
	if ociErr == nil {
		return ociip.Plan(ctx, o, op, localID)
	}
	p, err := ec2route.Plan(ctx, o, op)
	if err != nil {
		return p, fmt.Errorf("%w (Azure metadata: %v, OCI metadata: %v, "+
			"set --hoster to select a provider)", err, azureErr, ociErr)
	}
	return p, nil
}
