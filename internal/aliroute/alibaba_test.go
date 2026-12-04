package aliroute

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
	"strings"
	"testing"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/dara"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

type fakeVPC struct {
	entries map[string]map[string]any
	v6      []string
	writes  []string
	checked bool
	fail    string
	pending bool
}

func (f *fakeVPC) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	if q.Get("RegionId") != "cn-test" {
		t.Errorf("unscoped request: %s", r.URL)
	}
	action := r.Header.Get("x-acs-action")
	table := q.Get("RouteTableId")
	var result any
	switch action {
	case "DescribeInstances":
		if q.Get("InstanceIds") != `["i-test"]` {
			t.Errorf("instance filter: %v", q)
		}
		result = map[string]any{"Instances": map[string]any{"Instance": []any{
			map[string]string{"InstanceId": "i-test", "Status": "Running"},
		}}}
	case "DescribeNetworkInterfaces":
		if q.Get("InstanceId") != "i-test" {
			t.Errorf("ENI filter: %v", q)
		}
		var ips []map[string]string
		for _, addr := range f.v6 {
			ips = append(ips, map[string]string{"Ipv6Address": addr})
		}
		v := map[string]any{"InstanceId": "i-test", "VpcId": "vpc-1", "VSwitchId": "vsw-1",
			"NetworkInterfaceId": "eni-a", "Type": "Primary", "Status": "InUse",
			"SourceDestCheck": f.checked, "PrivateIpAddress": "10.0.0.3",
			"Ipv6Sets": map[string]any{"Ipv6Set": ips},
			"Ipv6PrefixSets": map[string]any{"Ipv6PrefixSet": []any{
				map[string]string{"Ipv6Prefix": "fd42:abcd::/80"},
			}}}
		page := map[string]any{}
		items := []any{v}
		if q.Get("NextToken") == "" {
			page["NextToken"] = "page2"
		} else {
			v["NetworkInterfaceId"], v["Type"] = "eni-b", "Secondary"
			v["PrivateIpSets"] = map[string]any{"PrivateIpSet": []any{
				map[string]string{"PrivateIpAddress": "10.0.0.7"},
			}}
		}
		page["NetworkInterfaceSets"] = map[string]any{"NetworkInterfaceSet": items}
		result = page
	case "DescribeRouteTableList":
		if q.Get("VpcId") != "vpc-1" {
			t.Errorf("table filter: %v", q)
		}
		tables := []any{}
		for _, id := range []string{"vtb-a", "vtb-b", "vtb-gw", "vtb-unused"} {
			kind := "VSwitch"
			if id == "vtb-gw" {
				kind = "Gateway"
			}
			switches := []string{"vsw-1"}
			if id == "vtb-unused" {
				switches = nil
			}
			tables = append(tables, map[string]any{"RouteTableId": id,
				"VpcId": "vpc-1", "Status": "Available", "AssociateType": kind,
				"VSwitchIds": map[string]any{"VSwitchId": switches},
			})
		}
		result = map[string]any{"RouterTableList": map[string]any{
			"RouterTableListType": tables}, "PageNumber": 1, "TotalCount": len(tables)}
	case "DescribeRouteEntryList":
		if table == "vtb-gw" || q.Get("DestinationCidrBlock") == "" {
			t.Errorf("wrong route query: %v", q)
		}
		items := []any{}
		if e := f.entries[table]; e != nil {
			if f.pending {
				e["Status"] = "Pending"
			}
			items = append(items, e)
		}
		result = map[string]any{"RouteEntrys": map[string]any{"RouteEntry": items}}
	case "CreateRouteEntry", "ModifyRouteEntry", "DeleteRouteEntry":
		if table == "" {
			table = strings.TrimPrefix(q.Get("RouteEntryId"), "rte-")
		}
		if table == f.fail {
			w.WriteHeader(http.StatusBadRequest)
			result = map[string]string{"Code": "TaskConflict", "Message": "busy"}
			break
		}
		f.writes = append(f.writes, action+" "+table)
		if action == "CreateRouteEntry" {
			if q.Get("NextHopType") != "Instance" || q.Get("NextHopId") != "i-test" {
				t.Errorf("expected the primary ENI's instance as next hop: %v", q)
			}
			f.entries[table] = map[string]any{"RouteEntryId": "rte-" + table,
				"RouteEntryName": q.Get("RouteEntryName"), "Status": "Available",
				"RouteTableId": table, "Type": "Custom", "Origin": "CustomCreate",
				"DestinationCidrBlock": q.Get("DestinationCidrBlock")}
			result = map[string]string{"RouteEntryId": "rte-" + table}
		} else if q.Get("RouteEntryId") != "rte-"+table {
			t.Errorf("write without the discovered route ID: %v", q)
		}
		switch action {
		case "DeleteRouteEntry":
			if q.Get("NextHopId") != "eni-b" {
				t.Errorf("expected deletion to use the current next hop: %v", q)
			}
			delete(f.entries, table)
		default:
			prefix := ""
			if action == "ModifyRouteEntry" {
				prefix = "New"
				if q.Get("NewNextHopType") != "NetworkInterface" ||
					q.Get("NewNextHopId") != "eni-b" {
					t.Errorf("expected secondary ENI as next hop: %v", q)
				}
			}
			f.entries[table]["NextHops"] = map[string]any{"NextHop": []any{
				map[string]string{"NextHopId": q.Get(prefix + "NextHopId"),
					"NextHopType": q.Get(prefix + "NextHopType")},
			}}
		}
	default:
		t.Errorf("unexpected API action %q", action)
		w.WriteHeader(http.StatusBadRequest)
	}
	if result == nil {
		result = map[string]string{"RequestId": "example"}
	}
	if err := json.NewEncoder(w).Encode(result); err != nil {
		t.Error(err)
	}
}

func setup(t *testing.T, ip string) (*fakeVPC, *clients, route.Options) {
	t.Helper()
	f := &fakeVPC{entries: map[string]map[string]any{}, v6: []string{"fd42::1"}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(t, w, r)
	}))
	t.Cleanup(s.Close)
	cfg := &openapi.Config{
		AccessKeyId: dara.String("test"), AccessKeySecret: dara.String("test"),
		RegionId: dara.String("cn-test"), Protocol: dara.String("http"),
		Endpoint: dara.String(strings.TrimPrefix(s.URL, "http://"))}
	api, err := newClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f, api, route.Options{IP: netip.MustParseAddr(ip), Instance: "i-test",
		Region: "cn-test", Interface: "eni-a"}
}

func TestHandover(t *testing.T) {
	for _, ip := range []string{"10.200.0.50", "fd42::50"} {
		t.Run(ip, func(t *testing.T) {
			f, api, o := setup(t, ip)
			apply := func(op route.Operation, dry bool) route.Plan {
				t.Helper()
				p, err := api.plan(t.Context(), o, op)
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := p.Apply(t.Context(), &out, dry); err != nil {
					t.Fatal(err)
				}
				dest := o.Destination().String()
				if dry && !strings.Contains(out.String(), dest) {
					t.Fatalf("missing preview: %s", &out)
				}
				return p
			}
			if apply(route.Preempt, true).Primary || len(f.writes) != 0 {
				t.Fatal("dry run wrote a route or reported primary")
			}
			apply(route.Preempt, false)
			if !apply(route.Status, false).Primary || len(f.writes) != 2 {
				t.Fatalf("failed to create both routes: %v", f.writes)
			}
			apply(route.Preempt, false)
			o.Interface, o.TargetIP = "", netip.MustParseAddr("10.0.0.7")
			apply(route.Preempt, false)
			if !apply(route.Status, false).Primary || len(f.writes) != 4 ||
				f.writes[2] != "ModifyRouteEntry vtb-a" {
				t.Fatalf("expected in-place takeover: %v", f.writes)
			}
			o.Interface, o.TargetIP = "eni-a", netip.Addr{}
			apply(route.Destroy, true)
			apply(route.Destroy, false)
			apply(route.Destroy, false)
			if len(f.entries) != 0 || len(f.writes) != 6 {
				t.Fatalf("unexpected result: %v", f.writes)
			}
		})
	}
}

func TestIPv6NextHop(t *testing.T) {
	f, api, o := setup(t, "fd42::50")
	for _, ips := range [][]string{nil, {"fd42::1", "fd42::2"}, {""}, {"10.0.1.1"}} {
		f.v6 = ips
		if _, err := api.plan(t.Context(), o, route.Preempt); err == nil {
			t.Errorf("accepted IPv6 next hop with assigned addresses %v", ips)
		}
	}
}

func TestWaitBeforeChangingNextTable(t *testing.T) {
	f, api, o := setup(t, "fd42::50")
	p, err := api.plan(t.Context(), o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	f.pending = true
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	err = p.Apply(ctx, io.Discard, false)
	if !errors.Is(err, context.DeadlineExceeded) || len(f.writes) != 1 {
		t.Fatalf("pending first route: %v, %v", err, f.writes)
	}
}

func TestPartialHandover(t *testing.T) {
	f, api, o := setup(t, "fd42::50")
	p, err := api.plan(t.Context(), o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	f.fail = "vtb-b"
	if err := p.Apply(t.Context(), io.Discard, false); err == nil || len(f.writes) != 1 {
		t.Fatalf("second table: %v, %v", err, f.writes)
	}
	f.fail = ""
	p, err = api.plan(t.Context(), o, route.Preempt)
	if err != nil || p.Primary {
		t.Fatalf("incomplete handover: %+v, %v", p, err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err != nil || len(f.writes) != 2 {
		t.Fatalf("resume: %v, %v", err, f.writes)
	}
	f.entries["vtb-b"]["RouteEntryName"] = "operator-owned"
	if _, err := api.plan(t.Context(), o, route.Destroy); err == nil {
		t.Fatal("accepted a conflicting route")
	}
}

func TestScopeAndForwarding(t *testing.T) {
	f, api, o := setup(t, "10.200.0.50")
	for _, id := range []string{"vtb-gw", "vtb-unused", "vtb-elsewhere"} {
		o.Tables = []string{"vtb-a", id}
		if _, err := api.plan(t.Context(), o, route.Preempt); err == nil {
			t.Fatalf("accepted table %q", id)
		}
	}
	o.Tables = []string{"vtb-a"}
	f.checked = true
	if _, err := api.plan(t.Context(), o, route.Preempt); err == nil {
		t.Fatal("accepted ENI with source/destination checking")
	}
	f.checked = false
	o.Interface = ""
	if _, err := api.plan(t.Context(), o, route.Preempt); err == nil {
		t.Fatal("accepted an ambiguous interface")
	}
	o.Interface = "eni-a"
	p, err := api.plan(t.Context(), o, route.Preempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err != nil ||
		fmt.Sprint(f.writes) != "[CreateRouteEntry vtb-a]" {
		t.Fatalf("out-of-scope writes: %v, %v", f.writes, err)
	}
}

func TestCredentialLookupHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		<-release
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer s.Close()
	defer close(release)
	for _, k := range []string{"ALIBABA_CLOUD_ACCESS_KEY_ID", "ALIBABA_CLOUD_ACCESS_KEY_SECRET",
		"ALIBABA_CLOUD_ROLE_ARN"} {
		t.Setenv(k, "")
	}
	t.Setenv("ALIBABA_CLOUD_CLI_PROFILE_DISABLED", "true")
	t.Setenv("ALIBABA_CLOUD_ECS_METADATA_DISABLED", "true")
	t.Setenv("ALIBABA_CLOUD_CREDENTIALS_FILE", t.TempDir()+"/missing")
	t.Setenv("ALIBABA_CLOUD_CREDENTIALS_URI", s.URL)

	done := make(chan error, 1)
	go func() {
		_, err := Plan(ctx, route.Options{IP: netip.MustParseAddr("10.0.0.50"),
			Instance: "i-test", Region: "cn-test"}, route.Status)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("credential lookup: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt credential lookup")
	}
}
