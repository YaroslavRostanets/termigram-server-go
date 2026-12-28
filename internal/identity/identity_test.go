package identity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"testing"
)

// Той самий приклад перевіряють клієнт (internal/crypto/identity_test.go) і сервер на NestJS
func TestSignHandshake(t *testing.T) {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	s := &Service{key: ed25519.NewKeyFromSeed(seed)}
	if s.PublicKey() != "A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg" {
		t.Error(s.PublicKey())
	}
	got := base64.RawURLEncoding.EncodeToString(s.SignHandshake(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), "session"))
	if got != "918D_vh2jCroLxbUUf0RWcpQNZe391jHXkgb8U4xwkszIHYlEzstghFHNyg5gQm1xpWS9uUAPjMvEbraAxCZDg" {
		t.Error(got)
	}
}
