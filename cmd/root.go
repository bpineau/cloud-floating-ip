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

	"github.com/bpineau/cloud-floating-ip/internal/aliroute"
	"github.com/bpineau/cloud-floating-ip/internal/azureroute"
	"github.com/bpineau/cloud-floating-ip/internal/doip"
	"github.com/bpineau/cloud-floating-ip/internal/ec2route"
	"github.com/bpineau/cloud-floating-ip/internal/gceroute"
	"github.com/bpineau/cloud-floating-ip/internal/nebiusip"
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
		{route.Destroy, "Remove the route or detach the IP regardless of its owner"},
	} {
		root.AddCommand(&cobra.Command{
			Use: string(c.op), Short: c.help, Args: cobra.NoArgs, RunE: run,
		})
	}
	f := root.PersistentFlags()
	f.StringP("config", "c", "", "configuration file (defaults to /etc/cloud-floating-ip.yaml)")
	f.StringP("ip", "i", "", "floating IPv4 or IPv6 address")
	f.StringP("hoster", "o", "", "cloud provider (alibaba, aws, azure, digitalocean, gce, "+
		"nebius, or oci, autodetected)")
	f.StringP("instance", "t", "", "instance ID, numeric Droplet ID, or GCE VM name")
	f.StringP("interface", "f", "", "network interface ID or Azure/GCE/Nebius interface name")
	f.StringP("subnet", "s", "", "subnet or vSwitch ID, or Azure/GCE subnet name")
	f.StringP("target-ip", "g", "", "private IPv4 or assigned IPv6 address of the interface")
	f.StringP("region", "r", "", "Alibaba Cloud, AWS, or OCI region")
	f.StringSliceP("table", "b", nil, "Alibaba, AWS, or Azure route table ID (repeatable)")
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
	var localID string
	if o.Provider == "" {
		vm, err := detect(ctx, metadata.OnGCEWithContext(ctx), probe)
		if err != nil {
			p, awsErr := ec2route.Plan(ctx, o, op)
			if awsErr != nil {
				return p, fmt.Errorf("%w (metadata probes: %v. "+
					"Set --hoster to select a provider)", awsErr, err)
			}
			return p, nil
		}
		o.Provider, localID = vm.provider, vm.id
		if o.Instance == "" {
			o.Instance = vm.id
		}
		if o.Region == "" {
			o.Region = vm.region
		}
	}
	switch o.Provider {
	case "alibaba":
		return aliroute.Plan(ctx, o, op)
	case "aws":
		return ec2route.Plan(ctx, o, op)
	case "azure":
		return azureroute.Plan(ctx, o, op)
	case "digitalocean":
		return doip.Plan(ctx, o, op)
	case "nebius":
		return nebiusip.Plan(ctx, o, op)
	case "oci":
		return ociip.Plan(ctx, o, op, localID)
	case "gce":
		if len(o.Tables) > 0 || o.IgnoreMain {
			return route.Plan{}, errors.New("GCE does not use route tables")
		}
		return gceroute.Plan(ctx, o, op)
	}
	return route.Plan{}, fmt.Errorf("unknown provider %q", o.Provider)
}

type localVM struct {
	provider, id, region string
	err                  error
}

// Probe independent metadata services under one deadline so adding providers does not
// increase the wait on EC2 or on machines without a metadata service.
func detect(
	ctx context.Context, onGCE bool, lookup func(context.Context, string) localVM,
) (localVM, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if onGCE {
		// A compatible metadata server can pass Google's probe. A Nebius
		// instance ID from the provider's own endpoint takes precedence.
		if vm := lookup(ctx, "nebius"); vm.err == nil {
			return vm, nil
		}
		return localVM{provider: "gce"}, nil
	}
	providers := [...]string{"alibaba", "azure", "digitalocean", "nebius", "oci"}
	out := make(chan localVM, len(providers))
	for _, name := range providers {
		go func() { out <- lookup(ctx, name) }()
	}
	var errs []error
	for range providers {
		vm := <-out
		if vm.err == nil {
			return vm, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", vm.provider, vm.err))
	}
	return localVM{}, errors.Join(errs...)
}

func probe(ctx context.Context, provider string) localVM {
	vm := localVM{provider: provider}
	switch provider {
	case "alibaba":
		vm.id, vm.region, vm.err = aliroute.LocalInstance(ctx)
	case "azure":
		vm.id, vm.err = azureroute.LocalInstance(ctx)
	case "digitalocean":
		vm.id, vm.err = doip.LocalInstance(ctx)
	case "nebius":
		vm.id, vm.err = nebiusip.LocalInstance(ctx)
	case "oci":
		vm.id, vm.err = ociip.LocalInstance(ctx)
	}
	return vm
}
