package doip

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/godo"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const dropletID = 123

type fixture struct {
	ip                           netip.Addr
	api                          *godo.Client
	owner, next, writes, polls   int
	returnIP, region, status     string
	result                       string
	locked, private, staleResult bool
}

func newFixture(t *testing.T, addr string) *fixture {
	t.Helper()
	f := &fixture{ip: netip.MustParseAddr(addr), returnIP: addr, region: "nyc3",
		status: "active", owner: 456, result: "completed"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(t, w, r)
	}))
	t.Cleanup(s.Close)
	f.api = newClient("example-token")
	var err error
	f.api.BaseURL, err = url.Parse(s.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.Header.Get("Authorization") != "Bearer example-token" {
		t.Error("missing bearer token")
	}
	key, collection := "reserved_ip", "reserved_ips"
	if f.ip.Is6() {
		key, collection = "reserved_ipv6", "reserved_ipv6"
	}
	path := "/v2/" + collection + "/" + f.ip.String()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "GET" && r.URL.Path == "/v2/droplets/123":
		kind := "public"
		if f.private {
			kind = "private"
		}
		_, _ = fmt.Fprintf(w, `{"droplet":{"id":123,"region":{"slug":"nyc3"},`+
			`"status":%q,"networks":{"v4":[{"type":%q,"ip_address":"192.0.2.1"}]}}}`,
			f.status, kind)
	case r.Method == "GET" && r.URL.Path == path:
		obj := map[string]any{"ip": f.returnIP, "droplet": nil}
		if f.owner != 0 {
			obj["droplet"] = map[string]int{"id": f.owner}
		}
		if f.ip.Is4() {
			obj["region"] = map[string]string{"slug": f.region}
			obj["locked"] = f.locked
		} else {
			obj["region_slug"] = f.region
		}
		if err := json.NewEncoder(w).Encode(map[string]any{key: obj}); err != nil {
			t.Error(err)
		}
	case r.Method == "POST" && r.URL.Path == path+"/actions":
		f.writes++
		var action map[string]any
		if err := json.NewDecoder(r.Body).Decode(&action); err != nil {
			t.Error(err)
		}
		switch {
		case action["type"] == "assign" && len(action) == 2 &&
			action["droplet_id"] == float64(dropletID):
			f.next = dropletID
		case action["type"] == "unassign" && len(action) == 1:
			f.next = 0
		default:
			t.Errorf("unexpected action body %v", action)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"action":{"id":42,"status":"in-progress"}}`)
	case r.Method == "GET" && r.URL.Path == "/v2/actions/42":
		f.polls++
		if f.result == "completed" && !f.staleResult {
			f.owner = f.next
		}
		_, _ = fmt.Fprintf(w, `{"action":{"id":42,"status":%q}}`, f.result)
	default:
		t.Errorf("unexpected API request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func TestReservedIPLifecycle(t *testing.T) {
	for _, ip := range []string{"198.51.100.8", "2001:db8::8"} {
		t.Run(ip, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, ip)
			for _, step := range []struct {
				op     route.Operation
				dry    bool
				writes int
				owner  int
			}{
				{route.Status, false, 0, 456}, {route.Destroy, true, 0, 456},
				{route.Destroy, false, 1, 0}, {route.Destroy, false, 1, 0},
				{route.Preempt, true, 1, 0}, {route.Preempt, false, 2, dropletID},
				{route.Preempt, false, 2, dropletID},
				{route.Status, false, 2, dropletID},
			} {
				p, err := plan(t.Context(), f.api, f.ip, dropletID, step.op)
				if err != nil || p.Primary != (f.owner == dropletID) {
					t.Fatalf("%s: primary %t, owner %d, error %v",
						step.op, p.Primary, f.owner, err)
				}
				var out bytes.Buffer
				if err := p.Apply(t.Context(), &out, step.dry); err != nil {
					t.Fatal(err)
				}
				if f.writes != step.writes || f.polls != f.writes ||
					f.owner != step.owner ||
					step.dry && !strings.Contains(out.String(), ip) {
					t.Fatalf("%s: writes %d, polls %d, owner %d, plan %q",
						step.op, f.writes, f.polls, f.owner, &out)
				}
			}
		})
	}
}

func TestPreemptValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*fixture)
		want string
	}{
		{"wrong region", func(f *fixture) { f.region = "sfo3" }, "region"},
		{"wrong address", func(f *fixture) { f.returnIP = "192.0.2.2" }, "address"},
		{"inactive", func(f *fixture) { f.status = "off" }, "active"},
		{"private", func(f *fixture) { f.private = true }, "public"},
		{"busy", func(f *fixture) { f.locked = true }, "locked"},
		{"bad owner", func(f *fixture) { f.owner = -1 }, "owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "198.51.100.8")
			tc.edit(f)
			_, err := plan(t.Context(), f.api, f.ip, dropletID, route.Preempt)
			if err == nil || !strings.Contains(err.Error(), tc.want) || f.writes != 0 {
				t.Fatalf("error %v, writes %d", err, f.writes)
			}
		})
	}
}

func TestReassignWithoutDetaching(t *testing.T) {
	for _, ip := range []string{"198.51.100.8", "2001:db8::8"} {
		t.Run(ip, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, ip)
			p, err := plan(t.Context(), f.api, f.ip, dropletID, route.Preempt)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Apply(t.Context(), io.Discard, false)
			if err != nil || f.writes != 1 || f.owner != dropletID {
				t.Fatalf("error %v, writes %d, owner %d", err, f.writes, f.owner)
			}
		})
	}
}

func TestMissingReservation(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write: %s %s", r.Method, r.URL)
		}
		if r.URL.Path == "/v2/droplets/123" {
			_, _ = io.WriteString(w, `{"droplet":{"id":123,"region":{"slug":"nyc3"}}}`)
			return
		}
		http.Error(w, `{"id":"not_found","message":"no reservation"}`, http.StatusNotFound)
	}))
	defer s.Close()
	api, err := godo.New(s.Client(), godo.SetBaseURL(s.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"198.51.100.8", "2001:db8::8"} {
		_, err := plan(t.Context(), api, netip.MustParseAddr(ip), dropletID, route.Destroy)
		if err == nil || !strings.Contains(err.Error(), "no reservation") {
			t.Fatalf("%s: %v", ip, err)
		}
	}
}

func TestActionFailure(t *testing.T) {
	for _, tc := range []struct {
		name, result, want string
		stale              bool
	}{
		{"failed action", "errored", "errored", false},
		{"unknown status", "unexpected", "unexpected", false},
		{"unconfirmed owner", "completed", "confirm", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "2001:db8::8")
			f.result, f.staleResult = tc.result, tc.stale
			p, err := plan(t.Context(), f.api, f.ip, dropletID, route.Preempt)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Apply(t.Context(), io.Discard, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || f.writes != 1 {
				t.Fatalf("error %v, writes %d", err, f.writes)
			}
		})
	}
}

func TestActionDeadline(t *testing.T) {
	f := newFixture(t, "198.51.100.8")
	f.result = "in-progress"
	p, err := plan(t.Context(), f.api, f.ip, dropletID, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err = p.Apply(ctx, io.Discard, false)
	if !errors.Is(err, context.DeadlineExceeded) || f.writes != 1 {
		t.Fatalf("error %v, writes %d", err, f.writes)
	}
}

func TestInvalidOptions(t *testing.T) {
	t.Setenv("DIGITALOCEAN_TOKEN", "")
	for _, tc := range []struct {
		o    route.Options
		want string
	}{
		{route.Options{Tables: []string{"table"}}, "--table"},
		{route.Options{IgnoreMain: true}, "--ignore-main-table"},
		{route.Options{Interface: "eth0"}, "--interface"},
		{route.Options{Subnet: "subnet"}, "--subnet"},
		{route.Options{TargetIP: netip.MustParseAddr("10.0.0.1")}, "--target-ip"},
		{route.Options{Region: "nyc3"}, "--region"},
		{route.Options{Project: "project"}, "--project"},
		{route.Options{Zone: "zone"}, "--zone"},
		{route.Options{Instance: "-1"}, "--instance"},
		{route.Options{Instance: "abc"}, "--instance"},
		{route.Options{Instance: "0"}, "--instance"},
		{route.Options{Instance: "123"}, "DIGITALOCEAN_TOKEN"},
	} {
		tc.o.IP = netip.MustParseAddr("198.51.100.8")
		_, err := Plan(t.Context(), tc.o, route.Status)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.want, err)
		}
	}
}
