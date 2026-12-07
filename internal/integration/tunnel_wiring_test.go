package integration_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"

	"colink-server/internal/handler"
	"colink-server/internal/pkg"
	"colink-server/internal/tunnel/coordinator"
)

func TestTunnelRoutersUseInjectedCoordinatorAndRegistry(t *testing.T) {
	for _, name := range []string{"main", "combined"} {
		t.Run(name, func(t *testing.T) {
			f := newTunnelApp(t)
			if name == "combined" {
				f.server.Close()
				router, _ := handler.NewRouter(f.cfg, f.db, zap.NewNop(), f.coordinator)
				f.server = httptest.NewServer(router)
			}

			// Public REST must share the limiter already used by the injected
			// coordinator, including retries of the same allocation request.
			for i := 0; i < f.cfg.Tunnel.AllocationRateLimit; i++ {
				f.allocate(t)
			}
			expectErrorCode(t, f.requestHTTP(http.MethodPost, "/api/v1/tunnels", f.request), http.StatusTooManyRequests, pkg.CodeRateLimited)

			// The coordinator also retains the injected registry. Advancing its
			// health clock must be reflected immediately by the public route.
			f.registry.SetClock(func() time.Time { return time.Now().Add(31 * time.Second) })
			availability := decodeOK[coordinator.AvailabilityResult](t, f.requestHTTP(http.MethodGet, "/api/v1/tunnels/availability", nil))
			if availability.Available {
				t.Fatal("public router used a different node registry")
			}
		})
	}
}
