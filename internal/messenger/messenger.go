// Package messenger надсилає зашифровані відповіді і пуші в сесії користувачів.
package messenger

import (
	"context"
	"strings"

	"github.com/uptrace/bun"
	"google.golang.org/protobuf/proto"

	"termigram-server/internal/logger"
	"termigram-server/internal/mqtt"
	"termigram-server/internal/session"
	"termigram-server/pb"
)

// Request — розшифрований запит клієнта.
type Request struct {
	SessionID string
	RequestID string
	Topic     string // <prefix>/<context>/<id>/req
}

type Service struct {
	sessions *session.Service
	gateway  *mqtt.Gateway
	db       *bun.DB
	prefix   string
}

func NewService(sessions *session.Service, gateway *mqtt.Gateway, d *bun.DB, prefix string) *Service {
	return &Service{sessions: sessions, gateway: gateway, db: d, prefix: prefix}
}

func (s *Service) publish(topic string, msg *pb.ServerMessage, qos byte) {
	raw, err := proto.Marshal(msg)
	if err != nil {
		logger.Error("[Messenger] Cannot encode ServerMessage: %v", err)
		return
	}
	s.gateway.Publish(topic, raw, qos)
}

// Raw відповідає без шифрування: handshake і помилки.
func (s *Service) Raw(r Request, msg *pb.ServerMessage) {
	msg.RequestId = r.RequestID
	s.publish(strings.TrimSuffix(r.Topic, "req")+"res", msg, 1)
}

func (s *Service) Error(r Request, code int32, message string) {
	// Причину помилок 5xx записав той, хто її перехопив
	if code < 500 {
		logger.Warn("[Request] Session %s: %d %s", logger.ShortID(r.SessionID), code, message)
	}
	s.Raw(r, &pb.ServerMessage{Payload: &pb.ServerMessage_ErrorRes{ErrorRes: &pb.ErrorResponse{Message: message, Code: code}}})
}

// Reply відповідає в поточну сесію.
func (s *Service) Reply(r Request, payload *pb.ServerPayload) {
	raw, err := proto.Marshal(payload)
	if err == nil {
		var data *pb.EncryptedData
		if data, err = s.sessions.Encrypt(r.SessionID, raw); err == nil {
			s.Raw(r, &pb.ServerMessage{Payload: &pb.ServerMessage_EncryptedPayload{EncryptedPayload: data}})
			return
		}
	}
	logger.Error("[Messenger] Reply %T failed for session %s: %v", payload.Payload, logger.ShortID(r.SessionID), err)
}

type Push struct {
	RequestID     string // порожній у нового повідомлення
	Payload       *pb.ServerPayload
	ExceptSession string
	FireAndForget bool // QoS 0
}

// Push надсилає в усі активні сесії вказаних користувачів.
func (s *Service) Push(userIDs []string, p Push) {
	raw, err := proto.Marshal(p.Payload)
	if err != nil {
		logger.Error("[Messenger] Cannot encode %T: %v", p.Payload.Payload, err)
		return
	}
	qos := byte(1)
	if p.FireAndForget {
		qos = 0
	}
	seen := make(map[string]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if _, dup := seen[userID]; dup {
			continue
		}
		seen[userID] = struct{}{}
		for _, id := range s.sessions.ByUser(userID) {
			if id == p.ExceptSession {
				continue
			}
			data, err := s.sessions.Encrypt(id, raw)
			if err != nil {
				continue // сесія щойно завершилась
			}
			s.publish(s.prefix+"/session/"+id+"/res", &pb.ServerMessage{
				RequestId: p.RequestID, Payload: &pb.ServerMessage_EncryptedPayload{EncryptedPayload: data}}, qos)
		}
	}
}

// Audience — хто бачить користувача: співучасники чатів і ті, в кого він у контактах (без нього самого).
func (s *Service) Audience(ctx context.Context, userID string) (ids []string, err error) {
	err = s.db.NewRaw(`SELECT peer."userId" AS id FROM chat_users me
		JOIN chat_users peer ON peer."chatId" = me."chatId"
		WHERE me."userId" = ?0 AND peer."userId" <> ?0
		UNION
		SELECT "ownerId" AS id FROM contacts WHERE "contactId" = ?0 AND "ownerId" <> ?0`, userID).Scan(ctx, &ids)
	return ids, err
}
