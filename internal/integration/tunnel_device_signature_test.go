package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"colink-server/internal/pkg"
	"colink-server/internal/tunnel/coordinator"
)

func TestTunnelDeviceSignatureValidation(t *testing.T) {
	f := newTunnelApp(t)

	t.Run("token authentication precedes signature validation", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, f.server.URL+"/api/v1/tunnels/availability", nil)
		if err != nil {
			t.Fatal(err)
		}
		expectErrorCode(t, doRequest(req), http.StatusUnauthorized, pkg.CodeUnauthorized)
	})

	t.Run("headers are required exactly once", func(t *testing.T) {
		req := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Del("CoLink-Nonce")
		expectErrorCode(t, doRequest(req), http.StatusBadRequest, pkg.CodeInvalidDeviceSignature)

		req = f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Add("CoLink-Nonce", req.Header.Get("CoLink-Nonce"))
		expectErrorCode(t, doRequest(req), http.StatusBadRequest, pkg.CodeInvalidDeviceSignature)

		req = f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Set("Content-Encoding", "gzip")
		expectErrorCode(t, doRequest(req), http.StatusBadRequest, pkg.CodeInvalidDeviceSignature)
	})

	t.Run("ownership precedes timestamp and key checks", func(t *testing.T) {
		req := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Set("CoLink-Device-Id", uuid.NewString())
		req.Header.Set("CoLink-Timestamp", "1")
		req.Header.Set("CoLink-Key-Id", "sha256:"+string(bytes.Repeat([]byte{'0'}, 64)))
		expectErrorCode(t, doRequest(req), http.StatusNotFound, pkg.CodeDeviceNotFound)
	})

	t.Run("timestamp error includes server time", func(t *testing.T) {
		req := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Set("CoLink-Timestamp", "1")
		resp := doRequest(req)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status: %d", resp.StatusCode)
		}
		var payload envelope[map[string]int64]
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Code != pkg.CodeRequestTimestampOutOfRange || payload.Data["serverTimeMs"] <= 0 {
			t.Fatalf("unexpected timestamp error: %+v", payload)
		}
	})

	t.Run("key mismatch precedes signature verification", func(t *testing.T) {
		req := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		req.Header.Set("CoLink-Key-Id", "sha256:"+string(bytes.Repeat([]byte{'0'}, 64)))
		expectErrorCode(t, doRequest(req), http.StatusConflict, pkg.CodeDeviceKeyOutOfSync)
	})

	t.Run("failed signature does not consume nonce", func(t *testing.T) {
		valid := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		bad := cloneRequest(valid)
		badSignature := bad.Header.Get("CoLink-Signature")
		replacement := byte('A')
		if badSignature[0] == replacement {
			replacement = 'B'
		}
		bad.Header.Set("CoLink-Signature", string(replacement)+badSignature[1:])
		expectErrorCode(t, doRequest(bad), http.StatusBadRequest, pkg.CodeInvalidDeviceSignature)

		bad = cloneRequest(valid)
		bad.URL.RawQuery = "tampered=1"
		expectErrorCode(t, doRequest(bad), http.StatusBadRequest, pkg.CodeInvalidDeviceSignature)

		decodeOK[coordinator.AvailabilityResult](t, doRequest(valid))
	})

	t.Run("concurrent replay succeeds once", func(t *testing.T) {
		original := f.signedRequest(http.MethodGet, "/api/v1/tunnels/availability", nil, f.deviceID)
		const workers = 12
		requests := make([]*http.Request, workers)
		for index := range requests {
			requests[index] = cloneRequest(original)
		}
		var wg sync.WaitGroup
		statuses := make(chan int, workers)
		for _, request := range requests {
			wg.Add(1)
			go func(request *http.Request) {
				defer wg.Done()
				response := doRequest(request)
				statuses <- response.StatusCode
				response.Body.Close()
			}(request)
		}
		wg.Wait()
		close(statuses)
		successes := 0
		for status := range statuses {
			if status == http.StatusOK {
				successes++
			} else if status != http.StatusBadRequest {
				t.Fatalf("unexpected replay status: %d", status)
			}
		}
		if successes != 1 {
			t.Fatalf("successful requests: %d", successes)
		}
	})

	t.Run("raw percent encoding is signed without normalization", func(t *testing.T) {
		allocation := f.allocate(t)
		path := "/api/v1/tunnels/" + strings.Replace(allocation.TunnelID, "-", "%2D", 1)
		decodeOK[any](t, f.requestHTTP(http.MethodDelete, path, nil))
	})
}

func doRequest(request *http.Request) *http.Response {
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		panic(err)
	}
	return response
}

func cloneRequest(request *http.Request) *http.Request {
	clone := request.Clone(request.Context())
	clone.Header = request.Header.Clone()
	if request.Body != nil {
		payload, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(payload))
		clone.Body = io.NopCloser(bytes.NewReader(payload))
	}
	return clone
}
