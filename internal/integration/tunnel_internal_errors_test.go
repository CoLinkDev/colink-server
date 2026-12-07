package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"colink-server/internal/handler"
	"colink-server/internal/model"
	"colink-server/internal/node"
)

func TestInternalNodeErrorStatuses(t *testing.T) {
	f := newTunnelApp(t)
	a := f.allocate(t)
	internal := httptest.NewServer(handler.NewInternalRouter(zap.NewNop(), f.registry, "secret", f.coordinator))
	defer internal.Close()
	post := func(path string, payload any, want int) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, internal.URL+"/internal/nodes/v1/"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s: got %d want %d", path, response.StatusCode, want)
		}
	}
	now := time.Now().UTC()
	valid := node.UsageEvent{NodeID: f.heartbeat.NodeID, Type: "ended", TunnelID: a.TunnelID, AccountID: f.account, StartedAt: &now, EndedAt: &now}
	for _, field := range []string{"node", "account"} {
		event := valid
		switch field {
		case "node":
			event.NodeID = uuid.NewString()
		case "account":
			event.AccountID = uuid.NewString()
		}
		post("usage", event, 409)
	}
	event := valid
	event.TunnelID = uuid.NewString()
	post("usage", event, 404)
	event.TunnelID = "malformed"
	post("usage", event, 400)
	event = valid
	event.EndedAt = nil
	post("usage", event, 400)
	post("usage", []string{"wrong shape"}, 400)
	heartbeat := f.heartbeat
	heartbeat.NodeID = "malformed"
	post("heartbeat", heartbeat, 400)
	post("usage", valid, 204)
	if err := f.db.Delete(&model.User{}, "id = ?", f.account).Error; err != nil {
		t.Fatal(err)
	}
	post("usage", valid, 404)
	if err := f.sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	post("usage", valid, 500)
	post("heartbeat", f.heartbeat, 500)
}
