// Package identity — постійний ключ підпису сервера (Ed25519), спільний для всіх екземплярів.
// Канал до клієнта вважається чужим: відповісти на handshake може будь-хто. Клієнт знає публічний
// ключ сервера наперед (server_key у config.json) і приймає лише підписану ним відповідь.
package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/uptrace/bun"

	"termigram-server/internal/db"
)

const signContext = "termigram-handshake-v1\x00"

type Service struct {
	db  *bun.DB
	key ed25519.PrivateKey
}

func NewService(d *bun.DB) *Service { return &Service{db: d} }

func (s *Service) Load(ctx context.Context) error {
	var rows []db.ServerIdentity
	read := s.db.NewSelect().Model(&rows).Where("id = 1")
	if err := read.Scan(ctx); err != nil {
		return err
	}
	if len(rows) == 0 {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return err
		}
		// Інший екземпляр міг щойно записати свій ключ: тоді чинний його
		_, err = s.db.NewInsert().Model(&db.ServerIdentity{ID: 1, PrivateKey: base64.StdEncoding.EncodeToString(der)}).
			On("CONFLICT DO NOTHING").Exec(ctx)
		if err != nil {
			return err
		}
		if err := read.Scan(ctx); err != nil {
			return err
		}
	}
	invalid := errors.New("server_identity contains an invalid key")
	if len(rows) == 0 {
		return invalid
	}
	der, err := base64.StdEncoding.DecodeString(rows[0].PrivateKey)
	if err != nil {
		return invalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return invalid
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return invalid
	}
	s.key = key
	// Незалежно від LOG_LEVEL: ключ потрібен для config.json клієнтів
	fmt.Println("[Identity] Server key for clients:", s.PublicKey())
	return nil
}

func (s *Service) PublicKey() string {
	return base64.RawURLEncoding.EncodeToString(s.key.Public().(ed25519.PublicKey))
}

// SignHandshake: обидва ключі мають рівно 32 байти, тому межі полів однозначні. Одноразовий ключ
// клієнта в підписі не дає повторити стару відповідь.
func (s *Service) SignHandshake(clientKey, serverKey []byte, sessionID string) []byte {
	msg := append([]byte(signContext), clientKey...)
	msg = append(msg, serverKey...)
	return ed25519.Sign(s.key, append(msg, sessionID...))
}
