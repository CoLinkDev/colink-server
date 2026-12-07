package integration_test

import (
	"net/http"
	"testing"
)

func TestTunnelAvailabilityDisablesCachingOnAllResponses(t *testing.T) {
	f := newTunnelApp(t)
	for _, state := range []string{"active", "draining", "node-query-failure"} {
		t.Run(state, func(t *testing.T) {
			want := http.StatusOK
			if state == "node-query-failure" {
				if err := f.db.Exec("DROP TABLE nodes").Error; err != nil {
					t.Fatal(err)
				}
				want = http.StatusInternalServerError
			} else {
				f.heartbeat.State = state
				f.beat(t)
			}
			response := f.requestHTTP(http.MethodGet, "/api/v1/tunnels/availability", nil)
			defer response.Body.Close()
			if response.StatusCode != want {
				t.Fatalf("status=%d want=%d", response.StatusCode, want)
			}
			if values := response.Header.Values("Cache-Control"); len(values) != 1 || values[0] != "no-store" {
				t.Fatalf("invalid cache policy: %v", values)
			}
		})
	}
}
