package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"github.com/uptrace/bun"

	"termigram-server/internal/db"
)

const refreshTTL = 30 * 24 * time.Hour // від останнього використання

// RefreshTokens — збережені входи. Токен не змінюється при використанні: кілька процесів
// клієнта (TUI і `termigram send`) користуються одним одночасно.
type RefreshTokens struct{ db *bun.DB }

func NewRefreshTokens(d *bun.DB) *RefreshTokens { return &RefreshTokens{db: d} }

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (t *RefreshTokens) Issue(ctx context.Context, userID string) (string, error) {
	now := db.Now()
	if _, err := t.db.NewDelete().Model((*db.RefreshToken)(nil)).Where(`"expiresAt" < ?`, now).Exec(ctx); err != nil {
		return "", err
	}
	raw := make([]byte, 32)
	rand.Read(raw)
	token := base64.RawURLEncoding.EncodeToString(raw)
	_, err := t.db.NewInsert().Model(&db.RefreshToken{TokenHash: tokenHash(token), UserID: userID, ExpiresAt: now.Add(refreshTTL)}).Exec(ctx)
	return token, err
}

// Use повертає ID власника і продовжує термін дії; "" — токен відкликано або він протух.
func (t *RefreshTokens) Use(ctx context.Context, token string) (string, error) {
	now := db.Now()
	found := &db.RefreshToken{}
	err := t.db.NewSelect().Model(found).Where(`"tokenHash" = ?`, tokenHash(token)).Where(`"expiresAt" > ?`, now).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	found.ExpiresAt = now.Add(refreshTTL)
	_, err = t.db.NewUpdate().Model(found).Column("expiresAt").WherePK().Exec(ctx)
	return found.UserID, err
}

func (t *RefreshTokens) Revoke(ctx context.Context, token string) error {
	_, err := t.db.NewDelete().Model((*db.RefreshToken)(nil)).Where(`"tokenHash" = ?`, tokenHash(token)).Exec(ctx)
	return err
}

// RevokeAll — після зміни пароля: усі входи користувача, крім exceptToken (може бути порожнім).
func (t *RefreshTokens) RevokeAll(ctx context.Context, userID, exceptToken string) error {
	_, err := t.db.NewDelete().Model((*db.RefreshToken)(nil)).Where(`"userId" = ?`, userID).
		Where(`"tokenHash" <> ?`, tokenHash(exceptToken)).Exec(ctx)
	return err
}
