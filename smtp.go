package mailkit

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/mail"
)

const (
	DefaultMailHost        = "127.0.0.1"
	DefaultMailPortTLS     = 465
	DefaultMailPortStartTL = 587
	DefaultMailPortNone    = 25
	DefaultMailEncryption  = "starttls"
	DefaultSMTPTimeout     = 15 * time.Second
	MinSMTPTimeout         = 1 * time.Second
	MaxSMTPTimeout         = 120 * time.Second
	DefaultSMTPMailerName  = "smtp"
)

// SMTPEncryption selects the transport security mode for SMTPMailer.
type SMTPEncryption string

const (
	// EncryptionTLS uses implicit TLS/SMTPS (typically port 465).
	EncryptionTLS SMTPEncryption = "tls"
	// EncryptionSTARTTLS upgrades a plaintext connection via STARTTLS (typically port 587).
	EncryptionSTARTTLS SMTPEncryption = "starttls"
	// EncryptionNone uses plaintext SMTP (e.g., local Mailpit/MailHog on port 1025 or 25).
	EncryptionNone SMTPEncryption = "none"
)

// DefaultPort returns the conventional port for e.
func (e SMTPEncryption) DefaultPort() int {
	switch e {
	case EncryptionTLS:
		return DefaultMailPortTLS
	case EncryptionSTARTTLS:
		return DefaultMailPortStartTL
	case EncryptionNone:
		return DefaultMailPortNone
	default:
		return DefaultMailPortStartTL
	}
}

// ParseSMTPEncryption parses a case-insensitive encryption mode string.
// Accepts "tls"/"ssl"/"smtps", "starttls", and ""/"none"/"plain".
func ParseSMTPEncryption(raw string) (SMTPEncryption, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "tls", "ssl", "smtps":
		return EncryptionTLS, nil
	case "starttls":
		return EncryptionSTARTTLS, nil
	case "", "none", "plain":
		return EncryptionNone, nil
	default:
		return "", fmt.Errorf("%w: %q (expected tls, starttls, or none)", ErrInvalidEncryption, strings.TrimSpace(raw))
	}
}

// SMTPConfig configures SMTPMailer.
type SMTPConfig struct {
	Host       string
	Port       int
	Username   string
	Password   string
	Encryption string
	Timeout    time.Duration
	LocalName  string
	// TLSConfig optionally overrides the TLS configuration (e.g., for testing).
	TLSConfig *tls.Config
}

// ValidatedSMTPConfig holds normalized and verified SMTP parameters.
type ValidatedSMTPConfig struct {
	Host       string
	Port       int
	Encryption SMTPEncryption
	Username   string
	Password   string
	Timeout    time.Duration
	LocalName  string
	TLSConfig  *tls.Config
}

// HasCredentials reports whether a username or password is configured.
func (c ValidatedSMTPConfig) HasCredentials() bool {
	return c.Username != "" || c.Password != ""
}

// String returns a safe debug summary with Password redacted.
func (c SMTPConfig) String() string {
	pw := ""
	if c.Password != "" {
		pw = "[REDACTED]"
	}
	return fmt.Sprintf("SMTPConfig{Host:%q, Port:%d, Username:%q, Password:%q, Encryption:%q, Timeout:%s}",
		c.Host, c.Port, c.Username, pw, c.Encryption, c.Timeout)
}

// GoString implements fmt.GoStringer with Password redacted.
func (c SMTPConfig) GoString() string { return c.String() }

// LogValue implements slog.LogValuer with Password redacted.
func (c SMTPConfig) LogValue() slog.Value {
	pw := ""
	if c.Password != "" {
		pw = "[REDACTED]"
	}
	return slog.GroupValue(
		slog.String("host", c.Host),
		slog.Int("port", c.Port),
		slog.String("username", c.Username),
		slog.String("password", pw),
		slog.String("encryption", c.Encryption),
		slog.Duration("timeout", c.Timeout),
	)
}

// String returns a safe debug summary with Password redacted.
func (c ValidatedSMTPConfig) String() string {
	pw := ""
	if c.Password != "" {
		pw = "[REDACTED]"
	}
	return fmt.Sprintf("ValidatedSMTPConfig{Host:%q, Port:%d, Encryption:%q, Username:%q, Password:%q, Timeout:%s}",
		c.Host, c.Port, c.Encryption, c.Username, pw, c.Timeout)
}

// GoString implements fmt.GoStringer with Password redacted.
func (c ValidatedSMTPConfig) GoString() string { return c.String() }

// Validate checks SMTPConfig and returns a ValidatedSMTPConfig.
func (c SMTPConfig) Validate() (ValidatedSMTPConfig, error) {
	host := strings.TrimSpace(c.Host)
	if host == "" {
		return ValidatedSMTPConfig{}, fmt.Errorf("%w: MAIL_HOST must not be empty", ErrInvalidConfig)
	}
	if len(host) > 255 ||
		strings.Contains(host, "://") ||
		strings.ContainsAny(host, "/?#@") ||
		strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return ValidatedSMTPConfig{}, fmt.Errorf("%w: MAIL_HOST %q is not a valid hostname or IP address", ErrInvalidConfig, host)
	}

	encRaw := strings.TrimSpace(c.Encryption)
	if encRaw == "" {
		encRaw = DefaultMailEncryption
	}
	enc, err := ParseSMTPEncryption(encRaw)
	if err != nil {
		return ValidatedSMTPConfig{}, err
	}

	port := c.Port
	if port == 0 {
		port = enc.DefaultPort()
	}
	if port < 1 || port > 65535 {
		return ValidatedSMTPConfig{}, fmt.Errorf("%w: MAIL_PORT must be between 1 and 65535", ErrInvalidConfig)
	}

	if hasControlChars(c.Username) {
		return ValidatedSMTPConfig{}, fmt.Errorf("%w: MAIL_USERNAME must not contain control characters", ErrInvalidConfig)
	}
	if hasControlChars(c.Password) {
		return ValidatedSMTPConfig{}, fmt.Errorf("%w: MAIL_PASSWORD must not contain control characters", ErrInvalidConfig)
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultSMTPTimeout
	} else if timeout < MinSMTPTimeout {
		timeout = MinSMTPTimeout
	} else if timeout > MaxSMTPTimeout {
		timeout = MaxSMTPTimeout
	}

	return ValidatedSMTPConfig{
		Host:       host,
		Port:       port,
		Encryption: enc,
		Username:   c.Username,
		Password:   c.Password,
		Timeout:    timeout,
		LocalName:  strings.TrimSpace(c.LocalName),
		TLSConfig:  c.TLSConfig,
	}, nil
}

// SMTPMailer delivers email over SMTP using Go's net/smtp with TLS, STARTTLS,
// or plaintext modes and full RFC 5322 MIME encoding.
type SMTPMailer struct {
	cfg ValidatedSMTPConfig
}

// NewSMTPMailer validates cfg and returns an SMTPMailer.
func NewSMTPMailer(cfg SMTPConfig) (*SMTPMailer, error) {
	validated, err := cfg.Validate()
	if err != nil {
		return nil, err
	}
	return &SMTPMailer{cfg: validated}, nil
}

// Host returns the configured SMTP hostname.
func (m *SMTPMailer) Host() string { return m.cfg.Host }

// Port returns the effective SMTP port.
func (m *SMTPMailer) Port() int { return m.cfg.Port }

// Encryption returns the configured SMTPEncryption mode.
func (m *SMTPMailer) Encryption() SMTPEncryption { return m.cfg.Encryption }

// Timeout returns the effective SMTP timeout.
func (m *SMTPMailer) Timeout() time.Duration { return m.cfg.Timeout }

// HasCredentials reports whether SMTP authentication is configured.
func (m *SMTPMailer) HasCredentials() bool { return m.cfg.HasCredentials() }

// String returns a redacted debug representation of SMTPMailer.
func (m *SMTPMailer) String() string {
	return fmt.Sprintf("SMTPMailer{host:%q, port:%d, encryption:%q, timeout:%s, hasCredentials:%t}",
		m.cfg.Host, m.cfg.Port, m.cfg.Encryption, m.cfg.Timeout, m.cfg.HasCredentials())
}

// Send encodes msg as MIME and delivers it to the configured SMTP server.
func (m *SMTPMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	id := strings.TrimSpace(msg.IdempotencyKey)
	if id == "" {
		id = uuid.NewString()
		msg.IdempotencyKey = id
	}

	rawMIME, err := EncodeMIME(msg)
	if err != nil {
		return SendResult{}, err
	}

	recipients := make([]string, 0, len(msg.To)+len(msg.CC)+len(msg.BCC))
	for _, r := range msg.AllRecipients() {
		recipients = append(recipients, strings.TrimSpace(r.Email))
	}

	if err := m.sendRaw(ctx, strings.TrimSpace(msg.From.Email), recipients, rawMIME); err != nil {
		return SendResult{}, err
	}

	return SendResult{
		ID:       id,
		Provider: "smtp",
		SentAt:   time.Now().UTC(),
	}, nil
}

// SendRaw delivers a pre-encoded RFC 5322 MIME payload with explicit envelope addresses.
func (m *SMTPMailer) SendRaw(ctx context.Context, from string, recipients []string, rawMIME []byte) error {
	if err := (Address{Email: from}).Validate("sender"); err != nil {
		return err
	}
	if len(recipients) == 0 {
		return fmt.Errorf("%w: email must have at least one recipient", ErrInvalidRecipient)
	}
	cleaned := make([]string, len(recipients))
	for i, r := range recipients {
		addr := Address{Email: r}
		if err := addr.Validate("recipient"); err != nil {
			return err
		}
		cleaned[i] = strings.TrimSpace(addr.Email)
	}
	return m.sendRaw(ctx, strings.TrimSpace(from), cleaned, rawMIME)
}

func (m *SMTPMailer) sendRaw(ctx context.Context, from string, recipients []string, rawMIME []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	addr := net.JoinHostPort(m.cfg.Host, strconv.Itoa(m.cfg.Port))
	dialer := &net.Dialer{Timeout: m.cfg.Timeout}

	tlsCfg := m.tlsConfig()

	var conn net.Conn
	var err error
	switch m.cfg.Encryption {
	case EncryptionTLS:
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	default:
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp dial %s: %w", addr, err))
	}

	deadline := time.Now().Add(m.cfg.Timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer func() {
		stopCancel()
		_ = conn.Close()
	}()

	client, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp client init: %w", err))
	}
	defer func() { _ = client.Close() }()

	if m.cfg.LocalName != "" {
		if err := client.Hello(m.cfg.LocalName); err != nil {
			return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp hello: %w", err))
		}
	}

	if m.cfg.Encryption == EncryptionSTARTTLS {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return normalizeSMTPErr(ctx, errors.New("mailkit: smtp server does not advertise STARTTLS"))
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp starttls: %w", err))
		}
	}

	if m.cfg.HasCredentials() {
		auth := smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)
		if m.cfg.Encryption == EncryptionNone {
			auth = unencryptedPlainAuth{
				username: m.cfg.Username,
				password: m.cfg.Password,
			}
		}
		if err := client.Auth(auth); err != nil {
			return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp auth: %w", err))
		}
	}

	if err := client.Mail(from); err != nil {
		return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp MAIL FROM: %w", err))
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp RCPT TO %s: %w", rcpt, err))
		}
	}

	wc, err := client.Data()
	if err != nil {
		return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp DATA: %w", err))
	}
	if _, err := wc.Write(rawMIME); err != nil {
		_ = wc.Close()
		return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp write body: %w", err))
	}
	if err := wc.Close(); err != nil {
		var protoErr *textproto.Error
		if errors.As(err, &protoErr) {
			return normalizeSMTPErr(ctx, fmt.Errorf("mailkit: smtp finish DATA: %w", err))
		}
		return normalizeSMTPErr(ctx, fmt.Errorf("%w: mailkit: smtp finish DATA: %w", ErrDeliveryUnknown, err))
	}

	// DATA was already accepted by the server (250 OK); treat QUIT as best-effort
	// teardown so connection-close or post-acceptance errors never trigger duplicate failover sends.
	_ = client.Quit()
	return nil
}

func normalizeSMTPErr(ctx context.Context, opErr error) error {
	if opErr == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(opErr, ctxErr) {
		return errors.Join(ctxErr, opErr)
	}
	return opErr
}

func (m *SMTPMailer) tlsConfig() *tls.Config {
	if m.cfg.TLSConfig != nil {
		cloned := m.cfg.TLSConfig.Clone()
		if cloned.ServerName == "" {
			cloned.ServerName = m.cfg.Host
		}
		return cloned
	}
	return &tls.Config{
		ServerName: m.cfg.Host,
		MinVersion: tls.VersionTLS12,
	}
}

// unencryptedPlainAuth is used only when EncryptionNone was explicitly requested
// with credentials (for example, an authenticated local relay).
type unencryptedPlainAuth struct {
	username, password string
}

func (a unencryptedPlainAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (a unencryptedPlainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("mailkit: unexpected SMTP server challenge")
	}
	return nil, nil
}

// SMTPTransport adapts SMTPMailer to go.laravel.com/mail.Transport, using
// email.MIME(ctx) so Laravel inline images, attachments, and headers are preserved.
type SMTPTransport struct {
	mailer *SMTPMailer
}

// NewSMTPTransport constructs a go.laravel.com/mail.Transport backed by mailer.
func NewSMTPTransport(mailer *SMTPMailer) *SMTPTransport {
	return &SMTPTransport{mailer: mailer}
}

// Mailer returns the underlying *SMTPMailer.
func (t *SMTPTransport) Mailer() *SMTPMailer { return t.mailer }

// Send renders email as RFC 5322 MIME and delivers it over SMTP.
func (t *SMTPTransport) Send(ctx context.Context, email *mail.Email) error {
	if t == nil || t.mailer == nil {
		return errors.New("mailkit: SMTPTransport has nil SMTPMailer")
	}
	if email == nil {
		return fmt.Errorf("%w: nil email", ErrInvalidMessage)
	}
	rawMIME, err := email.MIME(ctx)
	if err != nil {
		return fmt.Errorf("mailkit: encode MIME: %w", err)
	}
	recipients := make([]string, 0, len(email.To)+len(email.CC)+len(email.BCC))
	for _, a := range email.To {
		recipients = append(recipients, a.Email)
	}
	for _, a := range email.CC {
		recipients = append(recipients, a.Email)
	}
	for _, a := range email.BCC {
		recipients = append(recipients, a.Email)
	}
	return t.mailer.SendRaw(ctx, email.From.Email, recipients, rawMIME)
}

var (
	_ Mailer         = (*SMTPMailer)(nil)
	_ mail.Transport = (*SMTPTransport)(nil)
)
