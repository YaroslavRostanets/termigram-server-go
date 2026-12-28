package auth

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wneessen/go-mail"

	"termigram-server/internal/config"
	"termigram-server/internal/logger"
)

// Клієнт чекає відповідь на реєстрацію 20 с — не зависаємо довше
const mailTimeout = 10 * time.Second

// Призначення коду: у темі й тексті листа
const (
	verificationCode  = "verification"
	passwordResetCode = "password reset"
)

type Mailer struct {
	client     *mail.Client // nil — SMTP не налаштовано
	from       string
	production bool
}

func NewMailer(cfg *config.Config) (*Mailer, error) {
	m := &Mailer{from: cfg.Mail.From, production: cfg.Production}
	if cfg.Mail.Host == "" {
		logger.Warn("[Mail] SMTP_HOST is not set: emails are not sent")
		return m, nil
	}
	port, err := strconv.Atoi(cfg.Mail.Port)
	if err != nil {
		return nil, fmt.Errorf("SMTP_PORT must be a number")
	}
	opts := []mail.Option{mail.WithPort(port), mail.WithTimeout(5 * time.Second), mail.WithTLSPolicy(mail.TLSOpportunistic)}
	if port == 465 {
		opts = append(opts, mail.WithSSL())
	}
	if cfg.Mail.User != "" {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthAutoDiscover), mail.WithUsername(cfg.Mail.User), mail.WithPassword(cfg.Mail.Password))
	}
	m.client, err = mail.NewClient(cfg.Mail.Host, opts...)
	return m, err
}

// SendCode повертає true, якщо лист прийнято SMTP-сервером. Поза production код дублюється
// в консоль, тож невдала відправка не блокує локальне тестування.
func (m *Mailer) SendCode(ctx context.Context, purpose, to, code string, ttl time.Duration) bool {
	if !m.production {
		fmt.Printf("\n[DEV] ===== %s code for %s: %s =====\n\n", strings.ToUpper(purpose[:1])+purpose[1:], to, code)
	}
	if m.client == nil {
		return false
	}
	msg := mail.NewMsg()
	if msg.From(m.from) != nil || msg.To(to) != nil {
		logger.Error("[Mail] Failed to send %s code: invalid MAIL_FROM or recipient", purpose)
		return false
	}
	msg.Subject("Your Termigram " + purpose + " code")
	msg.SetBodyString(mail.TypeTextPlain, fmt.Sprintf("Your Termigram %s code is %s\n\n"+
		"It expires in %d minutes. If you did not request it, ignore this email.", purpose, code, int(ttl.Minutes())))
	ctx, cancel := context.WithTimeout(ctx, mailTimeout)
	defer cancel()
	if err := m.client.DialAndSendWithContext(ctx, msg); err != nil {
		// Без тексту помилки: він може містити адресу отримувача
		logger.Error("[Mail] Failed to send %s code: %T", purpose, err)
		return false
	}
	return true
}

// CodeIsLogged — чи можна продовжити реєстрацію без листа (код видно в консолі сервера).
func (m *Mailer) CodeIsLogged() bool { return !m.production }
