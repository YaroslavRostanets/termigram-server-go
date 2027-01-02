// Package session — ключі сесій, шифрування AES-256-GCM і присутність користувачів.
package session

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/queue"
	"termigram-server/pb"
)

const (
	offlineAfter  = 3 * time.Minute
	sweepInterval = time.Minute
	touchInterval = 20 * time.Second
	dbTimeout     = 30 * time.Second
)

var ErrNoKey = errors.New("AES key not established for session")

type entry struct {
	key     []byte
	aead    cipher.AEAD
	userID  string
	created time.Time

	touched atomic.Int64 // коли активність востаннє писали в БД, Unix мс

	dbMu  sync.Mutex // черговість записів сесії в БД
	ended bool       // під dbMu
}

type Presence struct {
	UserID   string
	Online   bool
	LastSeen time.Time
}

type Service struct {
	db    *bun.DB
	store *Store // nil — без Redis

	mu       sync.RWMutex
	sessions map[string]*entry
	byUser   map[string]map[string]struct{}

	presence   *queue.Keyed
	onPresence func(Presence)
	stop       chan struct{}
}

func NewService(d *bun.DB, store *Store) *Service {
	return &Service{
		db: d, store: store, sessions: map[string]*entry{}, byUser: map[string]map[string]struct{}{},
		presence: queue.New(), onPresence: func(Presence) {}, stop: make(chan struct{}),
	}
}

// OnPresence задає отримувача змін присутності. Викликати до Start.
func (s *Service) OnPresence(fn func(Presence)) { s.onPresence = fn }

func (s *Service) Start(ctx context.Context) error {
	if s.store != nil {
		err := s.store.start(ctx, func(id string, session *stored) {
			if session == nil {
				s.forget(id)
			} else if err := s.remember(id, session.Key, session.UserID); err != nil {
				logger.Error("[Sessions] Bad session %s: %v", logger.ShortID(id), err)
			}
		})
		if err != nil {
			return err
		}
	}
	go func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
				if err := s.Sweep(ctx); err != nil {
					logger.Error("[SessionTracker] Sweep failed: %v", err)
				}
				cancel()
			}
		}
	}()
	return nil
}

func (s *Service) Stop() {
	close(s.stop)
	if s.store != nil {
		s.store.close()
	}
	s.presence.Wait(2 * time.Second)
}

func (s *Service) remember(id string, key []byte, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[id]
	if e == nil {
		block, err := aes.NewCipher(key)
		if err != nil {
			return err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return err
		}
		e = &entry{key: key, aead: aead, created: time.Now()}
		s.sessions[id] = e
	}
	if userID != "" && userID != e.userID {
		s.unbind(id, e.userID)
		e.userID = userID
		if s.byUser[userID] == nil {
			s.byUser[userID] = map[string]struct{}{}
		}
		s.byUser[userID][id] = struct{}{}
	}
	return nil
}

func (s *Service) unbind(id, userID string) {
	if delete(s.byUser[userID], id); len(s.byUser[userID]) == 0 {
		delete(s.byUser, userID)
	}
}

func (s *Service) forget(id string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[id]
	if e != nil {
		s.unbind(id, e.userID)
		delete(s.sessions, id)
	}
	return e
}

func (s *Service) get(id string) *entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[id]
}

func (s *Service) Has(id string) bool { return s.get(id) != nil }

// User повертає користувача сесії або "", якщо вхід не виконано.
func (s *Service) User(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if e := s.sessions[id]; e != nil {
		return e.userID
	}
	return ""
}

func (s *Service) ByUser(userID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.byUser[userID]))
	for id := range s.byUser[userID] {
		ids = append(ids, id)
	}
	return ids
}

func (s *Service) Online(userID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byUser[userID]) > 0
}

// Load читає сесію, яку створив або в яку ввійшов інший екземпляр сервера.
func (s *Service) Load(ctx context.Context, id string) error {
	if s.store == nil {
		return nil
	}
	session, err := s.store.load(ctx, id)
	if err != nil || session == nil {
		return err
	}
	return s.remember(id, session.Key, session.UserID)
}

var clientIDFormat = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Establish створює сесію з ключем sha256(X25519) і повертає її ID та публічний ключ сервера.
// clientID — ID з топіка handshake. Якщо це 128 випадкових біт, він стає і ID сесії: брокер тоді може
// прив'язати топіки сесії до MQTT ClientID. Старі клієнти надсилають інший ID, їм дістається випадковий.
func (s *Service) Establish(ctx context.Context, clientPublicKey []byte, clientID string) (string, []byte, error) {
	id := uuid.NewString()
	if clientIDFormat.MatchString(clientID) {
		id = clientID
		if err := s.Load(ctx, id); err != nil {
			return "", nil, err
		}
		// Чужий або повторний handshake не підміняє ключ живої сесії
		if s.Has(id) {
			return "", nil, errors.New("session already exists")
		}
	}
	clientKey, err := ecdh.X25519().NewPublicKey(clientPublicKey)
	if err != nil {
		return "", nil, err
	}
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	secret, err := private.ECDH(clientKey)
	if err != nil {
		return "", nil, err
	}
	key := sha256.Sum256(secret)
	if err := s.remember(id, key[:], ""); err != nil {
		return "", nil, err
	}
	if s.store != nil {
		if err := s.store.save(ctx, id, stored{Key: key[:]}); err != nil {
			return "", nil, err
		}
	}
	return id, private.PublicKey().Bytes(), nil
}

func (s *Service) Decrypt(id string, data *pb.EncryptedData) ([]byte, error) {
	e := s.get(id)
	if e == nil {
		return nil, ErrNoKey
	}
	if len(data.GetNonce()) != e.aead.NonceSize() {
		return nil, errors.New("wrong nonce length")
	}
	return e.aead.Open(nil, data.GetNonce(), data.GetCiphertext(), nil)
}

func (s *Service) Encrypt(id string, plaintext []byte) (*pb.EncryptedData, error) {
	e := s.get(id)
	if e == nil {
		return nil, ErrNoKey
	}
	nonce := make([]byte, e.aead.NonceSize())
	rand.Read(nonce)
	return &pb.EncryptedData{Nonce: nonce, Ciphertext: e.aead.Seal(nil, nonce, plaintext, nil)}, nil
}

// --- Присутність ---

func (s *Service) announce(userID string, online bool) {
	p := Presence{UserID: userID, Online: online, LastSeen: db.Now().Time}
	s.presence.Do(userID, func() { s.onPresence(p) })
}

// Login прив'язує сесію до користувача.
func (s *Service) Login(ctx context.Context, id, userID string) error {
	e := s.get(id)
	if e == nil {
		return ErrNoKey
	}
	// Рахуємо сесії в пам'яті: після перезапуску сервера в БД ще до 3 хв лишаються "онлайн"
	// мертві сесії, і через них вхід не розсилався б іншим.
	wasOffline := !s.Online(userID)
	if err := s.remember(id, e.key, userID); err != nil {
		return err
	}
	if s.store != nil {
		if err := s.store.save(ctx, id, stored{Key: e.key, UserID: userID}); err != nil {
			return err
		}
	}
	now := db.Now()
	_, err := s.db.NewInsert().Model(&db.Session{ID: id, UserID: userID, IsOnline: true, LastSeen: now, CreatedAt: now, UpdatedAt: now}).
		On("CONFLICT (id) DO UPDATE").Set(`"userId" = EXCLUDED."userId"`).Set(`"isOnline" = TRUE`).
		Set(`"lastSeen" = EXCLUDED."lastSeen"`).Set(`"updatedAt" = EXCLUDED."updatedAt"`).Exec(ctx)
	if err != nil {
		return err
	}
	if wasOffline {
		s.announce(userID, true)
	}
	return nil
}

// Logout одразу забуває сесію, не чекаючи на Sweep.
func (s *Service) Logout(ctx context.Context, id string) error {
	e := s.forget(id)
	if s.store != nil {
		if err := s.store.Remove(ctx, []string{id}); err != nil {
			return err
		}
	}
	if e == nil || e.userID == "" {
		return nil
	}
	// Після цього запису Touch уже не поверне сесію в онлайн
	e.dbMu.Lock()
	e.ended = true
	_, err := s.db.NewUpdate().Model(&db.Session{ID: id, UpdatedAt: db.Now()}).Column("isOnline", "updatedAt").WherePK().Exec(ctx)
	e.dbMu.Unlock()
	if err != nil {
		return err
	}
	if !s.Online(e.userID) {
		s.announce(e.userID, false)
	}
	return nil
}

// Touch у фоні позначає сесію активною.
func (s *Service) Touch(id string) {
	e := s.get(id)
	if e == nil || s.User(id) == "" {
		return
	}
	// Набір тексту дає запит кожні 2 с: пишемо в БД не кожен
	nowMs, last := time.Now().UnixMilli(), e.touched.Load()
	if nowMs-last < touchInterval.Milliseconds() || !e.touched.CompareAndSwap(last, nowMs) {
		return
	}
	now := db.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
		defer cancel()
		if s.store != nil {
			if err := s.store.touch(ctx, id); err != nil {
				logger.Error("[SessionTracker] Failed to extend session: %v", err)
			}
		}
		e.dbMu.Lock()
		defer e.dbMu.Unlock()
		if e.ended {
			return
		}
		if _, err := s.db.NewUpdate().Model(&db.Session{ID: id, IsOnline: true, LastSeen: now, UpdatedAt: now}).
			Column("isOnline", "lastSeen", "updatedAt").WherePK().Exec(ctx); err != nil {
			logger.Error("[SessionTracker] Failed to update session DB: %v", err)
		}
	}()
}

// Sweep завершує сесії, від яких давно не було запитів.
func (s *Service) Sweep(ctx context.Context) error {
	s.dropAbandoned()
	if s.store != nil {
		// Прибирає один екземпляр, решта дізнається від нього
		if mine, err := s.store.claimSweep(ctx); err != nil {
			return err
		} else if !mine {
			return s.dropEnded(ctx)
		}
	}
	var stale []db.Session
	now := db.Now()
	err := s.db.NewRaw(`UPDATE sessions SET "isOnline" = FALSE, "updatedAt" = ?
		WHERE "isOnline" = TRUE AND "lastSeen" < ? RETURNING id, "userId"`, now, now.Add(-offlineAfter)).Scan(ctx, &stale)
	if err != nil || len(stale) == 0 {
		return err
	}
	logger.Info("[SessionTracker] Sweeping %d stale sessions from DB...", len(stale))
	ids, users := make([]string, len(stale)), map[string]struct{}{}
	for i, session := range stale {
		s.forget(session.ID)
		ids[i] = session.ID
		if session.UserID != "" {
			users[session.UserID] = struct{}{}
		}
	}
	if s.store != nil {
		if err := s.store.Remove(ctx, ids); err != nil {
			return err
		}
	}
	for userID := range users {
		online, err := s.db.NewSelect().Model((*db.Session)(nil)).Where(`"userId" = ?`, userID).Where(`"isOnline" = TRUE`).Exists(ctx)
		if err != nil {
			return err
		}
		if !online {
			s.announce(userID, false)
		}
	}
	return nil
}

// Сесії без входу не потрапляють у БД, тож їх прибираємо за віком, як і Redis
func (s *Service) dropAbandoned() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.sessions {
		if e.userID == "" && time.Since(e.created) > sessionTTL {
			delete(s.sessions, id)
		}
	}
}

// Якщо повідомлення про завершення сесії загубилось через розрив із Redis
func (s *Service) dropEnded(ctx context.Context) error {
	s.mu.RLock()
	var ids []string
	for id, e := range s.sessions {
		if e.userID != "" {
			ids = append(ids, id)
		}
	}
	s.mu.RUnlock()
	if len(ids) == 0 {
		return nil
	}
	var ended []string
	err := s.db.NewSelect().Model((*db.Session)(nil)).Column("id").Where(`"isOnline" = FALSE`).Where("id IN (?)", bun.List(ids)).Scan(ctx, &ended)
	if err != nil {
		return err
	}
	for _, id := range ended {
		s.forget(id)
	}
	return nil
}
