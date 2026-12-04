package ec2route

import (
	"fmt"
	"io"
	"net/http"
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
<status>in-use</status><sourceDestCheck>false</sourceDestCheck></item></networkInterfaceSet>
</item></instancesSet></item></reservationSet>`

func TestPlanUsesEverySelectedTableAndTheExactENI(t *testing.T) {
	for _, op := range []route.Operation{route.Status, route.Preempt, route.Destroy} {
		t.Run(string(op), func(t *testing.T) {
			f := &fixture{t: t}
			client := ec2.New(ec2.Options{
				Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				HTTPClient: f,
			})
			cfg := route.Options{IP: "10.200.0.50", Instance: "i-target"}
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
	table := func(id, eni string) string {
		var routes string
		if eni != "" {
			routes = fmt.Sprintf(`<routeSet><item>
<destinationCidrBlock>10.200.0.50/32</destinationCidrBlock>
<instanceId>i-target</instanceId><networkInterfaceId>%s</networkInterfaceId>
<origin>CreateRoute</origin><state>active</state></item></routeSet>`, eni)
		}
		return "<item><routeTableId>" + id + "</routeTableId>" + routes + "</item>"
	}
	if token == "" {
		return "<nextToken>more</nextToken><routeTableSet>" +
			table("rtb-a", "eni-old") + "</routeTableSet>"
	}
	return "<routeTableSet>" + table("rtb-b", "") + table("rtb-c", "eni-a") + "</routeTableSet>"
}

type fixture struct {
	t       *testing.T
	writes  []string
	stopped bool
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
		if r.Form.Get("DestinationCidrBlock") != "10.200.0.50/32" {
			f.t.Errorf("wrong destination %v", r.Form)
		}
		if action != "DeleteRoute" &&
			r.Form.Get("NetworkInterfaceId") != "eni-a" {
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
	cfg := route.Options{IP: "10.200.0.50", Instance: "i-target", Tables: []string{"rtb-c"}}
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
}

func TestStoppedInstanceCannotPreempt(t *testing.T) {
	f := &fixture{t: t, stopped: true}
	client := ec2.New(ec2.Options{
		Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: f,
	})
	cfg := route.Options{IP: "10.200.0.50", Instance: "i-target"}
	_, err := plan(t.Context(), client, cfg, route.Preempt)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected preempt to reject a stopped instance, got %v", err)
	}
}
