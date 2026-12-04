package route

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestSelectInterface(t *testing.T) {
	nics := []NIC{{Name: "nic0"}, {Name: "nic1"}}
	nics[0].AddRange("10.0.0.1/32")
	nics[1].AddRange("10.0.1.1/32")
	ip := netip.MustParseAddr("10.200.0.50")
	for _, cfg := range []Options{{}, {Interface: "nic2"}, {Subnet: "absent"}} {
		cfg.IP = ip
		if _, err := cfg.Select(nics); err == nil {
			t.Errorf("expected interface selection to fail for %+v", cfg)
		}
	}
	got, err := (Options{IP: ip, TargetIP: netip.MustParseAddr("10.0.1.1")}).Select(nics)
	if err != nil || got.Name != "nic1" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestPlanDryRunAndFailure(t *testing.T) {
	calls := 0
	failure := errors.New("access denied")
	p := Plan{}
	for _, action := range []string{"delete route", "insert route"} {
		p.Add(action, func(context.Context) error {
			calls++
			return failure
		})
	}
	var out bytes.Buffer
	if err := p.Apply(t.Context(), &out, true); err != nil || calls != 0 ||
		!strings.Contains(out.String(), "insert route") {
		t.Fatalf("dry run applied %d changes, output %q, error %v", calls, &out, err)
	}
	err := p.Apply(t.Context(), &out, false)
	if !errors.Is(err, failure) || calls != 1 || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("got %d calls and %v", calls, err)
	}
}

func TestOutputFailurePrecedesMutations(t *testing.T) {
	var p Plan
	applied := 0
	for _, action := range []string{"delete", "insert"} {
		p.Add(action, func(context.Context) error {
			applied++
			return nil
		})
	}
	var out shortWriter
	if err := p.Apply(t.Context(), &out, false); err == nil || applied != 0 {
		t.Fatalf("output failed, applied %d changes, err=%v", applied, err)
	}
}

// shortWriter simulates a reader that closes its pipe after the first line.
type shortWriter struct{ written bool }

func (w *shortWriter) Write(b []byte) (int, error) {
	if w.written {
		return 0, errors.New("closed pipe")
	}
	w.written = true
	return len(b), nil
}

func TestSelectByAddressFamily(t *testing.T) {
	nics := []NIC{{Name: "ipv4"}, {Name: "efa"}, {Name: "ipv6"}}
	nics[0].AddRange("10.1.0.2/32")
	nics[2].AddRange("2001:db8::/96")
	for _, tc := range []struct{ ip, want string }{
		{"10.200.0.50", "ipv4"}, {"fd42::50", "ipv6"},
	} {
		cfg := Options{IP: netip.MustParseAddr(tc.ip)}
		if nic, err := cfg.Select(nics); err != nil || nic.Name != tc.want {
			t.Fatalf("got %+v, %v", nic, err)
		}
		cfg.Interface = "efa"
		if _, err := cfg.Select(nics); err == nil {
			t.Fatalf("selected an addressless interface for %s", tc.ip)
		}
	}
}
