package ociip

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalInstance(t *testing.T) {
	for _, tc := range []struct {
		body string
		code int
		want string
	}{
		{instance, http.StatusOK, instance},
		{"ocid1.vnic.oc1.phx.example", http.StatusOK, ""},
		{instance, http.StatusServiceUnavailable, ""},
	} {
		handler := func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/opc/v2/instance/id" ||
				r.Header.Get("Authorization") != "Bearer Oracle" {
				t.Errorf("unexpected metadata request %s", r.URL)
			}
			w.WriteHeader(tc.code)
			_, _ = fmt.Fprint(w, tc.body)
		}
		s := httptest.NewServer(http.HandlerFunc(handler))
		t.Setenv("OCI_METADATA_BASE_URL", s.URL+"/opc/v2")
		id, err := LocalInstance(t.Context())
		s.Close()
		if id != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("metadata %s (%d): got %q, %v", tc.body, tc.code, id, err)
		}
	}
}
