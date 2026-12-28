// Package auth — handshake, вхід, реєстрація з кодом на email і вихід.
package auth

import (
	"context"
	"strings"

	"github.com/uptrace/bun"
	"golang.org/x/crypto/bcrypt"

	"termigram-server/internal/db"
	"termigram-server/internal/identity"
	"termigram-server/internal/logger"
	"termigram-server/internal/messenger"
	"termigram-server/internal/session"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

type Handler struct {
	db           *bun.DB
	sessions     *session.Service
	identity     *identity.Service
	registration *Registration
	passwords    *Passwords
	limiter      *LoginLimiter
	messenger    *messenger.Service
	iceServers   []*pb.IceServer
}

func NewHandler(d *bun.DB, sessions *session.Service, id *identity.Service, registration *Registration,
	passwords *Passwords, limiter *LoginLimiter, m *messenger.Service, iceServers []*pb.IceServer) *Handler {
	return &Handler{db: d, sessions: sessions, identity: id, registration: registration, passwords: passwords,
		limiter: limiter, messenger: m, iceServers: iceServers}
}

func (h *Handler) Handshake(ctx context.Context, r messenger.Request, req *pb.HandshakeRequest) {
	id, publicKey, err := h.sessions.Establish(ctx, req.GetPublicKey())
	if err != nil {
		logger.Error("[Handshake] Failed: %v", err)
		return
	}
	h.messenger.Raw(r, &pb.ServerMessage{Payload: &pb.ServerMessage_HandshakeRes{HandshakeRes: &pb.HandshakeResponse{
		Success: true, PublicKey: publicKey, SessionId: id,
		Signature: h.identity.SignHandshake(req.GetPublicKey(), publicKey, id),
	}}})
	logger.Info("[Handshake] Session %s established", logger.ShortID(id))
}

func (h *Handler) fail(r messenger.Request, err error) {
	logger.Error("[Auth] Session %s: request failed: %v", logger.ShortID(r.SessionID), err)
	h.messenger.Error(r, 500, "Error processing auth request on server")
}

func (h *Handler) Login(ctx context.Context, r messenger.Request, req *pb.LoginRequest) {
	res, err := h.login(ctx, r.SessionID, req)
	if err != nil {
		h.fail(r, err)
		return
	}
	// Без email та імені: лише результат
	if res.Success {
		logger.Info("[Auth] Session %s: user %s logged in", logger.ShortID(r.SessionID), res.UserId)
	} else {
		logger.Warn("[Auth] Session %s: login declined, code %d", logger.ShortID(r.SessionID), res.ErrorCode)
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_LoginRes{LoginRes: res}})
}

func (h *Handler) login(ctx context.Context, sessionID string, req *pb.LoginRequest) (*pb.LoginResponse, error) {
	decline := func(code pb.ErrorCode, message string) (*pb.LoginResponse, error) {
		return &pb.LoginResponse{ErrorCode: code, Message: message}, nil
	}
	email := text.NormalizeEmail(req.GetEmail())
	if email == "" || req.GetPassword() == "" {
		return decline(pb.ErrorCode_INVALID_CREDENTIALS, "Email and password are required")
	}
	if allowed, err := h.limiter.Allow(ctx, email); err != nil {
		return nil, err
	} else if !allowed {
		return decline(pb.ErrorCode_TOO_MANY_ATTEMPTS, h.limiter.Message())
	}
	var users []db.User
	if err := h.db.NewSelect().Model(&users).Where("email = ?", email).Scan(ctx); err != nil {
		return nil, err
	}
	if len(users) == 0 || bcrypt.CompareHashAndPassword([]byte(users[0].PasswordHash), []byte(req.GetPassword())) != nil {
		return decline(pb.ErrorCode_INVALID_CREDENTIALS, "Invalid email or password")
	}
	if err := h.limiter.Reset(ctx, email); err != nil {
		return nil, err
	}
	user := users[0]
	if !user.IsVerified {
		return decline(pb.ErrorCode_ACCOUNT_NOT_VERIFIED, "Please verify your email first")
	}
	// До відповіді: наступний запит може обробляти інший екземпляр
	if err := h.sessions.Login(ctx, sessionID, user.ID); err != nil {
		return nil, err
	}
	return &pb.LoginResponse{
		Success: true, SessionId: sessionID, Message: "Login successful",
		UserId: user.ID, DisplayName: user.DisplayName, Username: user.Username, IceServers: h.iceServers,
	}, nil
}

func (h *Handler) Register(ctx context.Context, r messenger.Request, req *pb.RegisterRequest) {
	res, err := h.registration.Initiate(ctx, r.SessionID, req)
	if err != nil {
		h.fail(r, err)
		return
	}
	if res.Success {
		logger.Info("[Auth] Session %s: registration started", logger.ShortID(r.SessionID))
	} else {
		logger.Warn("[Auth] Session %s: registration declined, code %d", logger.ShortID(r.SessionID), res.ErrorCode)
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_RegisterRes{RegisterRes: res}})
}

func (h *Handler) VerifyEmail(ctx context.Context, r messenger.Request, req *pb.VerifyEmailRequest) {
	res, err := h.registration.Verify(ctx, r.SessionID, req)
	if err != nil {
		h.fail(r, err)
		return
	}
	if !res.Success {
		logger.Warn("[Auth] Session %s: email verification declined", logger.ShortID(r.SessionID))
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_VerifyEmailRes{VerifyEmailRes: res}})
}

func (h *Handler) RequestPasswordReset(ctx context.Context, r messenger.Request, req *pb.RequestPasswordResetRequest) {
	res, err := h.passwords.RequestReset(ctx, r.SessionID, req)
	h.replyPassword(r, res, err)
}

func (h *Handler) ResetPassword(ctx context.Context, r messenger.Request, req *pb.ResetPasswordRequest) {
	res, err := h.passwords.Reset(ctx, r.SessionID, req)
	h.replyPassword(r, res, err)
}

func (h *Handler) ChangePassword(ctx context.Context, r messenger.Request, req *pb.ChangePasswordRequest) {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	res, err := h.passwords.Change(ctx, r.SessionID, userID, req)
	h.replyPassword(r, res, err)
}

func (h *Handler) replyPassword(r messenger.Request, res *pb.PasswordResponse, err error) {
	if err != nil {
		h.fail(r, err)
		return
	}
	if !res.Success {
		logger.Warn("[Auth] Session %s: password request declined, code %d", logger.ShortID(r.SessionID), res.ErrorCode)
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_PasswordRes{PasswordRes: res}})
}

func (h *Handler) Logout(ctx context.Context, r messenger.Request) {
	if err := h.sessions.Logout(ctx, r.SessionID); err != nil {
		logger.Error("[Auth] Session %s: logout failed: %v", logger.ShortID(r.SessionID), err)
		return
	}
	logger.Info("[Auth] Session %s: logged out", logger.ShortID(r.SessionID))
}

// Prepare заповнює displayNameNorm користувачам, створеним до появи колонки.
func (h *Handler) Prepare(ctx context.Context) error {
	// Лише адреси: логін і пароль TURN у лог не потрапляють
	var urls []string
	for _, s := range h.iceServers {
		urls = append(urls, s.Urls...)
	}
	if len(urls) == 0 {
		urls = []string{"none"}
	}
	logger.Info("[SecretChat] ICE servers: %s", strings.Join(urls, ", "))

	var users []db.User
	if err := h.db.NewSelect().Model(&users).Column("id", "displayName").Where(`"displayNameNorm" IS NULL`).Scan(ctx); err != nil {
		return err
	}
	for _, u := range users {
		// Однакові імена UNIQUE не дасть зберегти: такого користувача пропускаємо
		if _, err := h.db.NewUpdate().Model((*db.User)(nil)).Set(`"displayNameNorm" = ?`, text.NormalizeDisplayName(u.DisplayName)).
			Where("id = ?", u.ID).Exec(ctx); err != nil {
			logger.Error("[Auth] Cannot backfill displayNameNorm for user %s: %v", u.ID, err)
		}
	}
	if len(users) > 0 {
		logger.Info("[Auth] Backfilled displayNameNorm for %d user(s)", len(users))
	}
	return nil
}
