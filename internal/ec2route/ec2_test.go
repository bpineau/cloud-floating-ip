package ec2route

import (
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/bpineau/cloud-floating-ip/internal/route"
)

const instanceXML = `<reservationSet><item><instancesSet><item><instanceId>i-target</instanceId>
<instanceState><name>running</name></instanceState>
<networkInterfaceSet><item><networkInterfaceId>eni-a</networkInterfaceId><vpcId>vpc-a</vpcId>
<privateIpAddress>10.1.0.2</privateIpAddress>
<status>in-use</status><sourceDestCheck>false</sourceDestCheck></item>
<item><networkInterfaceId>eni-b</networkInterfaceId><vpcId>vpc-a</vpcId>
<ipv6AddressesSet><item><ipv6Address>fd12::2</ipv6Address></item>
<item><ipv6Address>fd12::3</ipv6Address></item></ipv6AddressesSet>
<ipv6PrefixSet><item><ipv6Prefix>fd12:1::/80</ipv6Prefix></item></ipv6PrefixSet>
<status>in-use</status><sourceDestCheck>false</sourceDestCheck></item></networkInterfaceSet>
</item></instancesSet></item></reservationSet>`

func TestPlanUsesEverySelectedTableAndTheExactENI(t *testing.T) {
	for _, ip := range []string{"10.200.0.50", "fd42::50"} {
		t.Run(ip, func(t *testing.T) { testTableOperations(t, netip.MustParseAddr(ip)) })
	}
}

func testTableOperations(t *testing.T, ip netip.Addr) {
	t.Helper()
	for _, op := range []route.Operation{route.Status, route.Preempt, route.Destroy} {
		t.Run(string(op), func(t *testing.T) {
			f := &fixture{t: t, ipv6: ip.Is6()}
			client := ec2.New(ec2.Options{
				Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				HTTPClient: f,
			})
			cfg := route.Options{IP: ip, Instance: "i-target"}
			if ip.Is6() {
				cfg.TargetIP = netip.MustParseAddr("fd12::3")
			}
			p, err := plan(t.Context(), client, cfg, op)
			if err != nil || p.Primary {
				t.Fatalf("primary=%v, error=%v", p.Primary, err)
			}
			if err := p.Apply(t.Context(), io.Discard, false); err != nil {
				t.Fatal(err)
			}
			want := map[route.Operation][]string{
				route.Preempt: {"ReplaceRoute rtb-a", "CreateRoute rtb-b"},
				route.Destroy: {"DeleteRoute rtb-a", "DeleteRoute rtb-c"},
			}
			if !slices.Equal(f.writes, want[op]) {
				t.Fatalf("writes %v, want %v", f.writes, want[op])
			}
		})
	}
}

func tablesXML(token string) string {
	entry := func(field, cidr, eni string) string {
		if eni == "" {
			return ""
		}
		return fmt.Sprintf(`<item><%[1]s>%[2]s</%[1]s>
<networkInterfaceId>%[3]s</networkInterfaceId><origin>CreateRoute</origin>
<state>active</state></item>`, field, cidr, eni)
	}
	table := func(id, eni4, eni6, assoc string) string {
		return "<item><routeTableId>" + id + "</routeTableId><associationSet>" +
			assoc + "</associationSet><routeSet>" +
			entry("destinationCidrBlock", "10.200.0.50/32", eni4) +
			entry("destinationIpv6CidrBlock", "fd42::/64", "eni-other") +
			entry("destinationIpv6CidrBlock", "fd42:0:0:0:0:0:0:50/128", eni6) +
			"</routeSet></item>"
	}
	const main = "<item><main>true</main></item>"
	const subnet = "<item><subnetId>subnet-client</subnetId></item>"
	const edge = "<item><gatewayId>igw-123</gatewayId></item>"
	if token == "" {
		return "<nextToken>more</nextToken><routeTableSet>" +
			table("rtb-a", "eni-old", "eni-old", main) + "</routeTableSet>"
	}
	return "<routeTableSet>" + table("rtb-b", "", "", subnet) +
		table("rtb-c", "eni-a", "eni-b", subnet) + table("rtb-edge", "", "", edge) +
		table("rtb-unused", "eni-staged", "eni-staged", "") + "</routeTableSet>"
}

type fixture struct {
	t       *testing.T
	writes  []string
	stopped bool
	ipv6    bool
}

func (f *fixture) Do(r *http.Request) (*http.Response, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	action := r.Form.Get("Action")
	var body string
	switch action {
	case "DescribeInstances":
		body = instanceXML
		if f.stopped {
			body = strings.Replace(body, ">running<", ">stopped<", 1)
		}
	case "DescribeRouteTables":
		if r.Form.Get("Filter.1.Value.1") != "vpc-a" {
			f.t.Error("missing VPC filter")
		}
		body = tablesXML(r.Form.Get("NextToken"))
	default:
		f.writes = append(f.writes, action+" "+r.Form.Get("RouteTableId"))
		field, other := "DestinationCidrBlock", "DestinationIpv6CidrBlock"
		cidr, eni := "10.200.0.50/32", "eni-a"
		if f.ipv6 {
			field, other = other, field
			cidr, eni = "fd42::50/128", "eni-b"
		}
		if r.Form.Get(field) != cidr || r.Form.Has(other) {
			f.t.Errorf("wrong destination %v", r.Form)
		}
		if action != "DeleteRoute" && r.Form.Get("NetworkInterfaceId") != eni {
			f.t.Error("wrong target ENI")
		}
		body = "<return>true</return>"
	}
	body = "<" + action + "Response>" + body + "</" + action + "Response>"
	return &http.Response{StatusCode: 200, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestExplicitTableScope(t *testing.T) {
	f := &fixture{t: t}
	client := ec2.New(ec2.Options{
		Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: f,
	})
	cfg := route.Options{IP: netip.MustParseAddr("10.200.0.50"),
		Instance: "i-target", Tables: []string{"rtb-c"}}
	p, err := plan(t.Context(), client, cfg, route.Preempt)
	if err != nil || !p.Primary {
		t.Fatalf("primary=%v, error=%v", p.Primary, err)
	}
	if err := p.Apply(t.Context(), io.Discard, false); err != nil || len(f.writes) > 0 {
		t.Fatalf("unexpected writes %v, error=%v", f.writes, err)
	}
	cfg.Tables = []string{"rtb-b", "rtb-missing"}
	if _, err := plan(t.Context(), client, cfg, route.Preempt); err == nil {
		t.Fatal("accepted a list that included a missing route table")
	}
	cfg.Tables = []string{"rtb-unused"}
	if _, err := plan(t.Context(), client, cfg, route.Preempt); err != nil {
		t.Fatalf("explicitly selected unused table: %v", err)
	}
	cfg.Tables = []string{"rtb-edge"}
	if _, err := plan(t.Context(), client, cfg, route.Preempt); err == nil {
		t.Fatal("accepted gateway route table")
	}
}

func TestStoppedInstanceCannotPreempt(t *testing.T) {
	f := &fixture{t: t, stopped: true}
	client := ec2.New(ec2.Options{
		Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: f,
	})
	cfg := route.Options{IP: netip.MustParseAddr("10.200.0.50"), Instance: "i-target"}
	_, err := plan(t.Context(), client, cfg, route.Preempt)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected preempt to reject a stopped instance, got %v", err)
	}
}

func TestIPv6RouteViaDelegatedPrefix(t *testing.T) {
	f := &fixture{t: t, ipv6: true}
	client := ec2.New(ec2.Options{
		Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: f,
	})
	cfg := route.Options{IP: netip.MustParseAddr("fd42::50"), Instance: "i-target",
		TargetIP: netip.MustParseAddr("fd12:1::beef"), Tables: []string{"rtb-c"}}
	p, err := plan(t.Context(), client, cfg, route.Status)
	if err != nil || !p.Primary {
		t.Fatalf("primary=%v, error=%v", p.Primary, err)
	}
}

func TestAWSReservedIPv6Range(t *testing.T) {
	cfg := route.Options{IP: netip.MustParseAddr("fd00:ec2::254")}
	if _, err := Plan(t.Context(), cfg, route.Preempt); err == nil ||
		!strings.Contains(err.Error(), "fd00:ec2::/32") {
		t.Fatalf("expected a reserved range error, got %v", err)
	}
}
