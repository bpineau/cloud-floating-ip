package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestConfigPrecedence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cfi.yaml")
	err := os.WriteFile(file, []byte("ip: 10.1.1.1\ntable: [rtb-file]\nquiet: true\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFI_CONFIG", file)
	t.Setenv("CFI_IP", "10.1.1.2")
	t.Setenv("CFI_TABLE", "rtb-a,rtb-b")
	t.Setenv("CFI_DRY_RUN", "true")
	flags := newCommand().PersistentFlags()
	if err := flags.Parse([]string{"--ip", "10.1.1.3", "--quiet=false"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(flags)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IP.String() != "10.1.1.3" || cfg.Quiet || !cfg.DryRun ||
		!slices.Equal(cfg.Tables, []string{"rtb-a", "rtb-b"}) {
		t.Errorf("unexpected config %+v", cfg)
	}
}

func TestEmptyTableScope(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
	}{
		{"empty flag", "table: [rtb-client]", []string{"--table="}},
		{"empty list", "table: []", nil},
		{"empty object", "table: {}", nil},
		{"null", "table:", nil},
		{"empty string", "table: ''", nil},
		{"empty ID", "table: [rtb-client, '']", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfi.yaml")
			data := "hoster: aws\nip: 10.200.0.50\n" + tc.config + "\n"
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			flags := newCommand().PersistentFlags()
			args := append([]string{"--config", path}, tc.args...)
			if err := flags.Parse(args); err != nil {
				t.Fatal(err)
			}
			if _, err := readConfig(flags); err == nil ||
				!strings.Contains(err.Error(), "--table") {
				t.Fatalf("expected a table selection error, got %v", err)
			}
		})
	}
}

func TestNullDryRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfi.yaml")
	data := []byte("ip: 10.200.0.50\ndry-run:\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	flags := newCommand().PersistentFlags()
	if err := flags.Set("config", path); err != nil {
		t.Fatal(err)
	}
	if cfg, err := readConfig(flags); err == nil {
		t.Fatalf("null dry-run enabled real writes: dry-run=%v", cfg.DryRun)
	}
	if err := flags.Set("dry-run", "false"); err != nil {
		t.Fatal(err)
	}
	if cfg, err := readConfig(flags); err != nil || cfg.DryRun {
		t.Fatalf("explicit false: dry-run=%v, error %v", cfg.DryRun, err)
	}
}

func TestEmptyInstanceCannotSelectLocalVM(t *testing.T) {
	t.Setenv("CFI_INSTANCE", "")
	cmd := newCommand()
	flags := cmd.PersistentFlags()
	if err := flags.Parse([]string{"-i", "10.0.0.5"}); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(flags); err == nil || !strings.Contains(err.Error(), "--instance") {
		t.Fatalf("expected empty environment selector error, got %v", err)
	}
	if err := flags.Set("instance", "i-target"); err != nil {
		t.Fatal(err)
	}
	if cfg, err := readConfig(flags); err != nil || cfg.Instance != "i-target" {
		t.Fatalf("valid override of empty environment selector: %q, %v", cfg.Instance, err)
	}
	if err := flags.Set("instance", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(flags); err == nil || !strings.Contains(err.Error(), "--instance") {
		t.Fatalf("expected empty instance flag error, got %v", err)
	}
}

func TestAzureTarget(t *testing.T) {
	c := newCommand()
	c.SetArgs([]string{"preempt", "--hoster", "azure", "--ip", "fd42::50",
		"--instance", "not-an-arm-id", "--dry-run"})
	err := c.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "--instance") {
		t.Fatalf("expected an Azure VM resource ID error, got %v", err)
	}
}

func TestOCITarget(t *testing.T) {
	for _, tc := range []struct {
		flag, value, want string
	}{
		{"--instance", "not-an-ocid", "--instance"},
		{"--table", "rt-1", "--table"},
		{"--ignore-main-table", "true", "--ignore-main-table"},
	} {
		c := newCommand()
		c.SetArgs([]string{"preempt", "-o", "oci", "-i", "fd42::50", "--dry-run",
			tc.flag + "=" + tc.value})
		err := c.ExecuteContext(t.Context())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error about %s", tc.flag, err, tc.want)
		}
	}
}

func TestNebiusTarget(t *testing.T) {
	c := newCommand()
	c.SetArgs([]string{"preempt", "-o", "nebius", "-i", "2001:db8::50", "--dry-run"})
	err := c.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "IPv4") {
		t.Fatalf("expected a Nebius IPv4 error, got %v", err)
	}
}

func TestNebiusAndGCEDiscovery(t *testing.T) {
	const instance = "computeinstance-e00example123"
	for _, tc := range []struct {
		name        string
		onGCE       bool
		hasNebiusID bool
		want        localVM
	}{
		{"Nebius", false, true, localVM{provider: "nebius", id: instance}},
		{"compatible Nebius", true, true, localVM{provider: "nebius", id: instance}},
		{"GCE", true, false, localVM{provider: "gce"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(_ context.Context, provider string) localVM {
				vm := localVM{provider: provider}
				if provider == "nebius" && tc.hasNebiusID {
					vm.id = instance
				} else {
					vm.err = errors.New("no local identity")
				}
				return vm
			}
			got, err := detect(t.Context(), tc.onGCE, lookup)
			if got != tc.want || err != nil {
				t.Errorf("got %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestCloudProviderOptions(t *testing.T) {
	for _, tc := range []struct{ provider, option string }{
		{"alibaba", "--ignore-main-table"}, {"digitalocean", "--table=vtb-example"},
	} {
		c := newCommand()
		c.SetArgs([]string{"preempt", "-o", tc.provider, "-i", "2001:db8::50",
			tc.option, "--dry-run"})
		err := c.ExecuteContext(t.Context())
		flag, _, _ := strings.Cut(tc.option, "=")
		if err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("%s: expected an error about %s, got %v", tc.provider, flag, err)
		}
	}
}

func TestCommandRejectsInvalidInput(t *testing.T) {
	for _, args := range [][]string{
		{"--ip", "fe80::1", "preempt"},
		{"--ip", "::ffff:192.0.2.1", "preempt"},
		{"--ip", "fd42::1%eth0", "preempt"},
		{"--ip", "ff02::1", "preempt"},
		{"--ip", "fd42::1/128", "preempt"},
		{"--ip", "fd42::1", "--target-ip", "::", "status"},
		{"preempt", "--ip", "10.0.0.1/24"},
		{"status", "extra"},
		{"--config", filepath.Join(t.TempDir(), "absent.yaml"), "destroy"},
	} {
		c := newCommand()
		c.SetArgs(args)
		if err := c.ExecuteContext(t.Context()); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestIPv6Config(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cfi.yaml")
	data := "ip: 'fd42:0:0:0:0:0:0:50'\ntarget-ip: {}\n"
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFI_CONFIG", file)
	flags := newCommand().PersistentFlags()
	if _, err := readConfig(flags); err == nil {
		t.Fatal("an invalid target-ip must not fall back to automatic selection")
	}
	t.Setenv("CFI_TARGET_IP", "fd12:0:0:0:0:0:0:8")
	cfg, err := readConfig(flags)
	if err != nil || cfg.IP.String() != "fd42::50" || cfg.TargetIP.String() != "fd12::8" {
		t.Fatalf("unexpected IPv6 settings %+v, error=%v", cfg, err)
	}
}

func TestHelpDoesNotNeedMetadata(t *testing.T) {
	c := newCommand()
	c.SetArgs([]string{"preempt", "--help"})
	var out bytes.Buffer
	c.SetOut(&out)
	if err := c.ExecuteContext(t.Context()); err != nil ||
		!strings.Contains(out.String(), "--dry-run") {
		t.Fatalf("help: %v, %s", err, out.String())
	}
}
