package integration_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"testing"

	"github.com/google/uuid"

	"colink-server/internal/model"
	"colink-server/internal/node"
	"colink-server/internal/node/registry"
)

func TestKeyRevisionIdentifiesExactPublicKeys(t *testing.T) {
	f := newTunnelApp(t)
	ctx := context.Background()
	original := uuid.MustParse(f.heartbeat.KeysRevision)
	unchanged := registry.New(f.db, map[string]ed25519.PrivateKey{"key": f.private}, "key")
	if revision, err := unchanged.EnsureKeySet(ctx); err != nil || revision != original {
		t.Fatalf("unchanged set did not reuse revision: %s %v", revision, err)
	}
	_, replacement, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := registry.New(f.db, map[string]ed25519.PrivateKey{"key": replacement}, "key")
	current, err := changed.EnsureKeySet(ctx)
	if err != nil || current == original {
		t.Fatalf("changed public key reused revision: %s %v", current, err)
	}
	var persisted model.NodeKeySetRevision
	if err := f.db.First(&persisted, "revision = ?", current).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.PublicKeys["key"] != base64.StdEncoding.EncodeToString(replacement.Public().(ed25519.PublicKey)) {
		t.Fatal("revision did not persist exact public key")
	}
	check := func(want bool) {
		t.Helper()
		candidates, err := changed.Candidates(ctx, node.KindTunnel, node.ProtocolV1)
		if err != nil || (len(candidates) == 1) != want {
			t.Fatalf("candidates=%d err=%v want=%v", len(candidates), err, want)
		}
		eligible, err := changed.IsEligibleInstance(ctx, uuid.MustParse(f.heartbeat.NodeID), node.ProtocolV1)
		if err != nil || eligible != want {
			t.Fatalf("eligible=%v err=%v want=%v", eligible, err, want)
		}
		ready, err := changed.AllHealthyHaveKey(ctx, "key")
		if err != nil || ready != want {
			t.Fatalf("ready=%v err=%v want=%v", ready, err, want)
		}
	}
	check(false)
	response, err := changed.Heartbeat(ctx, f.heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	check(false) // Receiving a set does not yet confirm it.
	f.heartbeat.KeysRevision = response.KeysRevision
	if _, err = changed.Heartbeat(ctx, f.heartbeat); err != nil {
		t.Fatal(err)
	}
	check(true)
	// A rollback is another key-set change, not reuse of the earlier identity.
	rollback := registry.New(f.db, map[string]ed25519.PrivateKey{"key": f.private}, "key")
	if revision, err := rollback.EnsureKeySet(ctx); err != nil || revision == original || revision == current {
		t.Fatalf("rollback reused a revision: %s %v", revision, err)
	}
}
