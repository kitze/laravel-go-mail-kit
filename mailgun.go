package mailkit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.laravel.com/mail"
)

const (
	DefaultMailgunUSURL      = "https://api.mailgun.net"
	DefaultMailgunEUURL      = "https://api.eu.mailgun.net"
	DefaultMailgunTimeout    = 15 * time.Second
	MinMailgunTimeout        = 1 * time.Second
	MaxMailgunTimeout        = 120 * time.Second
	DefaultMailgunMailerName = "mailgun"
)

// MailgunRegion selects the default Mailgun API endpoint when BaseURL is empty.
type MailgunRegion string

const (
	// MailgunRegionUS routes to https://api.mailgun.net.
	MailgunRegionUS MailgunRegion = "us"
	// MailgunRegionEU routes to https://api.eu.mailgun.net.
	MailgunRegionEU MailgunRegion = "eu"
)

// ErrMailgun is returned (wrapped by *MailgunError) when Mailgun's HTTP API rejects a request.
var ErrMailgun = errors.New("mailkit: mailgun API error")

// MailgunError represents a non-2xx HTTP response from the Mailgun v3 API.
type MailgunError struct {
	HTTPStatus int
	Message    string
	Body       string
}

// Error implements the error interface.
func (e *MailgunError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("mailkit: mailgun API error (%d): %s", e.HTTPStatus, e.Message)
	}
	return fmt.Sprintf("mailkit: mailgun API error (%d): %s", e.HTTPStatus, e.Body)
}

// Unwrap returns ErrMailgun so errors.Is(err, ErrMailgun) succeeds.
func (e *MailgunError) Unwrap() error { return ErrMailgun }

// Permanent reports whether retrying this rejection cannot succeed (4xx except 408/409/429).
func (e *MailgunError) Permanent() bool {
	if e == nil {
		return false
	}
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500 &&
		e.HTTPStatus != http.StatusRequestTimeout &&
		e.HTTPStatus != http.StatusConflict &&
		e.HTTPStatus != http.StatusTooManyRequests
}

// MailgunConfig configures MailgunMailer.
type MailgunConfig struct {
	// APIKey is the Mailgun private API key sent as HTTP Basic auth ("api:<key>").
	// Always redacted in String, GoString, and LogValue.
	APIKey string
	// Domain is the verified Mailgun sending domain (for example, "mg.example.com").
	Domain string
	// Region selects US ("us", default) or EU ("eu") when BaseURL is empty.
	Region MailgunRegion
	// BaseURL optionally overrides the Mailgun API base URL or hostname
	// (for example, "https://api.eu.mailgun.net" or "api.eu.mailgun.net").
	BaseURL string
	// AllowInsecureBaseURL allows plain http:// ONLY for loopback hosts
	// (localhost, 127.0.0.1, ::1) during local development or testing.
	AllowInsecureBaseURL bool
	// Timeout is the HTTP request timeout clamped to 1s..=120s (default 15s).
	Timeout time.Duration
	// FromAddress is an optional default sender address (bare email or "Name <email>").
	FromAddress string
	// FromName is an optional default sender display name used when FromAddress
	// does not already include a display name.
	FromName string
	// HTTPClient optionally overrides the HTTP client used for requests.
	HTTPClient *http.Client
}

// ValidatedMailgunConfig holds normalized and validated Mailgun parameters.
type ValidatedMailgunConfig struct {
	APIKey      string
	Domain      string
	BaseURL     string
	Timeout     time.Duration
	DefaultFrom Address
	HTTPClient  *http.Client
}

// String returns a safe debug summary with APIKey and URL credentials redacted.
func (c MailgunConfig) String() string {
	key := ""
	if strings.TrimSpace(c.APIKey) != "" {
		key = "[REDACTED]"
	}
	return fmt.Sprintf("MailgunConfig{APIKey:%q, Domain:%q, Region:%q, BaseURL:%q, AllowInsecureBaseURL:%t, Timeout:%s, FromAddress:%q, FromName:%q}",
		key, c.Domain, c.Region, sanitizeURLForDebug(c.BaseURL), c.AllowInsecureBaseURL, c.Timeout, c.FromAddress, c.FromName)
}

// GoString implements fmt.GoStringer with secrets redacted.
func (c MailgunConfig) GoString() string { return c.String() }

// LogValue implements slog.LogValuer with secrets redacted.
func (c MailgunConfig) LogValue() slog.Value {
	key := ""
	if strings.TrimSpace(c.APIKey) != "" {
		key = "[REDACTED]"
	}
	return slog.GroupValue(
		slog.String("api_key", key),
		slog.String("domain", c.Domain),
		slog.String("region", string(c.Region)),
		slog.String("base_url", sanitizeURLForDebug(c.BaseURL)),
		slog.Bool("allow_insecure_base_url", c.AllowInsecureBaseURL),
		slog.Duration("timeout", c.Timeout),
		slog.String("from_address", c.FromAddress),
		slog.String("from_name", c.FromName),
	)
}

// Validate checks MailgunConfig and returns a normalized ValidatedMailgunConfig.
func (c MailgunConfig) Validate() (ValidatedMailgunConfig, error) {
	apiKey := strings.TrimSpace(c.APIKey)
	if apiKey == "" {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun APIKey must not be empty", ErrInvalidConfig)
	}
	if hasControlChars(apiKey) {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun APIKey must not contain control characters", ErrInvalidConfig)
	}

	domain := strings.TrimSpace(c.Domain)
	if domain == "" {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun Domain must not be empty", ErrInvalidConfig)
	}
	if len(domain) > 255 ||
		strings.Contains(domain, "://") ||
		strings.ContainsAny(domain, `/\?#@`) ||
		strings.ContainsFunc(domain, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun Domain %q is not a valid domain", ErrInvalidConfig, domain)
	}

	rawURL := strings.TrimSpace(c.BaseURL)
	if rawURL == "" {
		switch strings.ToLower(strings.TrimSpace(string(c.Region))) {
		case "", string(MailgunRegionUS):
			rawURL = DefaultMailgunUSURL
		case string(MailgunRegionEU):
			rawURL = DefaultMailgunEUURL
		default:
			return ValidatedMailgunConfig{}, fmt.Errorf("%w: unsupported Mailgun region %q (expected us or eu)", ErrInvalidConfig, c.Region)
		}
	} else if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}

	if strings.ContainsFunc(rawURL, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL must not contain control characters or whitespace", ErrInvalidConfig)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: invalid Mailgun BaseURL: %v", ErrInvalidConfig, err)
	}
	if parsed.User != nil {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL must not contain embedded credentials", ErrInvalidConfig)
	}
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL must not contain query or fragment", ErrInvalidConfig)
	}
	host := parsed.Hostname()
	if host == "" {
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL must include a host", ErrInvalidConfig)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !c.AllowInsecureBaseURL || !isLoopbackHost(host) {
			return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL must use https:// (plain http:// is only allowed for loopback hosts when AllowInsecureBaseURL=true)", ErrInvalidConfig)
		}
	default:
		return ValidatedMailgunConfig{}, fmt.Errorf("%w: Mailgun BaseURL scheme %q is not allowed; expected https", ErrInvalidConfig, parsed.Scheme)
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultMailgunTimeout
	} else if timeout < MinMailgunTimeout {
		timeout = MinMailgunTimeout
	} else if timeout > MaxMailgunTimeout {
		timeout = MaxMailgunTimeout
	}

	defaultFrom := NormalizeFrom(c.FromAddress, c.FromName)
	if !defaultFrom.IsZero() {
		if err := defaultFrom.Validate("sender"); err != nil {
			return ValidatedMailgunConfig{}, err
		}
	}

	var hc *http.Client
	if c.HTTPClient == nil {
		hc = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		copied := *c.HTTPClient
		if copied.CheckRedirect == nil {
			copied.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
		hc = &copied
	}

	return ValidatedMailgunConfig{
		APIKey:      apiKey,
		Domain:      domain,
		BaseURL:     strings.TrimRight(parsed.String(), "/"),
		Timeout:     timeout,
		DefaultFrom: defaultFrom,
		HTTPClient:  hc,
	}, nil
}

// MailgunMailer delivers email via Mailgun's v3 multipart REST API
// (`POST /v3/{domain}/messages`), supporting US/EU endpoints, CC/BCC,
// Reply-To, custom headers (`h:*`), custom variables (`v:*`), and inline or
// regular binary attachments.
type MailgunMailer struct {
	cfg ValidatedMailgunConfig
}

// NewMailgunMailer validates cfg and returns a MailgunMailer.
func NewMailgunMailer(cfg MailgunConfig) (*MailgunMailer, error) {
	validated, err := cfg.Validate()
	if err != nil {
		return nil, err
	}
	return &MailgunMailer{cfg: validated}, nil
}

// Domain returns the configured Mailgun sending domain.
func (m *MailgunMailer) Domain() string { return m.cfg.Domain }

// BaseURL returns the normalized Mailgun API base URL (without trailing slash).
func (m *MailgunMailer) BaseURL() string { return m.cfg.BaseURL }

// Timeout returns the effective HTTP request timeout.
func (m *MailgunMailer) Timeout() time.Duration { return m.cfg.Timeout }

// DefaultFrom returns the configured default sender Address (zero if unset).
func (m *MailgunMailer) DefaultFrom() Address { return m.cfg.DefaultFrom }

// Transport returns a go.laravel.com/mail.Transport backed by m.
func (m *MailgunMailer) Transport() *MailgunTransport { return NewMailgunTransport(m) }

// String returns a redacted debug representation of MailgunMailer.
func (m *MailgunMailer) String() string {
	return fmt.Sprintf("MailgunMailer{domain:%q, baseURL:%q, timeout:%s}",
		m.cfg.Domain, m.cfg.BaseURL, m.cfg.Timeout)
}

// Send encodes msg as multipart/form-data and posts it to Mailgun's v3 messages endpoint.
func (m *MailgunMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	if m == nil {
		return SendResult{}, fmt.Errorf("%w: nil MailgunMailer", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return SendResult{}, err
	}

	msg.From = ResolveFrom(msg.From, m.cfg.DefaultFrom.Email, m.cfg.DefaultFrom.Name)
	if err := ValidateMessage(msg); err != nil {
		return SendResult{}, err
	}

	for _, att := range msg.Attachments {
		if strings.TrimSpace(att.Path) != "" && len(att.Data) == 0 {
			return SendResult{}, fmt.Errorf("%w: attachment %q has path %q without inline Data; populate Data before sending via Mailgun", ErrInvalidMessage, att.Filename, att.Path)
		}
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)

	writeField := func(name, value string) error {
		return w.WriteField(name, value)
	}

	if err := writeField("from", msg.From.String()); err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun encode from: %w", err)
	}
	for _, to := range msg.To {
		if err := writeField("to", to.String()); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode to: %w", err)
		}
	}
	for _, cc := range msg.CC {
		if err := writeField("cc", cc.String()); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode cc: %w", err)
		}
	}
	for _, bcc := range msg.BCC {
		if err := writeField("bcc", bcc.String()); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode bcc: %w", err)
		}
	}
	if err := writeField("subject", msg.Subject); err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun encode subject: %w", err)
	}
	if msg.HTML != "" {
		if err := writeField("html", msg.HTML); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode html: %w", err)
		}
	}
	if msg.Text != "" {
		if err := writeField("text", msg.Text); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode text: %w", err)
		}
	}
	if len(msg.ReplyTo) > 0 {
		if err := writeField("h:Reply-To", formatAddressList(msg.ReplyTo)); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode reply-to: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(msg.Headers)) {
		if isReservedHeader(name) {
			continue
		}
		if err := writeField("h:"+name, msg.Headers[name]); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode header %q: %w", name, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(msg.Tags)) {
		k := strings.TrimSpace(key)
		if k == "" || hasControlChars(k) || hasHeaderBreak(msg.Tags[key]) {
			continue
		}
		if err := writeField("v:"+k, msg.Tags[key]); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun encode variable %q: %w", k, err)
		}
	}
	for _, att := range msg.Attachments {
		fieldName := "attachment"
		partFilename := att.Filename
		if cid := strings.TrimSpace(att.ContentID); cid != "" {
			fieldName = "inline"
			if unbracketed := strings.TrimSuffix(strings.TrimPrefix(cid, "<"), ">"); unbracketed != "" {
				partFilename = unbracketed
			}
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
			"name":     fieldName,
			"filename": partFilename,
		}))
		h.Set("Content-Type", att.EffectiveContentType())
		part, err := w.CreatePart(h)
		if err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun create attachment %q: %w", att.Filename, err)
		}
		if _, err := part.Write(att.Data); err != nil {
			return SendResult{}, fmt.Errorf("mailkit: mailgun write attachment %q: %w", att.Filename, err)
		}
	}
	if err := w.Close(); err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun finalize multipart body: %w", err)
	}

	endpoint, err := url.JoinPath(m.cfg.BaseURL, "v3", m.cfg.Domain, "messages")
	if err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun endpoint: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, &body)
	if err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun request: %w", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("api:"+m.cfg.APIKey)))

	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return SendResult{}, fmt.Errorf("mailkit: mailgun send: %w", err)
	}
	defer resp.Body.Close()

	const maxResponseBody = 4 << 20
	accepted := resp.StatusCode >= 200 && resp.StatusCode < 300
	sentAt := time.Now().UTC()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		if accepted {
			return SendResult{Provider: "mailgun", SentAt: sentAt},
				fmt.Errorf("%w: mailkit: mailgun read response (HTTP %d): %w", ErrDeliveryUnknown, resp.StatusCode, err)
		}
		return SendResult{}, fmt.Errorf("mailkit: mailgun read response: %w", err)
	}
	if len(respBody) > maxResponseBody {
		if accepted {
			return SendResult{Provider: "mailgun", SentAt: sentAt},
				fmt.Errorf("%w: mailkit: mailgun response body exceeds %d bytes (HTTP %d)", ErrDeliveryUnknown, maxResponseBody, resp.StatusCode)
		}
		return SendResult{}, fmt.Errorf("mailkit: mailgun response body exceeds %d bytes", maxResponseBody)
	}

	if !accepted {
		var errPayload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBody, &errPayload)
		return SendResult{}, &MailgunError{
			HTTPStatus: resp.StatusCode,
			Message:    strings.TrimSpace(errPayload.Message),
			Body:       truncateMailgunBody(respBody),
		}
	}

	var parsed struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	}
	if len(bytes.TrimSpace(respBody)) > 0 {
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return SendResult{Provider: "mailgun", SentAt: sentAt}, fmt.Errorf("%w: %w", ErrDeliveryUnknown, &MailgunError{
				HTTPStatus: resp.StatusCode,
				Message:    fmt.Sprintf("invalid JSON response: %v", err),
				Body:       truncateMailgunBody(respBody),
			})
		}
	}

	return SendResult{
		ID:       strings.TrimSpace(parsed.ID),
		Provider: "mailgun",
		SentAt:   sentAt,
	}, nil
}

// MailgunTransport adapts MailgunMailer to go.laravel.com/mail.Transport.
type MailgunTransport struct {
	mailer *MailgunMailer
}

// NewMailgunTransport constructs a go.laravel.com/mail.Transport backed by mailer.
func NewMailgunTransport(mailer *MailgunMailer) *MailgunTransport {
	return &MailgunTransport{mailer: mailer}
}

// Mailer returns the underlying *MailgunMailer.
func (t *MailgunTransport) Mailer() *MailgunMailer { return t.mailer }

// Send converts email to a mailkit.Message and delivers it via Mailgun's v3 REST API.
func (t *MailgunTransport) Send(ctx context.Context, email *mail.Email) error {
	if t == nil || t.mailer == nil {
		return errors.New("mailkit: MailgunTransport has nil MailgunMailer")
	}
	msg, err := MessageFromLaravel(ctx, email)
	if err != nil {
		return err
	}
	_, err = t.mailer.Send(ctx, msg)
	return err
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func truncateMailgunBody(body []byte) string {
	const limit = 240
	s := strings.TrimSpace(string(body))
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

var (
	_ Mailer         = (*MailgunMailer)(nil)
	_ mail.Transport = (*MailgunTransport)(nil)
)
