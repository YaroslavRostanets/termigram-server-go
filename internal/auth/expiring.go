package auth

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"termigram-server/internal/logger"
)

// ExpiringStore — сховище ключів із TTL для незавершених реєстрацій.
type ExpiringStore interface {
	Set(ctx context.Context, key, value string, ttl time.Duration) error
	Get(ctx context.Context, key string) (string, error) // "" — немає
	// Delete повертає true, якщо ключ існував: рівно один із паралельних викликів "забирає" запис
	Delete(ctx context.Context, key string) (bool, error)
	// Increment атомарний; TTL відлічується від першого
	Increment(ctx context.Context, key string, ttl time.Duration) (int64, error)
}

func NewExpiringStore(client *redis.Client) ExpiringStore {
	if client != nil {
		return redisStore{client}
	}
	logger.Warn("[Auth] REDIS_URL is not set: pending registrations are kept in memory and lost on restart")
	return &memoryStore{entries: map[string]expiring{}}
}

type redisStore struct{ c *redis.Client }

func (s redisStore) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	return s.c.Set(ctx, key, value, ttl).Err()
}

func (s redisStore) Get(ctx context.Context, key string) (string, error) {
	v, err := s.c.Get(ctx, key).Result()
	if err == redis.Nil {
		return "", nil
	}
	return v, err
}

func (s redisStore) Delete(ctx context.Context, key string) (bool, error) {
	n, err := s.c.Del(ctx, key).Result()
	return n > 0, err
}

func (s redisStore) Increment(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	// SET NX + INCR в одній транзакції: лічильник ніколи не лишиться без TTL
	pipe := s.c.TxPipeline()
	pipe.Do(ctx, "SET", key, 0, "EX", int(ttl.Seconds()), "NX")
	count := pipe.Incr(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return 0, err
	}
	return count.Result()
}

type expiring struct {
	value   string
	expires time.Time
}

// memoryStore — для роботи без Redis: дані живуть лише в цьому процесі.
type memoryStore struct {
	mu      sync.Mutex
	entries map[string]expiring
}

func (s *memoryStore) live(key string) (expiring, bool) {
	now := time.Now()
	for k, e := range s.entries {
		if !e.expires.After(now) {
			delete(s.entries, k)
		}
	}
	e, ok := s.entries[key]
	return e, ok
}

func (s *memoryStore) Set(_ context.Context, key, value string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = expiring{value, time.Now().Add(ttl)}
	return nil
}

func (s *memoryStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, _ := s.live(key)
	return e.value, nil
}

func (s *memoryStore) Delete(_ context.Context, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.live(key)
	delete(s.entries, key)
	return ok, nil
}

func (s *memoryStore) Increment(_ context.Context, key string, ttl time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if !ok {
		e.expires = time.Now().Add(ttl)
	}
	n, _ := strconv.ParseInt(e.value, 10, 64)
	n++
	e.value = strconv.FormatInt(n, 10)
	s.entries[key] = e
	return n, nil
}
