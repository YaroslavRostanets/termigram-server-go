// Package app збирає сервер із модулів (uber/fx — те саме, що модулі та DI у NestJS).
// Запуск іде в порядку залежностей, зупинка — у зворотному.
package app

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"termigram-server/internal/auth"
	"termigram-server/internal/chat"
	"termigram-server/internal/config"
	"termigram-server/internal/contact"
	"termigram-server/internal/db"
	"termigram-server/internal/dispatcher"
	"termigram-server/internal/health"
	"termigram-server/internal/identity"
	"termigram-server/internal/messenger"
	"termigram-server/internal/mqtt"
	"termigram-server/internal/profile"
	"termigram-server/internal/secret"
	"termigram-server/internal/session"
)

const drainTimeout = 5 * time.Second

func New(cfg *config.Config) *fx.App {
	return fx.New(
		fx.NopLogger,
		fx.StartTimeout(time.Minute),
		fx.StopTimeout(9*time.Second), // docker stop чекає 10 с
		fx.Supply(cfg),
		fx.Provide(newDB, newRedis, newGateway),
		fx.Module("session", fx.Provide(session.NewStore, newSessions, newIdentity, newMessenger)),
		fx.Module("auth", fx.Provide(auth.NewExpiringStore, auth.NewMailer, auth.NewRegistration, auth.NewLoginLimiter,
			auth.NewPasswords, auth.NewRefreshTokens, newAuth)),
		fx.Module("chat", fx.Provide(chat.NewHandler)),
		fx.Module("contact", fx.Provide(contact.NewHandler)),
		fx.Module("profile", fx.Provide(profile.NewHandler)),
		fx.Module("secret", fx.Provide(secret.NewHandler)),
		fx.Invoke(serveHealth, dispatch),
	)
}

func newDB(lc fx.Lifecycle, cfg *config.Config) (*bun.DB, error) {
	d, err := db.Open(cfg.DB)
	if err != nil {
		return nil, err
	}
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error { return db.Prepare(ctx, d, cfg.DB.AutoMigrate) },
		OnStop:  func(context.Context) error { return d.Close() },
	})
	return d, nil
}

// newRedis повертає nil, якщо REDIS_URL не задано.
func newRedis(lc fx.Lifecycle, cfg *config.Config) (*redis.Client, error) {
	if cfg.RedisURL == "" {
		return nil, nil
	}
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, err
	}
	client := redis.NewClient(opts)
	lc.Append(fx.StopHook(client.Close))
	return client, nil
}

func newSessions(lc fx.Lifecycle, d *bun.DB, store *session.Store) *session.Service {
	s := session.NewService(d, store)
	lc.Append(fx.StartStopHook(s.Start, s.Stop))
	return s
}

func newIdentity(lc fx.Lifecycle, d *bun.DB) *identity.Service {
	s := identity.NewService(d)
	lc.Append(fx.StartHook(s.Load))
	return s
}

func newGateway(cfg *config.Config) *mqtt.Gateway { return mqtt.NewGateway(cfg.MQTT) }

func newMessenger(s *session.Service, g *mqtt.Gateway, d *bun.DB, cfg *config.Config) *messenger.Service {
	return messenger.NewService(s, g, d, cfg.MQTT.TopicPrefix)
}

func newAuth(lc fx.Lifecycle, d *bun.DB, s *session.Service, id *identity.Service, r *auth.Registration,
	p *auth.Passwords, t *auth.RefreshTokens, l *auth.LoginLimiter, m *messenger.Service, cfg *config.Config) *auth.Handler {
	h := auth.NewHandler(d, s, id, r, p, t, l, m, cfg.ICEServers)
	lc.Append(fx.StartHook(h.Prepare))
	return h
}

func serveHealth(lc fx.Lifecycle, cfg *config.Config, g *mqtt.Gateway, d *bun.DB, client *redis.Client) {
	s := health.NewServer(cfg.Port, g, d, client)
	lc.Append(fx.StartStopHook(s.Start, s.Stop))
}

// dispatch запускається останнім і зупиняється першим: приймає запити, лише коли все готове.
func dispatch(lc fx.Lifecycle, cfg *config.Config, g *mqtt.Gateway, s *session.Service, m *messenger.Service, a *auth.Handler,
	c *chat.Handler, ct *contact.Handler, p *profile.Handler, sc *secret.Handler) {
	d := dispatcher.New(cfg.MQTT.TopicPrefix, s, m, a, c, ct, p, sc)
	lc.Append(fx.StartStopHook(
		func() { g.Start(d.Handle) },
		func() {
			g.StopReceiving()
			d.Drain(drainTimeout)
			g.Close()
		}))
}
