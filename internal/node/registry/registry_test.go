package registry

import (
	"testing"

	"github.com/google/uuid"

	"colink-server/internal/node"
)

func TestValidateHeartbeatNormalizesBaseURLAndProtocols(t *testing.T) {
	request := node.HeartbeatRequest{
		NodeID: uuid.NewString(), Kind: node.KindTunnel, BaseURL: "wss://node.example/prefix/",
		Protocols: []string{node.ProtocolV1, node.ProtocolV1}, State: node.StateActive,
		BuildVersion: "test", MaxTunnels: 1000,
	}
	id, baseURL, protocols, revision, err := validateHeartbeat(request)
	if err != nil || id.String() != request.NodeID || baseURL != "wss://node.example/prefix" || len(protocols) != 1 || protocols[0] != node.ProtocolV1 || revision != nil {
		t.Fatalf("unexpected validation result: id=%s base=%q protocols=%v revision=%v err=%v", id, baseURL, protocols, revision, err)
	}
	request.Location = &node.Location{Latitude: 91}
	if _, _, _, _, err := validateHeartbeat(request); err == nil {
		t.Fatal("invalid location accepted")
	}
}
