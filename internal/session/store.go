package session

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"termigram-server/internal/logger"
)

const (
	redisPrefix  = "termigram:session:"
	redisChannel = "termigram:sessions"
	sessionTTL   = 24 * time.Hour
)

type stored struct {
	Key    []byte `json:"key"` // base64
	UserID string `json:"userId,omitempty"`
}

// Повідомлення іншим екземплярам: Session — JSON рядком, порожній означає "видалено".
type change struct {
	ID      string `json:"id"`
	Session string `json:"session,omitempty"`
}

// Store — спільні сесії кількох екземплярів сервера (і тих, що пережили перезапуск). Кожен тримає
// копію сесій користувачів у пам'яті, а зміни надсилає іншим. Формат той самий, що в сервері на NestJS.
type Store struct {
	redis  *redis.Client
	pubsub *redis.PubSub
}

// NewStore повертає nil без Redis: сесії живуть лише в пам'яті процесу.
func NewStore(client *redis.Client) *Store {
	if client == nil {
		return nil
	}
	return &Store{redis: client}
}

// start віддає всі наявні сесії користувачів і стежить за змінами. nil — сесію видалено.
func (s *Store) start(ctx context.Context, onChange func(id string, session *stored)) error {
	// Підписка раніше за читання: зміни між ними не загубляться
	s.pubsub = s.redis.Subscribe(context.Background(), redisChannel)
	if _, err := s.pubsub.Receive(ctx); err != nil {
		return err
	}
	messages := s.pubsub.ChannelWithSubscriptions()
	if err := s.readAll(ctx, onChange); err != nil {
		return err
	}
	go func() {
		for m := range messages {
			switch m := m.(type) {
			case *redis.Subscription:
				// Після розриву з'єднання частину змін могли пропустити
				go func() {
					if err := s.readAll(context.Background(), onChange); err != nil {
						logger.Error("[Sessions] Reload failed: %v", err)
					}
				}()
			case *redis.Message:
				var c change
				if json.Unmarshal([]byte(m.Payload), &c) != nil {
					continue
				}
				if c.Session == "" {
					onChange(c.ID, nil)
				} else if session := decode(c.Session); session != nil {
					onChange(c.ID, session)
				}
			}
		}
	}()
	return nil
}

func decode(raw string) *stored {
	var s stored
	if json.Unmarshal([]byte(raw), &s) != nil || len(s.Key) != 32 {
		return nil
	}
	return &s
}

func (s *Store) readAll(ctx context.Context, onChange func(string, *stored)) error {
	var cursor uint64
	for {
		keys, next, err := s.redis.Scan(ctx, cursor, redisPrefix+"*", 200).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			values, err := s.redis.MGet(ctx, keys...).Result()
			if err != nil {
				return err
			}
			for i, v := range values {
				raw, _ := v.(string)
				if session := decode(raw); session != nil && session.UserID != "" {
					onChange(strings.TrimPrefix(keys[i], redisPrefix), session)
				}
			}
		}
		if cursor = next; cursor == 0 {
			return nil
		}
	}
}

func (s *Store) save(ctx context.Context, id string, session stored) error {
	raw, err := json.Marshal(session)
	if err != nil {
		return err
	}
	if err := s.redis.Set(ctx, redisPrefix+id, raw, sessionTTL).Err(); err != nil {
		return err
	}
	// До входу сесія потрібна лише для своїх запитів, і її прочитає load
	if session.UserID == "" {
		return nil
	}
	return s.publish(ctx, change{ID: id, Session: string(raw)})
}

func (s *Store) publish(ctx context.Context, c change) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.redis.Publish(ctx, redisChannel, raw).Err()
}

func (s *Store) load(ctx context.Context, id string) (*stored, error) {
	raw, err := s.redis.Get(ctx, redisPrefix+id).Result()
	if err == redis.Nil {
		return nil, nil
	}
	return decode(raw), err
}

func (s *Store) touch(ctx context.Context, id string) error {
	return s.redis.Expire(ctx, redisPrefix+id, sessionTTL).Err()
}

// Remove видаляє сесії і повідомляє про це всі екземпляри.
func (s *Store) Remove(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = redisPrefix + id
	}
	if err := s.redis.Del(ctx, keys...).Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.publish(ctx, change{ID: id}); err != nil {
			return err
		}
	}
	return nil
}

// claimSweep повертає true лише одному з екземплярів щохвилини.
func (s *Store) claimSweep(ctx context.Context) (bool, error) {
	err := s.redis.Do(ctx, "SET", "termigram:sweep", "1", "EX", 50, "NX").Err()
	if err == redis.Nil {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) close() {
	if s.pubsub != nil {
		s.pubsub.Close()
	}
}
