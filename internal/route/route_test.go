package route

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSelectInterface(t *testing.T) {
	nics := []NIC{{Name: "nic0", IP: "10.0.0.1"}, {Name: "nic1", IP: "10.0.1.1"}}
	for _, cfg := range []Options{{}, {Interface: "nic2"}, {Subnet: "absent"}} {
		if _, err := cfg.Select(nics); err == nil {
			t.Errorf("expected interface selection to fail for %+v", cfg)
		}
	}
	got, err := (Options{TargetIP: "10.0.1.1"}).Select(nics)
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

func TestSelectOnlyIPv4CapableNIC(t *testing.T) {
	nics := []NIC{
		{Name: "ipv4", IP: "10.1.0.2"}, {Name: "efa"}, {Name: "v6", IP: "2001:db8::1"},
	}
	nic, err := (Options{}).Select(nics)
	if err != nil || nic.Name != "ipv4" {
		t.Fatalf("got %+v, %v", nic, err)
	}
	if _, err := (Options{Interface: "efa"}).Select(nics); err == nil {
		t.Fatal("selected an interface without an IPv4 address")
	}
}
