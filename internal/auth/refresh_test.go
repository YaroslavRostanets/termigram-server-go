package auth

import (
	"context"
	"path/filepath"
	"testing"

	"termigram-server/internal/config"
	"termigram-server/internal/db"
	"termigram-server/internal/session"
	"termigram-server/pb"
)

func TestRefreshTokens(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(config.DB{SQLitePath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := db.Prepare(ctx, d, true); err != nil {
		t.Fatal(err)
	}
	now := db.Now()
	if _, err := d.NewInsert().Model(&db.User{ID: "u1", Username: "ann", Email: "a@example.com", PasswordHash: "x",
		DisplayName: "Ann", IsVerified: true, CreatedAt: now, UpdatedAt: now}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	tokens := NewRefreshTokens(d)
	h := &Handler{db: d, sessions: session.NewService(d, nil), tokens: tokens}
	works := func(token string) bool {
		t.Helper()
		key := make([]byte, 32)
		key[0] = 9 // базова точка X25519
		id, _, err := h.sessions.Establish(ctx, key, "")
		if err != nil {
			t.Fatal(err)
		}
		res, err := h.refresh(ctx, id, &pb.RefreshSessionRequest{RefreshToken: token})
		if err != nil {
			t.Fatal(err)
		}
		if res.Success != (h.sessions.User(id) == "u1") || res.Success && res.Username != "ann" {
			t.Fatalf("response does not match the session: %v", res)
		}
		return res.Success
	}
	issue := func() string {
		t.Helper()
		token, err := tokens.Issue(ctx, "u1")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}

	a, b, c := issue(), issue(), issue()
	if !works(a) || !works(a) || works("") || works("wrong") {
		t.Error("only an issued token must work, and more than once")
	}
	if err := tokens.Revoke(ctx, a); err != nil || works(a) {
		t.Error("revoked token works", err)
	}
	if err := tokens.RevokeAll(ctx, "u1", b); err != nil || !works(b) || works(c) {
		t.Error("RevokeAll must keep only its exception", err)
	}
	if _, err := d.NewUpdate().Model((*db.RefreshToken)(nil)).Set(`"expiresAt" = ?`, db.Now().Add(-1)).Where("1 = 1").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if works(b) {
		t.Error("expired token works")
	}
}
