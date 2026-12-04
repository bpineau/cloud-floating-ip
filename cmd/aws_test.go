package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Run the CLI against both metadata and EC2 endpoints to exercise the AWS credential chain.
func TestStatusAndDryRunOnEC2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			if r.Method != http.MethodPut {
				t.Errorf("unexpected HTTP method for token request: %s", r.Method)
			}
			w.Header().Set("X-aws-ec2-metadata-token-ttl-seconds", "300")
			_, _ = fmt.Fprint(w, "test-token")
		case "/latest/dynamic/instance-identity/document":
			if r.Header.Get("X-aws-ec2-metadata-token") != "test-token" {
				t.Error("missing IMDSv2 token")
			}
			_, _ = fmt.Fprint(w, `{"instanceId":"i-test","region":"eu-west-1"}`)
		case "/":
			switch r.FormValue("Action") {
			case "DescribeInstances":
				if r.PostFormValue("InstanceId.1") != "i-test" {
					t.Error("wrong EC2 instance")
				}
				_, _ = fmt.Fprint(w, `<DescribeInstancesResponse>
<reservationSet><item><instancesSet><item><instanceId>i-test</instanceId>
<instanceState><name>running</name></instanceState>
<networkInterfaceSet><item><networkInterfaceId>eni-a</networkInterfaceId><vpcId>vpc-a</vpcId>
<privateIpAddress>10.1.0.2</privateIpAddress>
<ipv6AddressesSet><item><ipv6Address>fd12::2</ipv6Address></item></ipv6AddressesSet>
<status>in-use</status><sourceDestCheck>false</sourceDestCheck></item></networkInterfaceSet>
</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`)
			case "DescribeRouteTables":
				_, _ = fmt.Fprint(w, `<DescribeRouteTablesResponse><routeTableSet>
<item><routeTableId>rtb-a</routeTableId><associationSet><item><main>true</main></item>
</associationSet><routeSet><item>
<destinationCidrBlock>10.0.0.1/32</destinationCidrBlock>
<networkInterfaceId>eni-a</networkInterfaceId>
<origin>CreateRoute</origin><state>active</state></item></routeSet></item>
</routeTableSet></DescribeRouteTablesResponse>`)
			default:
				t.Errorf("unexpected EC2 action %q", r.FormValue("Action"))
				http.NotFound(w, r)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", srv.URL)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	t.Setenv("AWS_ENDPOINT_URL_EC2", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	configFile := filepath.Join(t.TempDir(), "cfi.yaml")
	if err := os.WriteFile(configFile, []byte("hoster: aws\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-i", "10.0.0.1"}, "primary\n"},
		{[]string{"status", "-i", "10.0.0.2"}, "standby\n"},
		{[]string{"preempt", "-di", "10.0.0.2"}, "create 10.0.0.2/32 in rtb-a via eni-a"},
		{[]string{"destroy", "-qdi", "10.0.0.1"}, ""},
		{[]string{"preempt", "-di", "fd42:0:0:0:0:0:0:50", "--target-ip", "fd12::2"},
			"create fd42::50/128 in rtb-a via eni-a"},
	} {
		c := newCommand()
		c.SetArgs(append([]string{"--config", configFile}, tc.args...))
		var out bytes.Buffer
		c.SetOut(&out)
		if err := c.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.String()) != strings.TrimSpace(tc.want) {
			t.Errorf("%v: got %q, want %q", tc.args, out.String(), tc.want)
		}
	}
}
