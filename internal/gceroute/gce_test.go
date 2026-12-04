package gceroute

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/option"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const (
	network = "https://www.googleapis.com/compute/v1/projects/host/global/networks/blue"
	routes  = "/projects/host/global/routes"
	name    = "cloud-floating-ip-rule-for-10-200-0-50"
)

func TestPreemptOnSecondaryNIC(t *testing.T) {
	for _, tc := range []scenario{
		{"missing", "", "", " read insert", ""},
		{"already routed", "10.1.0.2", "", " read", ""},
		{"move", "10.1.0.3", `{"status":"DONE"}`, " read delete wait insert", ""},
		{"transient wait error", "10.1.0.3", `{"status":"DONE"}`,
			" read delete wait wait insert", ""},
		{"transient insert error", "", "", " read insert insert", ""},
		{"failed deletion", "10.1.0.3",
			`{"status":"DONE","error":{"errors":[{"code":"DENIED"}]}}`,
			" read delete wait", "DENIED"},
		{"wrong network", "collision", "", " read", "network"},
		{"stopped instance", "stopped", "", "", "TERMINATED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls strings.Builder
			srv := httptest.NewServer(tc.handler(t, &calls))
			defer srv.Close()
			ctx := t.Context()
			svc, err := compute.NewService(ctx, option.WithEndpoint(srv.URL+"/"),
				option.WithoutAuthentication())
			if err != nil {
				t.Fatal(err)
			}
			cfg := route.Options{Project: "service", Instance: "vm", Zone: "z",
				Interface: "nic1", IP: netip.MustParseAddr("10.200.0.50")}
			p, err := plan(ctx, svc, cfg, route.Preempt)
			if err == nil {
				err = p.Apply(ctx, io.Discard, false)
			}
			if tc.fail == "" && err != nil || tc.fail != "" &&
				(err == nil || !strings.Contains(err.Error(), tc.fail)) {
				t.Fatalf("got error %v, want %q", err, tc.fail)
			}
			if calls.String() != tc.want {
				t.Errorf("calls %q, want %q", calls.String(), tc.want)
			}
		})
	}
}

type scenario struct{ name, existing, wait, want, fail string }

func (tc scenario) handler(t *testing.T, calls *strings.Builder) http.HandlerFunc {
	var retried bool
	var firstID string
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /projects/service/zones/z/instances/vm":
			status := "RUNNING"
			if tc.existing == "stopped" {
				status = "TERMINATED"
			}
			_, _ = fmt.Fprintf(w, `{"status":%q,"canIpForward":true,
"networkInterfaces":[
{"name":"nic0"},{"name":"nic1","networkIP":"10.1.0.2","network":%q}]}`, status, network)
		case "GET " + routes + "/" + name:
			calls.WriteString(" read")
			if tc.existing == "" {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			net := network
			if tc.existing == "collision" {
				net += "-other"
			}
			_, _ = fmt.Fprintf(w, `{"destRange":"10.200.0.50/32","network":%q,
"nextHopIp":%q,"priority":765}`, net, tc.existing)
		case "DELETE " + routes + "/" + name:
			calls.WriteString(" delete")
			_, _ = fmt.Fprint(w, `{"status":"PENDING","name":"op"}`)
		case "POST /projects/host/global/operations/op/wait":
			calls.WriteString(" wait")
			if tc.name == "transient wait error" && !retried {
				retried = true
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, tc.wait)
		case "POST " + routes:
			calls.WriteString(" insert")
			if tc.name == "transient insert error" {
				id := r.URL.Query().Get("requestId")
				if !retried {
					firstID, retried = id, true
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				if id == "" || id != firstID {
					t.Error("retry must reuse the original request ID")
				}
			}
			var body compute.Route
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.DestRange != "10.200.0.50/32" || body.NextHopIp != "10.1.0.2" ||
				body.Name != name || body.Network != network ||
				body.NextHopInstance != "" {
				t.Errorf("incorrect route %+v", body)
			}
			if tc.existing != "" && body.Priority != 765 {
				t.Errorf("changed priority to %d", body.Priority)
			}
			_, _ = fmt.Fprint(w, `{"status":"DONE"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}
}

func TestLegacyInstanceRoute(t *testing.T) {
	const instance = "projects/host/zones/z/instances/vm"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /" + instance:
			_, _ = fmt.Fprintf(w, `{"selfLink":%q,"status":"RUNNING",
"canIpForward":true,"networkInterfaces":[{"name":"nic0","networkIP":"10.1.0.2","network":%q}]}`,
				"https://www.googleapis.com/compute/v1/"+instance, network)
		case "GET " + routes + "/" + name:
			_, _ = fmt.Fprintf(w, `{"destRange":"10.200.0.50","network":%q,
"nextHopInstance":%q}`, network, instance)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ctx := t.Context()
	svc, err := compute.NewService(ctx, option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	cfg := route.Options{Project: "host", Zone: "z", Instance: "vm",
		IP: netip.MustParseAddr("10.200.0.50")}
	p, err := plan(ctx, svc, cfg, route.Preempt)
	if err != nil || !p.Primary {
		t.Fatalf("legacy primary=%v, error=%v", p.Primary, err)
	}
	if err := p.Apply(ctx, io.Discard, false); err != nil {
		t.Fatal(err)
	}
}

func TestIPv6Handover(t *testing.T) {
	const (
		destination = "fd42::50/128"
		routeName   = "cloud-floating-ip-rule-for-fd420000000000000000000000000050"
		internal    = "fd20:1::"
		external    = "2001:db8:2::"
	)
	var current *compute.Route
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /projects/service/zones/z/instances/vm":
			_, _ = fmt.Fprintf(w, `{"status":"RUNNING","canIpForward":true,
"networkInterfaces":[{"name":"nic0","networkIP":"10.1.0.2","network":%[1]q,"ipv6Address":%[2]q},
{"name":"nic1","network":%[1]q,"ipv6AccessConfigs":[{"externalIpv6":%[3]q}]}]}`,
				network, internal, external)
		case "GET " + routes + "/" + routeName:
			if current == nil {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(current)
		case "POST " + routes:
			if current != nil {
				t.Error("inserted before deleting the old route")
			}
			if err := json.NewDecoder(r.Body).Decode(&current); err != nil {
				t.Error(err)
				return
			}
			if current.Name != routeName || current.DestRange != destination ||
				current.Network != network {
				t.Errorf("incorrect IPv6 route %+v", current)
			}
			switch current.NextHopIp {
			case internal:
				// Any next hop within this interface's /96 reaches the same VM.
				current.NextHopIp = "fd20:1:0:0:0:0:0:CAFE"
			case external:
			default:
				t.Errorf("unexpected IPv6 next hop %q", current.NextHopIp)
			}
			current.DestRange = "fd42:0:0:0:0:0:0:50/128"
			_, _ = fmt.Fprint(w, `{"status":"DONE"}`)
		case "DELETE " + routes + "/" + routeName:
			if current == nil {
				t.Error("deleted a missing route")
			}
			current = nil
			_, _ = fmt.Fprint(w, `{"status":"DONE"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ctx := t.Context()
	svc, err := compute.NewService(ctx, option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	cfg := route.Options{Project: "service", Instance: "vm", Zone: "z",
		IP: netip.MustParseAddr("fd42:0:0:0:0:0:0:50")}
	for _, step := range []struct {
		op      route.Operation
		target  string
		primary bool
	}{
		{route.Status, "10.1.0.2", false},
		{route.Preempt, "10.1.0.2", false},
		{route.Preempt, internal, true},
		{route.Status, external, false},
		{route.Preempt, "2001:db8:2::12", false},
		{route.Status, external, true},
		{route.Destroy, external, true},
		{route.Status, external, false},
	} {
		cfg.TargetIP = netip.MustParseAddr(step.target)
		p, err := plan(ctx, svc, cfg, step.op)
		if err != nil || p.Primary != step.primary {
			t.Fatalf("%s via %s: primary=%v, error=%v", step.op, step.target,
				p.Primary, err)
		}
		var out strings.Builder
		if err := p.Apply(ctx, &out, false); err != nil {
			t.Fatal(err)
		}
		if step.op == route.Preempt && step.primary && out.Len() != 0 {
			t.Fatalf("preempt rewrote a route to the same interface: %s", &out)
		}
	}
}

func TestRefuseConflictingIPv6Destination(t *testing.T) {
	r := staticRoute{body: &compute.Route{Network: network, DestRange: "fd42::50/128"}}
	for _, dest := range []string{"fd42::/64", "fd42::51/128", "10.200.0.50/32"} {
		old := &compute.Route{Network: network, DestRange: dest, NextHopIp: "fd20::1"}
		if err := r.checkExisting(old); err == nil {
			t.Errorf("accepted a conflicting destination %s", dest)
		}
	}
}
