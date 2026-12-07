package node

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"sync"
)

type KeyStore struct {
	mu       sync.RWMutex
	revision string
	keys     map[string]ed25519.PublicKey
}

func NewKeyStore(initial map[string]ed25519.PublicKey) *KeyStore {
	store := &KeyStore{}
	store.Replace("", initial)
	return store
}

func (s *KeyStore) ReplaceEncoded(revision string, encoded map[string]string) error {
	keys := make(map[string]ed25519.PublicKey, len(encoded))
	for kid, value := range encoded {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(decoded) != ed25519.PublicKeySize {
			return fmt.Errorf("invalid Ed25519 public key for kid %q", kid)
		}
		keys[kid] = ed25519.PublicKey(decoded)
	}
	if revision == "" || len(keys) == 0 {
		return fmt.Errorf("heartbeat returned an empty key set or revision")
	}
	s.Replace(revision, keys)
	return nil
}

func (s *KeyStore) Replace(revision string, keys map[string]ed25519.PublicKey) {
	copyKeys := make(map[string]ed25519.PublicKey, len(keys))
	for kid, key := range keys {
		copyKeys[kid] = append(ed25519.PublicKey(nil), key...)
	}
	s.mu.Lock()
	s.revision = revision
	s.keys = copyKeys
	s.mu.Unlock()
}

func (s *KeyStore) Snapshot() (string, map[string]ed25519.PublicKey) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make(map[string]ed25519.PublicKey, len(s.keys))
	for kid, key := range s.keys {
		keys[kid] = append(ed25519.PublicKey(nil), key...)
	}
	return s.revision, keys
}
