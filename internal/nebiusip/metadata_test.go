package nebiusip

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInstanceMetadata(t *testing.T) {
	const id = "computeinstance-e00example123"
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"Nebius VM", id + "\n", id, 200},
		{"GCE numeric ID", "123", "", 200},
		{"different resource", "project-e00example123", "", 200},
		{"missing suffix", "computeinstance-", "", 200},
		{"malformed ID", id + "/extra", "", 200},
		{"too large", id + strings.Repeat(" ", 4096), "", 200},
		{"unavailable", id, "", 503},
		{"redirect", id, "", 302},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(
				w http.ResponseWriter, r *http.Request,
			) {
				if r.Method != "GET" || r.URL.Path != "/v1/instance-data/id" ||
					r.Header.Get("Metadata") != "true" {
					t.Errorf("unexpected IMDS request %s %s %v",
						r.Method, r.URL, r.Header)
				}
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			got, err := localInstance(t.Context(), server.URL)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}
