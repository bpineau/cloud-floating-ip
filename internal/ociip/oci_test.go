package ociip

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/oracle/oci-go-sdk/v65/common"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const (
	instance = "ocid1.instance.oc1.phx.example"
	subnet   = "ocid1.subnet.oc1.phx.example"
	nic      = "ocid1.vnic.oc1.phx.example"
	oldNIC   = "ocid1.vnic.oc1.phx.previous"
)

type fixture struct {
	address, owner, endpoint        string
	lifetime, vmState, etag         string
	prefix                          int
	primary, duplicate, staleResult bool
	writes                          int
	postWriteStates                 []string
}

func (f *fixture) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	path := strings.TrimPrefix(r.URL.Path, "/20160918")
	switch {
	case path == "/instances/"+instance:
		writeJSON(t, w, map[string]string{"id": instance, "compartmentId": "compute",
			"lifecycleState": f.vmState})
	case path == "/vnicAttachments":
		if q.Get("instanceId") != instance || q.Get("compartmentId") != "compute" {
			t.Errorf("unscoped VNIC query: %v", q)
		}
		if q.Get("page") == "" {
			w.Header().Set("opc-next-page", "2")
			writeJSON(t, w, []string{})
			return
		}
		attachments := []map[string]string{{"instanceId": instance, "vnicId": nic,
			"lifecycleState": "ATTACHED"}}
		if f.duplicate {
			attachments = append(attachments, map[string]string{"instanceId": instance,
				"vnicId": oldNIC, "lifecycleState": "ATTACHED"})
		}
		writeJSON(t, w, attachments)
	case path == "/vnics/"+nic || path == "/vnics/"+oldNIC:
		v4, v6 := "10.0.0.2", "fd42::2"
		if path == "/vnics/"+oldNIC {
			v4, v6 = "10.0.0.3", "fd42::3"
		}
		writeJSON(t, w, map[string]any{"id": strings.TrimPrefix(path, "/vnics/"),
			"subnetId": subnet, "privateIp": v4, "lifecycleState": "AVAILABLE",
			"ipv6Addresses": []string{v6}})
	case path == f.endpoint:
		if q.Get("subnetId") != subnet || q.Get("ipAddress") != f.address {
			t.Errorf("unscoped IP lookup: %v", q)
		}
		if q.Get("page") == "" {
			w.Header().Set("opc-next-page", "2")
			writeJSON(t, w, []string{})
			return
		}
		writeJSON(t, w, []map[string]any{f.object()})
	case path == f.endpoint+"/service" && r.Method == http.MethodGet:
		w.Header().Set("etag", f.etag)
		writeJSON(t, w, f.response())
	case path == f.endpoint+"/service" && r.Method == http.MethodPut,
		path == f.endpoint+"/service/actions/detach" && r.Method == http.MethodPost:
		if r.Header.Get("if-match") != f.etag {
			w.WriteHeader(http.StatusPreconditionFailed)
			writeJSON(t, w, map[string]string{"code": "NoEtagMatch",
				"message": "stale"})
			return
		}
		if r.Method == http.MethodPut {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				len(body) != 1 || body["vnicId"] != nic {
				t.Errorf("unexpected update %v: %v", body, err)
			}
			f.owner = nic
		} else {
			f.owner = ""
		}
		f.writes++
		result := f.response()
		if f.staleResult {
			result["vnicId"], result["ipState"] = oldNIC, "ASSIGNED"
		}
		writeJSON(t, w, result)
	default:
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func (f *fixture) response() map[string]any {
	ip := f.object()
	if f.writes > 0 && len(f.postWriteStates) > 0 {
		ip["lifecycleState"] = f.postWriteStates[0]
		f.postWriteStates = f.postWriteStates[1:]
	}
	return ip
}

func (f *fixture) object() map[string]any {
	ip := map[string]any{"id": "service", "subnetId": subnet, "ipAddress": f.address,
		"isPrimary": f.primary, "lifetime": f.lifetime, "cidrPrefixLength": f.prefix,
		"ipState": "AVAILABLE", "lifecycleState": "AVAILABLE"}
	if f.owner != "" {
		ip["vnicId"], ip["ipState"] = f.owner, "ASSIGNED"
	}
	return ip
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

func newFixture(t *testing.T, ip string) (*fixture, clients, route.Options) {
	t.Helper()
	addr := netip.MustParseAddr(ip)
	f := &fixture{address: ip, owner: oldNIC, endpoint: "/privateIps", lifetime: "RESERVED",
		vmState: "RUNNING", etag: "revision1", prefix: addr.BitLen()}
	if addr.Is6() {
		f.endpoint = "/ipv6"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(t, w, r)
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	config := common.NewRawConfigurationProvider("tenant", "user", "us-phoenix-1", "fixture",
		string(pem.EncodeToMemory(block)), nil)
	api, err := newClients(config, "")
	if err != nil {
		t.Fatal(err)
	}
	api.compute.Host, api.network.Host = server.URL, server.URL
	return f, api, route.Options{IP: addr, Instance: instance}
}

func TestReservedAddressLifecycle(t *testing.T) {
	for _, ip := range []string{"10.0.0.50", "fd42::50"} {
		t.Run(ip, func(t *testing.T) {
			f, api, o := newFixture(t, ip)
			for _, step := range []struct {
				op     route.Operation
				dry    bool
				writes int
				owner  string
			}{
				{route.Status, false, 0, oldNIC}, {route.Preempt, true, 0, oldNIC},
				{route.Preempt, false, 1, nic}, {route.Preempt, false, 1, nic},
				{route.Destroy, true, 1, nic}, {route.Destroy, false, 2, ""},
				{route.Destroy, false, 2, ""}, {route.Preempt, false, 3, nic},
			} {
				p, err := api.plan(t.Context(), o, step.op)
				if err != nil {
					t.Fatal(err)
				}
				if p.Primary != (f.owner == nic) {
					t.Fatalf("%s: wrong status for owner %q", step.op, f.owner)
				}
				var out bytes.Buffer
				if err := p.Apply(t.Context(), &out, step.dry); err != nil {
					t.Fatal(err)
				}
				if f.writes != step.writes || f.owner != step.owner ||
					step.dry && !strings.Contains(out.String(), ip) {
					t.Fatalf("%s: owner %q, writes %d, plan %q",
						step.op, f.owner, f.writes, out.String())
				}
			}
		})
	}
}

func TestStalePlan(t *testing.T) {
	f, api, o := newFixture(t, "10.0.0.50")
	for _, op := range []route.Operation{route.Preempt, route.Destroy} {
		p, err := api.plan(t.Context(), o, op)
		if err != nil {
			t.Fatal(err)
		}
		f.etag += "x"
		if err := p.Apply(t.Context(), io.Discard, false); err == nil || f.writes != 0 {
			t.Fatalf("%s: stale plan changed the reservation: %v", op, err)
		}
	}
}

func TestUnconfirmedAssignment(t *testing.T) {
	for _, ip := range []string{"10.0.0.50", "fd42::50"} {
		f, api, o := newFixture(t, ip)
		f.staleResult = true
		for _, op := range []route.Operation{route.Preempt, route.Destroy} {
			p, err := api.plan(t.Context(), o, op)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Apply(t.Context(), io.Discard, false); err == nil {
				t.Errorf("%s %s reported success with the wrong owner", ip, op)
			}
		}
	}
}

func TestIPv6WriteLifecycle(t *testing.T) {
	for _, op := range []route.Operation{route.Preempt, route.Destroy} {
		for _, final := range []string{"AVAILABLE", "TERMINATING"} {
			t.Run(string(op)+"/"+final, func(t *testing.T) {
				t.Parallel()
				f, api, o := newFixture(t, "fd42::50")
				f.postWriteStates = []string{"PROVISIONING", final}
				p, err := api.plan(t.Context(), o, op)
				if err != nil {
					t.Fatal(err)
				}
				err = p.Apply(t.Context(), io.Discard, false)
				if (err == nil) != (final == "AVAILABLE") ||
					len(f.postWriteStates) != 0 || f.writes != 1 {
					t.Fatalf("final %s: %v, unread states %v, writes %d",
						final, err, f.postWriteStates, f.writes)
				}
			})
		}
	}
}

func TestUnsafeTarget(t *testing.T) {
	f, api, o := newFixture(t, "10.0.0.50")
	base := *f
	for _, mutate := range []func(){
		func() { f.vmState = "STOPPED" }, func() { f.lifetime = "EPHEMERAL" },
		func() { f.primary = true }, func() { f.prefix = 28 },
		func() { f.duplicate = true }, func() { f.etag = "" },
	} {
		*f = base
		mutate()
		if _, err := api.plan(t.Context(), o, route.Preempt); err == nil {
			t.Errorf("accepted unsafe takeover: %+v", f)
		}
	}
	*f = base
	f.duplicate = true
	o.Interface = nic
	if _, err := api.plan(t.Context(), o, route.Preempt); err != nil {
		t.Errorf("explicit interface did not resolve ambiguity: %v", err)
	}
	o.Interface = ""
	for _, selector := range []string{"10.0.0.3", "fd42::3"} {
		o.TargetIP = netip.MustParseAddr(selector)
		p, err := api.plan(t.Context(), o, route.Status)
		if err != nil || !p.Primary {
			t.Errorf("selector %s: primary=%v, error=%v", selector, p.Primary, err)
		}
	}
	o.Subnet, o.TargetIP = "another-subnet", netip.Addr{}
	if _, err := api.plan(t.Context(), o, route.Destroy); err == nil {
		t.Error("planned to detach an address outside the selected subnet")
	}
}
