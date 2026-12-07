package mailkit

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode"

	laravel "go.laravel.com"
	"go.laravel.com/config"
)

// Config holds mailkit package configuration populated from environment
// variables or programmatic option callbacks passed to New.
type Config struct {
	Host                        string
	Port                        int
	Username                    string
	Password                    string
	Encryption                  string
	SMTPTimeout                 time.Duration
	SMTPMailerName              string
	SMTPTLSConfig               *tls.Config
	FromAddress                 string
	FromName                    string
	MailgunAPIKey               string
	MailgunDomain               string
	MailgunRegion               MailgunRegion
	MailgunBaseURL              string
	MailgunAllowInsecureBaseURL bool
	MailgunTimeout              time.Duration
	MailgunMailerName           string
	PreviewEnabled              *bool
	PreviewPath                 string
	PreviewCapacity             int
	PreviewMailerName           string
	BrandName                   string
	BrandAccentColor            string
	BrandLogoURL                string
	BrandSupportEmail           string
	BrandAppURL                 string
	BrandFooterText             string
}

// DefaultConfig returns Config populated with safe defaults.
func DefaultConfig() Config {
	return Config{
		Host:              DefaultMailHost,
		Encryption:        DefaultMailEncryption,
		SMTPTimeout:       DefaultSMTPTimeout,
		SMTPMailerName:    DefaultSMTPMailerName,
		MailgunRegion:     MailgunRegionUS,
		MailgunTimeout:    DefaultMailgunTimeout,
		MailgunMailerName: DefaultMailgunMailerName,
		PreviewPath:       DefaultPreviewPath,
		PreviewCapacity:   DefaultPreviewCapacity,
		PreviewMailerName: DefaultPreviewMailer,
		BrandAccentColor:  DefaultBrandAccentColor,
	}
}

// ConfigFromEnv populates Config from a Laravel *config.Env.
func ConfigFromEnv(env *config.Env) Config {
	cfg := DefaultConfig()
	if env == nil {
		return cfg
	}

	cfg.Host = env.String("MAIL_HOST", DefaultMailHost)
	if _, ok := env.Lookup("MAIL_PORT"); ok {
		cfg.Port = env.Int("MAIL_PORT", 0)
	}
	cfg.Username = env.String("MAIL_USERNAME", "")
	cfg.Password = env.String("MAIL_PASSWORD", "")
	cfg.Encryption = env.String("MAIL_ENCRYPTION", DefaultMailEncryption)
	cfg.SMTPTimeout = time.Duration(env.Int("MAIL_SMTP_TIMEOUT_SECS", int(DefaultSMTPTimeout/time.Second))) * time.Second
	cfg.SMTPMailerName = env.String("MAIL_SMTP_MAILER_NAME", DefaultSMTPMailerName)

	cfg.FromAddress = firstEnvString(env, "MAIL_FROM_ADDRESS", "EMAIL_FROM")
	cfg.FromName = env.String("MAIL_FROM_NAME", "")

	cfg.MailgunAPIKey = firstEnvString(env, "MAILGUN_API_KEY", "MAILGUN_SECRET")
	cfg.MailgunDomain = env.String("MAILGUN_DOMAIN", "")
	cfg.MailgunRegion = MailgunRegion(env.String("MAILGUN_REGION", string(MailgunRegionUS)))
	cfg.MailgunBaseURL = firstEnvString(env, "MAILGUN_BASE_URL", "MAILGUN_ENDPOINT", "MAILGUN_HOST")
	cfg.MailgunAllowInsecureBaseURL = env.Bool("MAILGUN_ALLOW_INSECURE_BASE_URL", false)
	cfg.MailgunTimeout = time.Duration(env.Int("MAILGUN_TIMEOUT_SECS", int(DefaultMailgunTimeout/time.Second))) * time.Second
	cfg.MailgunMailerName = env.String("MAILGUN_MAILER_NAME", DefaultMailgunMailerName)

	if _, ok := env.Lookup("MAIL_PREVIEW_ENABLED"); ok {
		v := env.Bool("MAIL_PREVIEW_ENABLED", false)
		cfg.PreviewEnabled = &v
	}
	cfg.PreviewPath = env.String("MAIL_PREVIEW_PATH", DefaultPreviewPath)
	cfg.PreviewCapacity = env.Int("MAIL_PREVIEW_CAPACITY", DefaultPreviewCapacity)
	cfg.PreviewMailerName = env.String("MAIL_PREVIEW_MAILER_NAME", DefaultPreviewMailer)

	cfg.BrandName = env.String("MAIL_BRAND_NAME", "")
	cfg.BrandAccentColor = env.String("MAIL_BRAND_ACCENT_COLOR", DefaultBrandAccentColor)
	cfg.BrandLogoURL = env.String("MAIL_BRAND_LOGO_URL", "")
	cfg.BrandSupportEmail = env.String("MAIL_BRAND_SUPPORT_EMAIL", "")
	cfg.BrandAppURL = env.String("MAIL_BRAND_APP_URL", "")
	cfg.BrandFooterText = env.String("MAIL_BRAND_FOOTER_TEXT", "")
	return cfg
}

func firstEnvString(env *config.Env, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(env.String(k, "")); v != "" {
			return v
		}
	}
	return ""
}

// String returns a safe debug summary with Password, MailgunAPIKey, and URL credentials redacted.
func (c Config) String() string {
	pw := ""
	if c.Password != "" {
		pw = "[REDACTED]"
	}
	mgKey := ""
	if strings.TrimSpace(c.MailgunAPIKey) != "" {
		mgKey = "[REDACTED]"
	}
	return fmt.Sprintf("Config{Host:%q, Port:%d, Username:%q, Password:%q, Encryption:%q, FromAddress:%q, FromName:%q, MailgunAPIKey:%q, MailgunDomain:%q, MailgunRegion:%q, MailgunBaseURL:%q, PreviewPath:%q, PreviewCapacity:%d, BrandLogoURL:%q, BrandAppURL:%q}",
		c.Host, c.Port, c.Username, pw, c.Encryption, c.FromAddress, c.FromName, mgKey, c.MailgunDomain, c.MailgunRegion,
		sanitizeURLForDebug(c.MailgunBaseURL), c.PreviewPath, c.PreviewCapacity,
		sanitizeURLForDebug(c.BrandLogoURL), sanitizeURLForDebug(c.BrandAppURL))
}

// GoString implements fmt.GoStringer with secrets redacted.
func (c Config) GoString() string { return c.String() }

// LogValue implements slog.LogValuer with secrets redacted.
func (c Config) LogValue() slog.Value {
	pw := ""
	if c.Password != "" {
		pw = "[REDACTED]"
	}
	mgKey := ""
	if strings.TrimSpace(c.MailgunAPIKey) != "" {
		mgKey = "[REDACTED]"
	}
	return slog.GroupValue(
		slog.String("host", c.Host),
		slog.Int("port", c.Port),
		slog.String("username", c.Username),
		slog.String("password", pw),
		slog.String("encryption", c.Encryption),
		slog.String("from_address", c.FromAddress),
		slog.String("from_name", c.FromName),
		slog.String("mailgun_api_key", mgKey),
		slog.String("mailgun_domain", c.MailgunDomain),
		slog.String("mailgun_region", string(c.MailgunRegion)),
		slog.String("mailgun_base_url", sanitizeURLForDebug(c.MailgunBaseURL)),
		slog.String("preview_path", c.PreviewPath),
		slog.Int("preview_capacity", c.PreviewCapacity),
	)
}

// DefaultFrom resolves FromAddress and FromName using NormalizeFrom.
func (c Config) DefaultFrom() Address {
	return NormalizeFrom(c.FromAddress, c.FromName)
}

// MailgunConfig extracts a MailgunConfig from c.
func (c Config) MailgunConfig() MailgunConfig {
	return MailgunConfig{
		APIKey:               c.MailgunAPIKey,
		Domain:               c.MailgunDomain,
		Region:               c.MailgunRegion,
		BaseURL:              c.MailgunBaseURL,
		AllowInsecureBaseURL: c.MailgunAllowInsecureBaseURL,
		Timeout:              c.MailgunTimeout,
		FromAddress:          c.FromAddress,
		FromName:             c.FromName,
	}
}

// NormalizedMailgunMailerName returns the sanitized Mailgun mailer name.
func (c Config) NormalizedMailgunMailerName() string {
	return normalizeMailerName(c.MailgunMailerName, DefaultMailgunMailerName)
}

// SMTPConfig extracts an SMTPConfig from c.
func (c Config) SMTPConfig() SMTPConfig {
	return SMTPConfig{
		Host:       c.Host,
		Port:       c.Port,
		Username:   c.Username,
		Password:   c.Password,
		Encryption: c.Encryption,
		Timeout:    c.SMTPTimeout,
		TLSConfig:  c.SMTPTLSConfig,
	}
}

// EffectivePreviewCapacity clamps PreviewCapacity to 1..=1000.
func (c Config) EffectivePreviewCapacity() int {
	if c.PreviewCapacity <= 0 {
		return DefaultPreviewCapacity
	}
	if c.PreviewCapacity < MinPreviewCapacity {
		return MinPreviewCapacity
	}
	if c.PreviewCapacity > MaxPreviewCapacity {
		return MaxPreviewCapacity
	}
	return c.PreviewCapacity
}

// NormalizedSMTPMailerName returns the sanitized SMTP mailer name.
func (c Config) NormalizedSMTPMailerName() string {
	return normalizeMailerName(c.SMTPMailerName, DefaultSMTPMailerName)
}

// NormalizedPreviewMailerName returns the sanitized preview mailer name.
func (c Config) NormalizedPreviewMailerName() string {
	return normalizeMailerName(c.PreviewMailerName, DefaultPreviewMailer)
}

// NormalizedPreviewPath validates and normalizes PreviewPath as a clean
// root-relative prefix (for example, "/_mail").
func (c Config) NormalizedPreviewPath() (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(c.PreviewPath), "/")
	if !strings.HasPrefix(trimmed, "/") ||
		len(trimmed) < 2 ||
		strings.Contains(trimmed, "//") ||
		strings.Contains(trimmed, "..") ||
		strings.ContainsAny(trimmed, "?#") ||
		strings.ContainsFunc(trimmed, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return "", fmt.Errorf("%w: invalid MAIL_PREVIEW_PATH %q; must be a clean root-relative prefix like '/_mail'", ErrInvalidConfig, trimmed)
	}
	return trimmed, nil
}

func normalizeMailerName(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 64 {
		return fallback
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return fallback
		}
	}
	return trimmed
}

func sanitizeURLForDebug(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "[INVALID_URL]"
	}
	if parsed.User != nil {
		parsed.User = url.User("[REDACTED]")
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery = "[REDACTED]"
	}
	parsed.Fragment = ""
	return parsed.String()
}

// Package installs mailkit's SMTP mailer, preview MemoryInbox mailer,
// non-production /_mail preview routes, and Brand/Templates services into a
// Laravel application.
type Package struct {
	configure []func(*Config)
	cfg       Config
	smtp      *SMTPMailer
	mailgun   *MailgunMailer
	inbox     *MemoryInbox
	brand     Brand
	templates *Templates
}

// New returns a mailkit Package ready for laravel.Options.Packages.
// Optional configure functions override settings read from app.Env().
func New(configure ...func(*Config)) *Package {
	return &Package{configure: configure}
}

// Register implements laravel.Package.
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := ConfigFromEnv(app.Env())
	for _, fn := range p.configure {
		if fn != nil {
			fn(&cfg)
		}
	}

	if _, err := cfg.NormalizedPreviewPath(); err != nil {
		return err
	}

	smtpMailer, err := NewSMTPMailer(cfg.SMTPConfig())
	if err != nil {
		return err
	}

	var mgMailer *MailgunMailer
	if strings.TrimSpace(cfg.MailgunAPIKey) != "" || strings.TrimSpace(cfg.MailgunDomain) != "" {
		mgMailer, err = NewMailgunMailer(cfg.MailgunConfig())
		if err != nil {
			return err
		}
	}

	brand := BrandFromConfig(cfg, app.Config())
	if _, err := brand.Validate(); err != nil {
		return err
	}

	inbox := NewMemoryInbox(cfg.EffectivePreviewCapacity())

	p.cfg = cfg
	p.smtp = smtpMailer
	p.mailgun = mgMailer
	p.inbox = inbox
	p.brand = brand
	p.templates = NewTemplates(brand)

	app.Services(p)
	app.Mailer(cfg.NormalizedSMTPMailerName(), NewSMTPTransport(smtpMailer))
	app.Mailer(cfg.NormalizedPreviewMailerName(), NewPreviewTransport(inbox))
	if mgMailer != nil {
		app.Mailer(cfg.NormalizedMailgunMailerName(), NewMailgunTransport(mgMailer))
	}

	if IsPreviewAllowed(cfg, app.Config().App.Env) {
		app.Bare(p.mountPreviewRoutes)
	}

	return nil
}

// From returns the *Package installed on ctx's Laravel application.
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// Config returns the active mailkit Config.
func (p *Package) Config() Config { return p.cfg }

// SMTP returns the configured *SMTPMailer.
func (p *Package) SMTP() *SMTPMailer { return p.smtp }

// Mailgun returns the configured *MailgunMailer, or nil when Mailgun is not configured.
func (p *Package) Mailgun() *MailgunMailer { return p.mailgun }

// Inbox returns the in-memory preview *MemoryInbox.
func (p *Package) Inbox() *MemoryInbox { return p.inbox }

// Brand returns the resolved Brand.
func (p *Package) Brand() Brand { return p.brand }

// Templates returns the configured *Templates renderer.
func (p *Package) Templates() *Templates { return p.templates }

var _ laravel.Package = (*Package)(nil)
