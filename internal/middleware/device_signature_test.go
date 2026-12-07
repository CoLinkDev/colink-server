package middleware

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
)

func TestDeviceSignatureProtocolVectors(t *testing.T) {
	publicKey, err := base64.StdEncoding.DecodeString("ebVWLo/mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ=")
	if err != nil {
		t.Fatal(err)
	}
	vectors := []struct {
		name      string
		method    string
		target    string
		bodyHash  string
		signature string
	}{
		{
			name:      "allocate",
			method:    "POST",
			target:    "/api/v1/tunnels",
			bodyHash:  "45bd4c12a67aa39bcd467c52f0fa04f464da14e00dd653f5be82c3ab22d20b14",
			signature: "uV-8Mzvg5ykEeaH5z5LA458cTYXxNxg0LgSHXC_KZwBBcRIRN2UOvcmegSxx-VUh6htoDgh3bkpmUaeh8shlCg",
		},
		{
			name:      "cancel",
			method:    "DELETE",
			target:    "/api/v1/tunnels/a1c2d3e4-f5a6-4b7c-8d9e-0f1a2b3c4d5e",
			bodyHash:  "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			signature: "J4CZm0azP0amTm9JhNHXelxq_GABuWZ5QnIkGufGAgDrigXq2WIUbieod8B12vffUWV_SJnme1Swr5moWmHPDA",
		},
	}
	for _, vector := range vectors {
		t.Run(vector.name, func(t *testing.T) {
			input := signingInput(
				vector.method,
				vector.target,
				"550e8400-e29b-41d4-a716-446655440000",
				"660e8400-e29b-41d4-a716-446655440001",
				"1764563400123",
				"AAECAwQFBgcICQoLDA0ODw",
				"sha256:65b60673d6ed884bf01c2c222d82ada0740f29ac3355d6a925c81f17f47a27b8",
				vector.bodyHash,
			)
			signature, err := base64.RawURLEncoding.DecodeString(vector.signature)
			if err != nil {
				t.Fatal(err)
			}
			if !ed25519.Verify(ed25519.PublicKey(publicKey), input, signature) {
				t.Fatal("protocol signature did not verify")
			}
			input[len(input)-1] ^= 1
			if ed25519.Verify(ed25519.PublicKey(publicKey), input, signature) {
				t.Fatal("modified input verified")
			}
		})
	}
}

func TestTimestampWindowIncludesBothBoundaries(t *testing.T) {
	const serverTime = int64(1764563400123)
	window := timestampWindow.Milliseconds()
	for _, timestamp := range []int64{serverTime - window, serverTime, serverTime + window} {
		if !timestampWithinWindow(timestamp, serverTime) {
			t.Fatalf("expected %d to be accepted", timestamp)
		}
	}
	for _, timestamp := range []int64{serverTime - window - 1, serverTime + window + 1} {
		if timestampWithinWindow(timestamp, serverTime) {
			t.Fatalf("expected %d to be rejected", timestamp)
		}
	}
}

func TestRawAPITargetPreservesEncodingAndQuery(t *testing.T) {
	got, ok := rawAPITarget("https://example.invalid/prefix/api/v1/tunnels/a%2Db?x=%2F%2f&x=1")
	if !ok || got != "/api/v1/tunnels/a%2Db?x=%2F%2f&x=1" {
		t.Fatalf("unexpected target: %q %t", got, ok)
	}
}
