// Package dispatcher розшифровує запити з MQTT і передає їх обробникам.
package dispatcher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"termigram-server/internal/auth"
	"termigram-server/internal/chat"
	"termigram-server/internal/contact"
	"termigram-server/internal/logger"
	"termigram-server/internal/messenger"
	"termigram-server/internal/profile"
	"termigram-server/internal/queue"
	"termigram-server/internal/secret"
	"termigram-server/internal/session"
	"termigram-server/pb"
)

const (
	slowRequest    = 2 * time.Second
	requestTimeout = 30 * time.Second
)

type Dispatcher struct {
	prefix    string // з "/" у кінці
	sessions  *session.Service
	messenger *messenger.Service
	auth      *auth.Handler
	chat      *chat.Handler
	contact   *contact.Handler
	profile   *profile.Handler
	secret    *secret.Handler
	queue     *queue.Keyed // запити однієї сесії — строго за порядком надходження
}

func New(prefix string, sessions *session.Service, m *messenger.Service, a *auth.Handler, c *chat.Handler,
	ct *contact.Handler, p *profile.Handler, s *secret.Handler) *Dispatcher {
	return &Dispatcher{prefix: prefix + "/", sessions: sessions, messenger: m, auth: a, chat: c, contact: ct, profile: p, secret: s, queue: queue.New()}
}

// Handle приймає сире повідомлення <prefix>/<context>/<id>/req і не блокує.
func (d *Dispatcher) Handle(topic string, payload []byte) {
	rest, ok := strings.CutPrefix(topic, d.prefix)
	if !ok {
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[2] != "req" {
		return
	}
	d.queue.Do(parts[0]+"/"+parts[1], func() { d.process(parts[0], parts[1], topic, payload) })
}

// Drain чекає завершення прийнятих запитів.
func (d *Dispatcher) Drain(timeout time.Duration) {
	if !d.queue.Wait(timeout) {
		logger.Warn("[Dispatcher] Some requests did not finish before the shutdown")
	}
}

func (d *Dispatcher) process(kind, id, topic string, payload []byte) {
	var msg pb.ClientMessage
	if err := proto.Unmarshal(payload, &msg); err != nil {
		logger.Warn("[Dispatcher] Cannot decode ClientMessage (%d bytes): %v", len(payload), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	r := messenger.Request{SessionID: id, RequestID: msg.GetRequestId(), Topic: topic}

	switch kind {
	case "handshake":
		if req := msg.GetHandshakeReq(); req != nil {
			timed(req, func() { d.auth.Handshake(ctx, r, req) })
		}
	case "session":
		if request := d.open(ctx, r, msg.GetEncryptedPayload()); request != nil {
			timed(request.Payload, func() { d.route(ctx, r, request) })
		}
	}
}

// Повільні запити видно завжди, решту — лише з LOG_LEVEL=debug
func timed(request any, fn func()) {
	started := time.Now()
	fn()
	elapsed := time.Since(started)
	if elapsed < slowRequest && logger.Current() > logger.LevelDebug {
		return
	}
	name := fmt.Sprintf("%T", request)
	name = name[strings.LastIndexAny(name, "._")+1:]
	if elapsed >= slowRequest {
		logger.Warn("[Dispatcher] Slow request %s: %d ms", name, elapsed.Milliseconds())
	} else {
		logger.Debug("[Dispatcher] %s: %d ms", name, elapsed.Milliseconds())
	}
}

// open перевіряє сесію і розшифровує запит. nil — запит далі не обробляється.
func (d *Dispatcher) open(ctx context.Context, r messenger.Request, data *pb.EncryptedData) *pb.SessionPayload {
	short := logger.ShortID(r.SessionID)
	// Сесію міг створити інший екземпляр
	if d.sessions.User(r.SessionID) == "" {
		if err := d.sessions.Load(ctx, r.SessionID); err != nil {
			logger.Error("[Dispatcher] Cannot load session %s: %v", short, err)
			return nil
		}
	}
	if !d.sessions.Has(r.SessionID) {
		// Без Redis сесії живуть у пам'яті, тож після перезапуску сервера клієнт звертається
		// з невідомою. Без відповіді він лише чекав би таймауту.
		logger.Info("[Dispatcher] Unknown session %s, the client must log in again", short)
		d.messenger.Error(r, 401, "Session expired")
		return nil
	}
	d.sessions.Touch(r.SessionID)
	if data == nil {
		logger.Warn("[Dispatcher] No encrypted payload for session %s", short)
		return nil
	}
	raw, err := d.sessions.Decrypt(r.SessionID, data)
	if err != nil {
		logger.Warn("[Dispatcher] Decryption failed for session %s: %v", short, err)
		return nil
	}
	request := &pb.SessionPayload{}
	if err := proto.Unmarshal(raw, request); err != nil {
		logger.Warn("[Dispatcher] Cannot decode SessionPayload for session %s: %v", short, err)
		return nil
	}
	return request
}

func (d *Dispatcher) route(ctx context.Context, r messenger.Request, request *pb.SessionPayload) {
	switch p := request.Payload.(type) {
	case *pb.SessionPayload_SendMessageReq:
		d.chat.SendMessage(ctx, r, p.SendMessageReq)
	case *pb.SessionPayload_UpdateCursorReq:
		d.chat.UpdateCursor(ctx, r, p.UpdateCursorReq)
	case *pb.SessionPayload_Typing:
		d.chat.Typing(ctx, r, p.Typing)
	case *pb.SessionPayload_PingReq:
		// Активність сесії вже оновив Touch
	case *pb.SessionPayload_RegisterReq:
		d.auth.Register(ctx, r, p.RegisterReq)
	case *pb.SessionPayload_VerifyEmailReq:
		d.auth.VerifyEmail(ctx, r, p.VerifyEmailReq)
	case *pb.SessionPayload_LoginReq:
		d.auth.Login(ctx, r, p.LoginReq)
	case *pb.SessionPayload_RequestPasswordResetReq:
		d.auth.RequestPasswordReset(ctx, r, p.RequestPasswordResetReq)
	case *pb.SessionPayload_ResetPasswordReq:
		d.auth.ResetPassword(ctx, r, p.ResetPasswordReq)
	case *pb.SessionPayload_ChangePasswordReq:
		d.auth.ChangePassword(ctx, r, p.ChangePasswordReq)
	case *pb.SessionPayload_LogoutReq:
		d.auth.Logout(ctx, r, p.LogoutReq)
	case *pb.SessionPayload_RefreshSessionReq:
		d.auth.Refresh(ctx, r, p.RefreshSessionReq)
	case *pb.SessionPayload_ContactReq:
		d.contact.Handle(ctx, r, p.ContactReq)
	case *pb.SessionPayload_GetChatsReq:
		d.chat.GetChats(ctx, r, p.GetChatsReq)
	case *pb.SessionPayload_GetMessagesReq:
		d.chat.GetMessages(ctx, r, p.GetMessagesReq)
	case *pb.SessionPayload_CreateDialogReq:
		d.chat.CreateDialog(ctx, r, p.CreateDialogReq)
	case *pb.SessionPayload_DeleteDialogReq:
		d.chat.DeleteDialog(ctx, r, p.DeleteDialogReq)
	case *pb.SessionPayload_MarkAsReadReq:
		d.chat.MarkAsRead(ctx, r, p.MarkAsReadReq)
	case *pb.SessionPayload_LeaveGroupReq:
		d.chat.LeaveGroup(ctx, r, p.LeaveGroupReq)
	case *pb.SessionPayload_AddGroupMemberReq:
		d.chat.AddGroupMember(ctx, r, p.AddGroupMemberReq)
	case *pb.SessionPayload_GetUsersReq:
		d.chat.GetUsers(ctx, r, p.GetUsersReq)
	case *pb.SessionPayload_SearchUsersReq:
		d.chat.SearchUsers(ctx, r, p.SearchUsersReq)
	case *pb.SessionPayload_GetProfileReq:
		d.profile.Get(ctx, r)
	case *pb.SessionPayload_UpdateProfileReq:
		d.profile.Update(ctx, r, p.UpdateProfileReq)
	case *pb.SessionPayload_SecretChatOffer:
		d.secret.Offer(ctx, r, p.SecretChatOffer)
	case *pb.SessionPayload_SecretChatAnswer:
		d.secret.Answer(r, p.SecretChatAnswer)
	case *pb.SessionPayload_SecretChatIceCandidate:
		d.secret.IceCandidate(r, p.SecretChatIceCandidate)
	case *pb.SessionPayload_SecretChatReject:
		d.secret.Reject(r, p.SecretChatReject)
	case *pb.SessionPayload_SecretChatClose:
		d.secret.Close(r, p.SecretChatClose)
	default:
		logger.Warn("[Dispatcher] Unrecognized or empty SessionPayload for session %s", logger.ShortID(r.SessionID))
	}
}
