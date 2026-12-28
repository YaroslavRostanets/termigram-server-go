// Package secret — сліпий сигналінг секретних чатів: пакет одразу йде в сесії отримувача (QoS 0).
// Стану немає, тож пакети одного чату можуть обробляти різні екземпляри сервера. Вміст пакетів
// (SDP, кандидати з IP-адресами, ключі) не пишемо ні в БД, ні в лог.
package secret

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/messenger"
	"termigram-server/internal/session"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

const (
	maxSDP       = 32 * 1024
	maxCandidate = 2 * 1024
	maxReason    = 100
	keySize      = 32
)

type Handler struct {
	db        *bun.DB
	sessions  *session.Service
	messenger *messenger.Service
}

func NewHandler(d *bun.DB, sessions *session.Service, m *messenger.Service) *Handler {
	return &Handler{db: d, sessions: sessions, messenger: m}
}

// signal — спільні поля всіх пакетів.
type signal interface {
	GetSessionId() string
	GetRecipientId() string
}

func (h *Handler) relay(r messenger.Request, name, pushID string, s signal, valid bool, build func(senderID string) (*pb.ServerPayload, error)) {
	senderID := h.sessions.User(r.SessionID)
	if senderID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	chatID, recipient := s.GetSessionId(), s.GetRecipientId()
	if !valid || len(chatID) != 36 || uuid.Validate(chatID) != nil || recipient == "" || recipient == senderID {
		h.messenger.Error(r, 400, "Invalid secret chat request")
		return
	}
	payload, err := build(senderID)
	if err != nil {
		logger.Error("[SecretChat] Cannot relay a signal: %v", err)
		return
	}
	if payload == nil {
		logger.Info("[SecretChat] %s %s: recipient is offline", name, chatID[:8])
		h.push(senderID, "push-secret-reject", "", &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatReject{
			SecretChatReject: &pb.SecretChatReject{SessionId: chatID, SenderId: recipient, Reason: "offline"}}})
		return
	}
	h.push(recipient, pushID, "", payload)
	logger.Info("[SecretChat] %s %s: relayed to %d session(s)", name, chatID[:8], len(h.sessions.ByUser(recipient)))

	// Запрошення отримали всі пристрої; решті повідомляємо, що на нього вже відповіли
	switch payload.Payload.(type) {
	case *pb.ServerPayload_SecretChatAnswer, *pb.ServerPayload_SecretChatReject:
		h.push(senderID, "push-secret-close", r.SessionID, &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatClose{
			SecretChatClose: &pb.SecretChatClose{SessionId: chatID, SenderId: senderID, Reason: "answered on another device"}}})
	}
}

func (h *Handler) push(userID, pushID, except string, payload *pb.ServerPayload) {
	h.messenger.Push([]string{userID}, messenger.Push{RequestID: pushID, ExceptSession: except, FireAndForget: true, Payload: payload})
}

func fits(s string, limit int) bool {
	return s != "" && (len(s) <= limit || text.UTF16Len(s) <= limit)
}

func (h *Handler) Offer(ctx context.Context, r messenger.Request, s *pb.SecretChatOffer) {
	valid := fits(s.GetSdpOffer(), maxSDP) && len(s.GetEphemeralPubKey()) == keySize
	h.relay(r, "SecretChatOffer", "push-secret-offer", s, valid, func(senderID string) (*pb.ServerPayload, error) {
		if !h.sessions.Online(s.GetRecipientId()) {
			return nil, nil
		}
		// Ім'я беремо з БД: клієнт міг би назватися ким завгодно
		sender := &db.User{}
		if err := h.db.NewSelect().Model(sender).Column("displayName").Where("id = ?", senderID).Scan(ctx); err != nil {
			return nil, err
		}
		offer := &pb.SecretChatOffer{SessionId: s.GetSessionId(), SenderId: senderID, SenderName: sender.DisplayName,
			SdpOffer: s.GetSdpOffer(), EphemeralPubKey: s.GetEphemeralPubKey()}
		return &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatOffer{SecretChatOffer: offer}}, nil
	})
}

func (h *Handler) Answer(r messenger.Request, s *pb.SecretChatAnswer) {
	valid := fits(s.GetSdpAnswer(), maxSDP) && len(s.GetEphemeralPubKey()) == keySize
	h.relay(r, "SecretChatAnswer", "push-secret-answer", s, valid, func(senderID string) (*pb.ServerPayload, error) {
		return &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatAnswer{SecretChatAnswer: &pb.SecretChatAnswer{
			SessionId: s.GetSessionId(), SenderId: senderID, SdpAnswer: s.GetSdpAnswer(), EphemeralPubKey: s.GetEphemeralPubKey()}}}, nil
	})
}

func (h *Handler) IceCandidate(r messenger.Request, s *pb.SecretChatIceCandidate) {
	h.relay(r, "SecretChatIceCandidate", "push-secret-ice", s, fits(s.GetCandidateJson(), maxCandidate), func(senderID string) (*pb.ServerPayload, error) {
		return &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatIceCandidate{SecretChatIceCandidate: &pb.SecretChatIceCandidate{
			SessionId: s.GetSessionId(), SenderId: senderID, CandidateJson: s.GetCandidateJson()}}}, nil
	})
}

func (h *Handler) Reject(r messenger.Request, s *pb.SecretChatReject) {
	h.relay(r, "SecretChatReject", "push-secret-reject", s, true, func(senderID string) (*pb.ServerPayload, error) {
		return &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatReject{SecretChatReject: &pb.SecretChatReject{
			SessionId: s.GetSessionId(), SenderId: senderID, Reason: text.CutUTF16(s.GetReason(), maxReason)}}}, nil
	})
}

func (h *Handler) Close(r messenger.Request, s *pb.SecretChatClose) {
	h.relay(r, "SecretChatClose", "push-secret-close", s, true, func(senderID string) (*pb.ServerPayload, error) {
		return &pb.ServerPayload{Payload: &pb.ServerPayload_SecretChatClose{SecretChatClose: &pb.SecretChatClose{
			SessionId: s.GetSessionId(), SenderId: senderID, Reason: text.CutUTF16(s.GetReason(), maxReason)}}}, nil
	})
}
