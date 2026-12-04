package aliroute

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIMDSv2(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/latest/api/token" && r.Method == http.MethodPut &&
			r.Header.Get("X-aliyun-ecs-metadata-token-ttl-seconds") != "":
			_, _ = fmt.Fprint(w, "session-token")
		case r.Header.Get("X-aliyun-ecs-metadata-token") != "session-token":
			t.Error("attempted tokenless metadata lookup")
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == "/latest/meta-data/instance-id":
			_, _ = fmt.Fprint(w, "i-test")
		case r.URL.Path == "/latest/meta-data/region-id":
			_, _ = fmt.Fprint(w, "cn-test")
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	id, region, err := identity(t.Context(), s.Client(), s.URL+"/latest")
	if err != nil || id != "i-test" || region != "cn-test" {
		t.Fatalf("unexpected identity %q %q: %v", id, region, err)
	}
}
