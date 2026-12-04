package doip

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDropletMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		code             int
	}{
		{"Droplet ID", "123\n", "123", 200},
		{"not a Droplet", "i-abc", "", 200},
		{"signed", "+123", "", 200},
		{"zero", "0", "", 200},
		{"negative", "-1", "", 200},
		{"overflow", "18446744073709551616", "", 200},
		{"oversize", "123" + strings.Repeat(" ", 1024), "", 200},
		{"unavailable", "123", "", 503},
		{"redirect", "123", "", 302},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request,
			) {
				if r.Method != "GET" || r.URL.Path != "/metadata/v1/id" {
					t.Errorf("unexpected IMDS request %s %s", r.Method, r.URL)
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("authorization header sent to metadata service")
				}
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(tc.code)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			id, err := localInstance(t.Context(), s.URL)
			if id != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v", id, err)
			}
		})
	}
}
