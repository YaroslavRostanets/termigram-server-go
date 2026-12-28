package auth

import (
	"context"
	"fmt"
	"time"

	"termigram-server/internal/config"
)

// LoginLimiter обмежує перевірки пароля: LOGIN_MAX_ATTEMPTS невдалих за LOGIN_WINDOW_MINUTES від
// першої з них. Лічильник належить акаунту, а не сесії: нову сесію зловмисник створив би вільно.
type LoginLimiter struct {
	store  ExpiringStore
	max    int64
	window time.Duration
}

func NewLoginLimiter(store ExpiringStore, cfg *config.Config) *LoginLimiter {
	return &LoginLimiter{store, int64(cfg.LoginMaxAttempts), cfg.LoginWindow}
}

func failsKey(account string) string { return "login:fails:" + account }

// Allow викликати до перевірки пароля: паралельні запити не обійдуть ліміт.
// false — ліміт вичерпано, навіть правильний пароль приймати не можна.
func (l *LoginLimiter) Allow(ctx context.Context, account string) (bool, error) {
	n, err := l.store.Increment(ctx, failsKey(account), l.window)
	return n <= l.max, err
}

func (l *LoginLimiter) Reset(ctx context.Context, account string) error {
	_, err := l.store.Delete(ctx, failsKey(account))
	return err
}

func (l *LoginLimiter) Message() string {
	return fmt.Sprintf("Too many wrong passwords. Try again in %d min", int(l.window.Minutes()))
}
