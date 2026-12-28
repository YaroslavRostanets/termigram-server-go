package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"golang.org/x/crypto/bcrypt"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

const (
	codeTTL     = 10 * time.Minute
	maxAttempts = 5
	// Нова реєстрація скидає лічильник спроб, тому кількість кодів на email теж обмежена:
	// інакше код можна було б підбирати нескінченно (і засипати чужу скриньку листами).
	maxCodesPerHour = 5
	bcryptCost      = 10
)

var letterRE, digitRE = regexp.MustCompile(`\p{L}`), regexp.MustCompile(`[0-9]`)

type pendingRegistration struct {
	SessionID    string `json:"sessionId"`
	Username     string `json:"username"`
	Email        string `json:"email"`
	PasswordHash string `json:"passwordHash"`
	DisplayName  string `json:"displayName"`
	Code         string `json:"code"`
}

type Registration struct {
	db    *bun.DB
	store ExpiringStore
	mail  *Mailer
}

func NewRegistration(d *bun.DB, store ExpiringStore, mail *Mailer) *Registration {
	return &Registration{db: d, store: store, mail: mail}
}

func pendingKey(email string) string  { return "reg:verify:" + email }
func attemptsKey(email string) string { return "reg:attempts:" + email }
func sendsKey(email string) string    { return "reg:sends:" + email }

// Initiate — крок 1: перевіряє дані, зберігає їх із кодом і надсилає код. У БД до підтвердження
// нічого не потрапляє.
func (r *Registration) Initiate(ctx context.Context, sessionID string, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	username, password := text.NormalizeUsername(req.GetUsername()), req.GetPassword()
	email, displayName := text.NormalizeEmail(req.GetEmail()), text.Trim(req.GetDisplayName())
	fail := func(code pb.ErrorCode, message string) (*pb.RegisterResponse, error) {
		return &pb.RegisterResponse{ErrorCode: code, Message: message}, nil
	}

	if invalid := text.ValidateUsername(username); invalid != "" {
		return fail(pb.ErrorCode_INVALID_CREDENTIALS, invalid)
	}
	if text.UTF16Len(password) < 8 {
		return fail(pb.ErrorCode_PASSWORD_TOO_SHORT, "Password must be at least 8 characters long")
	}
	if !letterRE.MatchString(password) || !digitRE.MatchString(password) {
		return fail(pb.ErrorCode_INVALID_CREDENTIALS, "Password must contain a letter and a digit")
	}
	// bcrypt не враховує нічого після 72 байтів
	if len(password) > 72 {
		return fail(pb.ErrorCode_INVALID_CREDENTIALS, "Password is too long (max 72 bytes)")
	}
	if !text.ValidEmail(email) {
		return fail(pb.ErrorCode_INVALID_EMAIL_FORMAT, "Invalid email format")
	}
	if invalid := text.ValidateDisplayName(displayName); invalid != "" {
		return fail(pb.ErrorCode_INVALID_CREDENTIALS, invalid)
	}

	for _, check := range []struct {
		column, value string
		code          pb.ErrorCode
		message       string
	}{
		{"displayNameNorm", text.NormalizeDisplayName(displayName), pb.ErrorCode_DISPLAY_NAME_TAKEN, "Display name is already taken"},
		{"username", username, pb.ErrorCode_USERNAME_TAKEN, "Username is already taken"},
		{"email", email, pb.ErrorCode_USER_ALREADY_EXISTS, "User with this email already exists"},
	} {
		taken, err := r.db.NewSelect().Model((*db.User)(nil)).Where("? = ?", bun.Ident(check.column), check.value).Exists(ctx)
		if err != nil {
			return nil, err
		}
		if taken {
			return fail(check.code, check.message)
		}
	}

	sends, err := r.store.Increment(ctx, sendsKey(email), time.Hour)
	if err != nil {
		return nil, err
	}
	if sends > maxCodesPerHour {
		return fail(pb.ErrorCode_INVALID_CREDENTIALS, "Too many codes requested for this email. Try again in an hour")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return nil, err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return nil, err
	}
	code := strconv.FormatInt(100000+n.Int64(), 10)
	raw, err := json.Marshal(pendingRegistration{sessionID, username, email, string(hash), displayName, code})
	if err != nil {
		return nil, err
	}
	if _, err := r.store.Delete(ctx, attemptsKey(email)); err != nil {
		return nil, err
	}
	if err := r.store.Set(ctx, pendingKey(email), string(raw), codeTTL); err != nil {
		return nil, err
	}

	message := "Verification code sent"
	if !r.mail.SendCode(ctx, email, code, codeTTL) {
		if !r.mail.CodeIsLogged() {
			if _, err := r.store.Delete(ctx, pendingKey(email)); err != nil {
				return nil, err
			}
			return fail(pb.ErrorCode_INTERNAL_ERROR, "Could not send the verification email. Try again later")
		}
		message = "Email was not sent: the code is in the server console"
	}
	return &pb.RegisterResponse{Success: true, VerificationRequired: true, Message: message}, nil
}

// Verify — крок 2: звіряє код і лише тоді створює підтвердженого користувача.
func (r *Registration) Verify(ctx context.Context, sessionID string, req *pb.VerifyEmailRequest) (*pb.VerifyEmailResponse, error) {
	email, code := text.NormalizeEmail(req.GetEmail()), text.Trim(req.GetCode())
	fail := func(message string) (*pb.VerifyEmailResponse, error) {
		return &pb.VerifyEmailResponse{Message: message}, nil
	}
	const expired = "Code expired. Please register again"

	raw, err := r.store.Get(ctx, pendingKey(email))
	if err != nil {
		return nil, err
	}
	var pending pendingRegistration
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &pending); err != nil {
			return nil, err
		}
	}
	// Код дійсний лише в сесії, що почала реєстрацію. Інакше хтось міг би зареєструвати
	// чужий email зі своїм паролем, а власник скриньки підтвердив би йому акаунт.
	if raw == "" || pending.SessionID != sessionID {
		return fail(expired)
	}

	attempts, err := r.store.Increment(ctx, attemptsKey(email), codeTTL)
	if err != nil {
		return nil, err
	}
	if attempts > maxAttempts || pending.Code != code {
		if attempts >= maxAttempts {
			if _, err := r.store.Delete(ctx, pendingKey(email)); err != nil {
				return nil, err
			}
			return fail("Too many wrong attempts. Please register again")
		}
		return fail(fmt.Sprintf("Wrong code. Attempts left: %d", maxAttempts-attempts))
	}

	// Забираємо запис до вставки: з двох паралельних запитів акаунт створить лише один
	if taken, err := r.store.Delete(ctx, pendingKey(email)); err != nil {
		return nil, err
	} else if !taken {
		return fail(expired)
	}
	if _, err := r.store.Delete(ctx, attemptsKey(email)); err != nil {
		return nil, err
	}

	now := db.Now()
	_, err = r.db.NewInsert().Model(&db.User{
		ID: uuid.NewString(), Username: pending.Username, Email: pending.Email, PasswordHash: pending.PasswordHash,
		DisplayName: pending.DisplayName, DisplayNameNorm: text.NormalizeDisplayName(pending.DisplayName),
		IsVerified: true, CreatedAt: now, UpdatedAt: now,
	}).Exec(ctx)
	// Поки код чекав на підтвердження, username/email/ім'я міг зайняти хтось інший
	if db.IsUniqueViolation(err) {
		return fail("Username, email or display name was just taken. Please register again")
	}
	if err != nil {
		return nil, err
	}
	logger.Info("[Auth] New user verified and created")
	return &pb.VerifyEmailResponse{Success: true, Message: "Account verified"}, nil
}
