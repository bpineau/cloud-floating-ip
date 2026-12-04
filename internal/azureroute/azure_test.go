package azureroute

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const (
	subscription = "/subscriptions/00000000-0000-0000-0000-000000000001"
	computeGroup = subscription + "/resourceGroups/apps/providers/Microsoft.Compute"
	servers      = computeGroup + "/virtualMachines/"
	network      = subscription + "/resourceGroups/net/providers/Microsoft.Network/"
	vnet         = network + "virtualNetworks/production"
	tables       = network + "routeTables/"
	nics         = network + "networkInterfaces/"
)

type fixture struct {
	t       *testing.T
	server  *httptest.Server
	routes  map[string]map[string]armnetwork.Route
	writes  []string
	power   string
	owner   string
	ipState string
	forward bool
	fail    string
	async   string
	polls   int
	multi   bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, power: "running", forward: true, ipState: "Succeeded",
		routes: map[string]map[string]armnetwork.Route{"one": {}, "two": {}}}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fixture) plan(o route.Options, op route.Operation) (route.Plan, error) {
	vm, err := resourceID(o.Instance, vmType, "")
	if err != nil {
		return route.Plan{}, err
	}
	var opts arm.ClientOptions
	opts.Transport = f.server.Client()
	opts.Retry.MaxRetries = -1
	opts.Cloud.Services = map[cloud.ServiceName]cloud.ServiceConfiguration{
		cloud.ResourceManager: {Endpoint: f.server.URL, Audience: f.server.URL},
	}
	return plan(f.t.Context(), o, op, vm, &fake.TokenCredential{}, opts)
}

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") == "" || r.URL.Query().Get("api-version") == "" {
		f.t.Error("missing ARM authorization or API version")
	}
	switch path := r.URL.Path; {
	case r.Method == "GET" && strings.HasPrefix(path, servers):
		name := strings.TrimPrefix(path, servers)
		refs := []map[string]string{{"id": nics + name}}
		if f.multi {
			refs = append(refs, map[string]string{"id": nics + "other"})
		}
		view := ""
		if r.URL.Query().Get("$expand") == "instanceView" {
			view = fmt.Sprintf(
				`"instanceView":{"statuses":[{"code":"PowerState/%s"}]},`,
				f.power)
		}
		raw, _ := json.Marshal(refs)
		_, _ = fmt.Fprintf(w, `{"properties":{%s
"networkProfile":{"networkInterfaces":%s}}}`,
			view, raw)
	case r.Method == "GET" && path == nics+"other":
		_, _ = fmt.Fprintf(w, `{"properties":{"virtualMachine":{"id":%q},
"ipConfigurations":[{"properties":{"privateIPAddress":"10.1.0.4","subnet":{"id":%q}}}]}}`,
			servers+"a", vnet+"/subnets/management")
	case r.Method == "GET" && strings.HasPrefix(path, nics):
		owner := f.owner
		if owner == "" {
			owner = servers + strings.TrimPrefix(path, nics)
		}
		last := 1
		if path == nics+"b" {
			last = 2
		}
		_, _ = fmt.Fprintf(w, `{"properties":{
"enableIPForwarding":%t,"virtualMachine":{"id":%q},
"provisioningState":"Succeeded","ipConfigurations":[
{"properties":{"privateIPAddress":"10.0.0.%d","subnet":{"id":%q}}},
{"properties":{"privateIPAddress":"fd10::%d/128","subnet":{"id":%q},"provisioningState":%q}}]}}`,
			f.forward, owner, last, vnet+"/subnets/candidates",
			last, vnet+"/subnets/candidates", f.ipState)
	case r.Method == "GET" && path == vnet+"/subnets":
		if r.URL.Query().Has("page") {
			_, _ = fmt.Fprintf(w, `{"value":[{"properties":{"routeTable":{"id":%q}}},
{"properties":{}},{"properties":{"routeTable":{"id":%q}}}]}`, tables+"one", tables+"two")
		} else {
			_, _ = fmt.Fprintf(w, `{"value":[{"properties":{"routeTable":{"id":%q}}}],
"nextLink":%q}`, tables+"one", f.server.URL+path+"?page=2&api-version=test")
		}
	case strings.HasPrefix(path, tables):
		f.serveRoute(w, r)
	case r.Method == "GET" && path == "/operations/route":
		f.polls++
		_, _ = fmt.Fprintf(w, `{"status":%q,
"error":{"code":"TestFailure","message":"failed"}}`, f.async)
	default:
		f.t.Errorf("unexpected ARM request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func (f *fixture) serveRoute(w http.ResponseWriter, r *http.Request) {
	table, tail, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, tables), "/routes")
	entries := f.routes[table]
	name := strings.TrimPrefix(tail, "/")
	switch {
	case entries == nil:
		http.NotFound(w, r)
	case r.Method == "GET" && name == "":
		list := armnetwork.RouteListResult{Value: []*armnetwork.Route{}}
		for _, entry := range entries {
			list.Value = append(list.Value, &entry)
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == "PUT" && name != "":
		f.writes = append(f.writes, "PUT "+table)
		if f.fail == table {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		var entry armnetwork.Route
		if err := json.NewDecoder(r.Body).Decode(&entry); err != nil {
			f.t.Error(err)
			return
		}
		entry.Name = &name
		entry.Properties.ProvisioningState = to.Ptr(armnetwork.ProvisioningStateSucceeded)
		entries[name] = entry
		if f.async != "" {
			w.Header().Set("Azure-AsyncOperation", f.server.URL+
				"/operations/route?api-version=test")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"properties":{"provisioningState":"Updating"}}`)
		} else {
			_ = json.NewEncoder(w).Encode(entry)
		}
	case r.Method == "GET" && name != "":
		_ = json.NewEncoder(w).Encode(entries[name])
	case r.Method == "DELETE" && name != "":
		f.writes = append(f.writes, "DELETE "+table)
		delete(entries, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected route request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func TestHandover(t *testing.T) {
	for _, tc := range []struct{ ip, name, first, second string }{
		{"10.200.0.50", "cloud-floating-ip-0ac80032", "10.0.0.1", "10.0.0.2"},
		{"fd42::50", "cloud-floating-ip-fd420000000000000000000000000050",
			"fd10::1", "fd10::2"},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			f := newFixture(t)
			o := route.Options{IP: netip.MustParseAddr(tc.ip), Instance: servers + "a"}
			run := func(op route.Operation, dry, primary bool,
				writes ...string,
			) string {
				t.Helper()
				f.writes = nil
				p, err := f.plan(o, op)
				if err != nil || p.Primary != primary {
					t.Fatalf("%s: primary=%t, want %t; error=%v",
						op, p.Primary, primary, err)
				}
				var out bytes.Buffer
				if err := p.Apply(t.Context(), &out, dry); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(f.writes, writes) {
					t.Fatalf("%s: writes %v, want %v", op, f.writes, writes)
				}
				return out.String()
			}
			check := func(table, hop string) {
				t.Helper()
				entry, ok := f.routes[table][tc.name]
				props := entry.Properties
				kind := armnetwork.RouteNextHopTypeVirtualAppliance
				if !ok || *props.AddressPrefix != o.Destination().String() ||
					*props.NextHopIPAddress != hop ||
					*props.NextHopType != kind {
					t.Fatalf("unexpected route in %s: %+v", table, entry)
				}
			}
			run(route.Status, false, false)
			out := run(route.Preempt, true, false)
			if strings.Count(out, "create ") != 2 {
				t.Fatalf("unexpected dry run: %s", out)
			}
			run(route.Preempt, false, false, "PUT one", "PUT two")
			check("one", tc.first)
			run(route.Preempt, false, true)
			o.Instance = servers + "b"
			o.Tables = []string{strings.ToUpper(tables + "two"), tables + "two"}
			run(route.Preempt, false, false, "PUT two")
			check("one", tc.first)
			check("two", tc.second)
			run(route.Status, false, true)
			o.Tables = nil
			run(route.Status, false, false)
			run(route.Destroy, true, false)
			run(route.Destroy, false, false, "DELETE one", "DELETE two")
			run(route.Destroy, false, false)
		})
	}
}

func TestPreflightAndRetry(t *testing.T) {
	f := newFixture(t)
	o := route.Options{IP: netip.MustParseAddr("fd42::50"), Instance: servers + "a"}
	reject := func(reason string) {
		t.Helper()
		p, err := f.plan(o, route.Preempt)
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
		if err := p.Apply(t.Context(), io.Discard, false); err != nil || len(f.writes) > 0 {
			t.Fatalf("preflight produced writes %v, error %v", f.writes, err)
		}
	}
	f.forward = false
	reject("IP forwarding")
	f.forward, f.power = true, "deallocated"
	reject("running")
	f.power = "running"
	f.owner = servers + "other"
	reject("attached")
	f.owner, f.ipState = "", "Updating"
	reject("Updating")
	f.ipState = "Succeeded"
	o.Tables = []string{tables + "one", tables + "elsewhere"}
	reject("not attached")
	o.Tables = nil
	f.routes["two"]["foreign"] = armnetwork.Route{Name: to.Ptr("foreign"),
		Properties: &armnetwork.RoutePropertiesFormat{
			AddressPrefix: to.Ptr("fd42::50/128")}}
	reject("conflicts")
	delete(f.routes["two"], "foreign")
	f.fail = "two"
	p, err := f.plan(o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err == nil {
		t.Fatal("expected second table update to fail")
	}
	f.fail, f.writes = "", nil
	p, err = f.plan(o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err != nil ||
		!slices.Equal(f.writes, []string{"PUT two"}) {
		t.Fatalf("retry wrote %v, error=%v", f.writes, err)
	}
}

func TestInterfaceSelection(t *testing.T) {
	f := newFixture(t)
	f.multi = true
	o := route.Options{IP: netip.MustParseAddr("10.200.0.50"), Instance: servers + "a"}
	if _, err := f.plan(o, route.Preempt); err == nil {
		t.Fatal("expected an ambiguous IPv4 interface")
	}
	for _, sel := range []route.Options{
		{Interface: "A"}, {Subnet: "CANDIDATES"},
		{TargetIP: netip.MustParseAddr("fd10::1")},
	} {
		sel.IP, sel.Instance = o.IP, o.Instance
		if _, err := f.plan(sel, route.Preempt); err != nil {
			t.Fatal(err)
		}
	}
	o.IP = netip.MustParseAddr("fd42::50")
	if _, err := f.plan(o, route.Preempt); err != nil {
		t.Fatalf("single eligible IPv6 interface: %v", err)
	}
}

func TestMetadata(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata") != "true" {
			t.Error("missing metadata header")
		}
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusGone) // IMDS can be updating.
			return
		}
		_, _ = fmt.Fprint(w, servers+"a")
	}))
	defer s.Close()
	id, err := instanceID(t.Context(), s.Client(), s.URL)
	if err != nil || id != servers+"a" || calls != 2 {
		t.Fatalf("metadata returned %q, error=%v", id, err)
	}
}

func TestWaitForAzureOperation(t *testing.T) {
	for _, status := range []string{"Succeeded", "Failed"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)
			f.async = status
			o := route.Options{IP: netip.MustParseAddr("fd42::50"),
				Instance: servers + "b", Tables: []string{tables + "two"}}
			p, err := f.plan(o, route.Preempt)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Apply(t.Context(), io.Discard, false)
			if (err != nil) != (status == "Failed") || f.polls != 1 {
				t.Fatalf("operation %s, polls=%d, error=%v", status, f.polls, err)
			}
		})
	}
}

func TestReservedDestination(t *testing.T) {
	o := route.Options{IP: netip.MustParseAddr("168.63.129.16")}
	_, err := Plan(t.Context(), o, route.Preempt)
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected a platform address error, got %v", err)
	}
}
