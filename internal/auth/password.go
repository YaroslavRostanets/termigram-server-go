package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/uptrace/bun"
	"golang.org/x/crypto/bcrypt"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/session"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

// validatePassword — правила для нового пароля; "" — пароль підходить.
func validatePassword(password string) (pb.ErrorCode, string) {
	switch {
	case text.UTF16Len(password) < 8:
		return pb.ErrorCode_PASSWORD_TOO_SHORT, "Password must be at least 8 characters long"
	case !letterRE.MatchString(password) || !digitRE.MatchString(password):
		return pb.ErrorCode_INVALID_CREDENTIALS, "Password must contain a letter and a digit"
	case len(password) > 72: // bcrypt не враховує нічого після 72 байтів
		return pb.ErrorCode_INVALID_CREDENTIALS, "Password is too long (max 72 bytes)"
	}
	return pb.ErrorCode_NONE, ""
}

type pendingReset struct {
	SessionID string `json:"sessionId"`
	UserID    string `json:"userId"` // порожній — акаунта з таким email немає
	Code      string `json:"code"`
}

// Passwords — відновлення забутого пароля і зміна з профілю.
type Passwords struct {
	db       *bun.DB
	store    ExpiringStore
	mail     *Mailer
	limiter  *LoginLimiter
	sessions *session.Service
	tokens   *RefreshTokens
}

func NewPasswords(d *bun.DB, store ExpiringStore, mail *Mailer, limiter *LoginLimiter, sessions *session.Service, tokens *RefreshTokens) *Passwords {
	return &Passwords{db: d, store: store, mail: mail, limiter: limiter, sessions: sessions, tokens: tokens}
}

func resetKey(email string) string         { return "reset:verify:" + email }
func resetAttemptsKey(email string) string { return "reset:attempts:" + email }
func resetSendsKey(email string) string    { return "reset:sends:" + email }

func declined(code pb.ErrorCode, message string) (*pb.PasswordResponse, error) {
	return &pb.PasswordResponse{ErrorCode: code, Message: message}, nil
}

// RequestReset — крок 1 відновлення: надсилає код. Відповіді на обох кроках однакові, чи є акаунт,
// чи немає: інакше тут можна було б перевіряти, хто зареєстрований.
func (p *Passwords) RequestReset(ctx context.Context, sessionID string, req *pb.RequestPasswordResetRequest) (*pb.PasswordResponse, error) {
	email := text.NormalizeEmail(req.GetEmail())
	if email == "" || len(email) > 254 {
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, "Email is required")
	}
	sends, err := p.store.Increment(ctx, resetSendsKey(email), time.Hour)
	if err != nil {
		return nil, err
	}
	if sends > maxCodesPerHour {
		return declined(pb.ErrorCode_TOO_MANY_ATTEMPTS, "Too many codes requested for this email. Try again in an hour")
	}

	var ids []string
	if err := p.db.NewSelect().Model((*db.User)(nil)).Column("id").Where("email = ?", email).Scan(ctx, &ids); err != nil {
		return nil, err
	}
	code, err := newCode()
	if err != nil {
		return nil, err
	}
	pending := pendingReset{SessionID: sessionID, Code: code}
	if len(ids) > 0 {
		pending.UserID = ids[0]
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return nil, err
	}
	if _, err := p.store.Delete(ctx, resetAttemptsKey(email)); err != nil {
		return nil, err
	}
	if err := p.store.Set(ctx, resetKey(email), string(raw), codeTTL); err != nil {
		return nil, err
	}
	// У фоні: тривалість відправки теж видала б, що акаунт існує
	if pending.UserID != "" {
		go p.mail.SendCode(context.Background(), passwordResetCode, email, code, codeTTL)
	}
	return &pb.PasswordResponse{Success: true, Message: "If this email is registered, a code was sent to it"}, nil
}

// Reset — крок 2: за правильним кодом змінює пароль і завершує всі сесії користувача.
func (p *Passwords) Reset(ctx context.Context, sessionID string, req *pb.ResetPasswordRequest) (*pb.PasswordResponse, error) {
	const expired = "Code expired. Request a new one"
	email := text.NormalizeEmail(req.GetEmail())
	// До перевірки коду: невдалий пароль не витрачає спробу
	if code, invalid := validatePassword(req.GetNewPassword()); invalid != "" {
		return declined(code, invalid)
	}

	raw, err := p.store.Get(ctx, resetKey(email))
	if err != nil {
		return nil, err
	}
	var pending pendingReset
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &pending); err != nil {
			return nil, err
		}
	}
	// Код дійсний лише в сесії, що його запросила
	if raw == "" || pending.SessionID != sessionID {
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, expired)
	}

	attempts, err := p.store.Increment(ctx, resetAttemptsKey(email), codeTTL)
	if err != nil {
		return nil, err
	}
	if attempts > maxAttempts || pending.UserID == "" || pending.Code != text.Trim(req.GetCode()) {
		if attempts >= maxAttempts {
			if _, err := p.store.Delete(ctx, resetKey(email)); err != nil {
				return nil, err
			}
			return declined(pb.ErrorCode_TOO_MANY_ATTEMPTS, "Too many wrong attempts. Request a new code")
		}
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, fmt.Sprintf("Wrong code. Attempts left: %d", maxAttempts-attempts))
	}
	// З двох паралельних запитів код спрацює лише в одному
	if taken, err := p.store.Delete(ctx, resetKey(email)); err != nil {
		return nil, err
	} else if !taken {
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, expired)
	}
	if _, err := p.store.Delete(ctx, resetAttemptsKey(email)); err != nil {
		return nil, err
	}

	if err := p.save(ctx, pending.UserID, req.GetNewPassword(), "", ""); err != nil {
		return nil, err
	}
	if err := p.limiter.Reset(ctx, email); err != nil {
		return nil, err
	}
	logger.Info("[Auth] User %s: password reset", pending.UserID)
	return &pb.PasswordResponse{Success: true, Message: "Password changed"}, nil
}

// Change — зміна з профілю. Поточна сесія і збережений вхід цього пристрою лишаються, решта завершується.
func (p *Passwords) Change(ctx context.Context, sessionID, userID string, req *pb.ChangePasswordRequest) (*pb.PasswordResponse, error) {
	if code, invalid := validatePassword(req.GetNewPassword()); invalid != "" {
		return declined(code, invalid)
	}
	if req.GetNewPassword() == req.GetCurrentPassword() {
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, "The new password must be different")
	}
	// Інакше з чужої відкритої сесії пароль можна було б підбирати
	if allowed, err := p.limiter.Allow(ctx, userID); err != nil {
		return nil, err
	} else if !allowed {
		return declined(pb.ErrorCode_TOO_MANY_ATTEMPTS, p.limiter.Message())
	}
	user := &db.User{}
	if err := p.db.NewSelect().Model(user).Column("passwordHash").Where("id = ?", userID).Scan(ctx); err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.GetCurrentPassword())) != nil {
		return declined(pb.ErrorCode_INVALID_CREDENTIALS, "Current password is wrong")
	}
	if err := p.limiter.Reset(ctx, userID); err != nil {
		return nil, err
	}
	if err := p.save(ctx, userID, req.GetNewPassword(), sessionID, req.GetRefreshToken()); err != nil {
		return nil, err
	}
	logger.Info("[Auth] User %s: password changed", userID)
	return &pb.PasswordResponse{Success: true, Message: "Password changed"}, nil
}

func (p *Passwords) save(ctx context.Context, userID, password, exceptSession, exceptToken string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return err
	}
	if _, err := p.db.NewUpdate().Model(&db.User{ID: userID, PasswordHash: string(hash), UpdatedAt: db.Now()}).
		Column("passwordHash", "updatedAt").WherePK().Exec(ctx); err != nil {
		return err
	}
	// До сесій: інакше завершена сесія встигла б увійти знову
	if err := p.tokens.RevokeAll(ctx, userID, exceptToken); err != nil {
		return err
	}
	for _, id := range p.sessions.ByUser(userID) {
		if id != exceptSession {
			if err := p.sessions.Logout(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}
