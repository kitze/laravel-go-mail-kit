package mailkit_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/mail"

	mailkit "github.com/kitze/laravel-go-mail-kit"
)

func TestFromNormalizationHelpers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		address     string
		displayName string
		wantEmail   string
		wantName    string
		wantFormat  string
	}{
		{
			name:        "bare email and display name",
			address:     "hello@example.com",
			displayName: "Kitze Labs",
			wantEmail:   "hello@example.com",
			wantName:    "Kitze Labs",
			wantFormat:  `"Kitze Labs" <hello@example.com>`,
		},
		{
			name:        "embedded display name beats fallback name",
			address:     "Sizzy Support <support@sizzy.co>",
			displayName: "Generic App",
			wantEmail:   "support@sizzy.co",
			wantName:    "Sizzy Support",
			wantFormat:  `"Sizzy Support" <support@sizzy.co>`,
		},
		{
			name:        "quoted embedded display name",
			address:     ` "Kaching" <hello@kaching.app> `,
			displayName: "",
			wantEmail:   "hello@kaching.app",
			wantName:    "Kaching",
			wantFormat:  `"Kaching" <hello@kaching.app>`,
		},
		{
			name:        "quoted fallback display name",
			address:     "noreply@example.com",
			displayName: ` "ReleaseFlow" `,
			wantEmail:   "noreply@example.com",
			wantName:    "ReleaseFlow",
			wantFormat:  `"ReleaseFlow" <noreply@example.com>`,
		},
		{
			name:        "bare email without name",
			address:     "  bare@example.com  ",
			displayName: "   ",
			wantEmail:   "bare@example.com",
			wantName:    "",
			wantFormat:  "bare@example.com",
		},
		{
			name:        "empty address ignores name",
			address:     "   ",
			displayName: "Ignored",
			wantEmail:   "",
			wantName:    "",
			wantFormat:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mailkit.NormalizeFrom(tc.address, tc.displayName)
			if got.Email != tc.wantEmail || got.Name != tc.wantName {
				t.Fatalf("NormalizeFrom(%q, %q) = %+v, want {Name:%q Email:%q}",
					tc.address, tc.displayName, got, tc.wantName, tc.wantEmail)
			}
			formatted := mailkit.FormatFrom(tc.address, tc.displayName)
			if formatted != tc.wantFormat {
				t.Fatalf("FormatFrom(%q, %q) = %q, want %q",
					tc.address, tc.displayName, formatted, tc.wantFormat)
			}
		})
	}

	// ResolveFrom normalizes embedded display names in explicit Address and falls back when empty.
	resolvedExplicit := mailkit.ResolveFrom(mailkit.Addr("Brand <hi@brand.dev>"), "fallback@brand.dev", "Fallback")
	if resolvedExplicit.Email != "hi@brand.dev" || resolvedExplicit.Name != "Brand" {
		t.Fatalf("ResolveFrom explicit embedded = %+v", resolvedExplicit)
	}
	resolvedFallback := mailkit.ResolveFrom(mailkit.Address{}, "fallback@brand.dev", "Fallback")
	if resolvedFallback.Email != "fallback@brand.dev" || resolvedFallback.Name != "Fallback" {
		t.Fatalf("ResolveFrom fallback = %+v", resolvedFallback)
	}
}

func TestMailgunConfigValidationAndRedaction(t *testing.T) {
	t.Parallel()

	// US default and secret redaction.
	usCfg := mailkit.MailgunConfig{
		APIKey: "key-super-secret-mailgun-123",
		Domain: "mg.example.com",
	}
	for _, s := range []string{usCfg.String(), usCfg.GoString()} {
		if strings.Contains(s, "key-super-secret-mailgun-123") || !strings.Contains(s, "[REDACTED]") {
			t.Fatalf("APIKey leaked in %q", s)
		}
	}
	logVal := usCfg.LogValue().String()
	if strings.Contains(logVal, "key-super-secret-mailgun-123") || !strings.Contains(logVal, "[REDACTED]") {
		t.Fatalf("APIKey leaked in LogValue: %q", logVal)
	}
	validatedUS, err := usCfg.Validate()
	if err != nil {
		t.Fatalf("validate US: %v", err)
	}
	if validatedUS.BaseURL != mailkit.DefaultMailgunUSURL {
		t.Fatalf("US BaseURL = %q, want %q", validatedUS.BaseURL, mailkit.DefaultMailgunUSURL)
	}

	// EU region selection.
	euCfg := usCfg
	euCfg.Region = mailkit.MailgunRegionEU
	validatedEU, err := euCfg.Validate()
	if err != nil {
		t.Fatalf("validate EU: %v", err)
	}
	if validatedEU.BaseURL != mailkit.DefaultMailgunEUURL {
		t.Fatalf("EU BaseURL = %q, want %q", validatedEU.BaseURL, mailkit.DefaultMailgunEUURL)
	}

	// Bare hostname automatically gets https://.
	hostCfg := usCfg
	hostCfg.BaseURL = "api.eu.mailgun.net/"
	validatedHost, err := hostCfg.Validate()
	if err != nil || validatedHost.BaseURL != "https://api.eu.mailgun.net" {
		t.Fatalf("bare host validate = (%q, %v)", validatedHost.BaseURL, err)
	}

	// Non-loopback http:// rejected.
	badHTTP := usCfg
	badHTTP.BaseURL = "http://api.mailgun.net"
	badHTTP.AllowInsecureBaseURL = true
	if _, err := badHTTP.Validate(); !errors.Is(err, mailkit.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for non-loopback http, got %v", err)
	}

	// Loopback http:// requires explicit AllowInsecureBaseURL=true.
	loopback := usCfg
	loopback.BaseURL = "http://127.0.0.1:9999"
	if _, err := loopback.Validate(); !errors.Is(err, mailkit.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig without AllowInsecureBaseURL, got %v", err)
	}
	loopback.AllowInsecureBaseURL = true
	if _, err := loopback.Validate(); err != nil {
		t.Fatalf("expected loopback http allowed, got %v", err)
	}

	// Missing APIKey, missing Domain, unsupported region, embedded creds rejected.
	for _, bad := range []mailkit.MailgunConfig{
		{Domain: "mg.example.com"},
		{APIKey: "key-1"},
		{APIKey: "key-1", Domain: "mg.example.com", Region: "ap"},
		{APIKey: "key-1", Domain: "mg.example.com", BaseURL: "https://user:pass@api.mailgun.net"},
		{APIKey: "key-1", Domain: "mg.example.com/evil"},
	} {
		if _, err := bad.Validate(); !errors.Is(err, mailkit.ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for %+v, got %v", bad, err)
		}
	}
}

func TestMailgunMailerMultipartAttachmentsErrorsAndLaravelIntegration(t *testing.T) {
	t.Parallel()

	type capturedPart struct {
		fieldName   string
		filename    string
		contentType string
		data        []byte
	}
	var mu sync.Mutex
	var lastPath, lastAuth string
	var lastFields map[string][]string
	var lastParts []capturedPart
	var redirectHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/v3/redirect.example.com/messages" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/v3/fail422.example.com/messages" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid recipient"})
			return
		}
		if r.URL.Path == "/v3/fail429.example.com/messages" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Rate limited"})
			return
		}

		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"expected multipart/form-data"}`))
			return
		}

		mr := multipart.NewReader(r.Body, params["boundary"])
		fields := map[string][]string{}
		var parts []capturedPart
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(part)
			if part.FileName() != "" {
				parts = append(parts, capturedPart{
					fieldName:   part.FormName(),
					filename:    part.FileName(),
					contentType: part.Header.Get("Content-Type"),
					data:        raw,
				})
			} else {
				fields[part.FormName()] = append(fields[part.FormName()], string(raw))
			}
		}

		mu.Lock()
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastFields = fields
		lastParts = parts
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "<20261207.abc123@mg.example.com>",
			"message": "Queued. Thank you.",
		})
	}))
	t.Cleanup(srv.Close)

	callerHC := &http.Client{}
	mg, err := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
		APIKey:               "key-mg-secret",
		Domain:               "mg.example.com",
		BaseURL:              srv.URL,
		AllowInsecureBaseURL: true,
		FromAddress:          "Sizzy <contact@mg.example.com>",
		HTTPClient:           callerHC,
	})
	if err != nil {
		t.Fatalf("NewMailgunMailer: %v", err)
	}
	if callerHC.CheckRedirect != nil {
		t.Fatal("NewMailgunMailer must not mutate caller http.Client")
	}

	// 1. Full multipart payload with default From, To, CC, BCC, Reply-To, custom headers, variables, regular & inline attachments.
	res, err := mg.Send(context.Background(), mailkit.Message{
		To:      []mailkit.Address{mailkit.Addr("alice@example.com", "Alice"), mailkit.Addr("bob@example.com")},
		CC:      []mailkit.Address{mailkit.Addr("cc@example.com")},
		BCC:     []mailkit.Address{mailkit.Addr("bcc@example.com")},
		ReplyTo: []mailkit.Address{mailkit.Addr("reply@example.com")},
		Subject: "Hello Mailgun",
		HTML:    `<p>Hello <img src="cid:logo.png"></p>`,
		Text:    "Hello plain",
		Headers: map[string]string{
			"X-Mailgun-Variables": `{"order_id":"ord_1"}`,
			"X-Custom-Trace":      "trace-99",
			"From":                "spoofed@evil.example", // reserved header must be skipped
		},
		Tags: map[string]string{
			"campaign": "launch",
		},
		Attachments: []mailkit.Attachment{
			{Filename: "invoice.pdf", ContentType: "application/pdf", Data: []byte("%PDF-1.4")},
			{Filename: "logo.png", ContentType: "image/png", ContentID: "logo.png", Data: []byte{0x89, 'P', 'N', 'G'}},
		},
	})
	if err != nil {
		t.Fatalf("MailgunMailer.Send: %v", err)
	}
	if res.ID != "<20261207.abc123@mg.example.com>" || res.Provider != "mailgun" || res.SentAt.IsZero() {
		t.Fatalf("unexpected SendResult: %+v", res)
	}

	mu.Lock()
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("api:key-mg-secret"))
	if lastPath != "/v3/mg.example.com/messages" || lastAuth != wantAuth {
		mu.Unlock()
		t.Fatalf("unexpected request: path=%q auth=%q", lastPath, lastAuth)
	}
	if got := lastFields["from"]; len(got) != 1 || got[0] != `"Sizzy" <contact@mg.example.com>` {
		mu.Unlock()
		t.Fatalf("unexpected from field: %#v", got)
	}
	if got := lastFields["to"]; len(got) != 2 || got[0] != `"Alice" <alice@example.com>` || got[1] != "bob@example.com" {
		mu.Unlock()
		t.Fatalf("unexpected to fields: %#v", got)
	}
	if got := lastFields["cc"]; len(got) != 1 || got[0] != "cc@example.com" {
		mu.Unlock()
		t.Fatalf("unexpected cc fields: %#v", got)
	}
	if got := lastFields["bcc"]; len(got) != 1 || got[0] != "bcc@example.com" {
		mu.Unlock()
		t.Fatalf("unexpected bcc fields: %#v", got)
	}
	if got := lastFields["h:Reply-To"]; len(got) != 1 || got[0] != "reply@example.com" {
		mu.Unlock()
		t.Fatalf("unexpected h:Reply-To: %#v", got)
	}
	if got := lastFields["h:X-Mailgun-Variables"]; len(got) != 1 || got[0] != `{"order_id":"ord_1"}` {
		mu.Unlock()
		t.Fatalf("unexpected h:X-Mailgun-Variables: %#v", got)
	}
	if got := lastFields["h:X-Custom-Trace"]; len(got) != 1 || got[0] != "trace-99" {
		mu.Unlock()
		t.Fatalf("unexpected h:X-Custom-Trace: %#v", got)
	}
	if _, leaked := lastFields["h:From"]; leaked {
		mu.Unlock()
		t.Fatalf("reserved header From must not be emitted as h:From")
	}
	if got := lastFields["v:campaign"]; len(got) != 1 || got[0] != "launch" {
		mu.Unlock()
		t.Fatalf("unexpected v:campaign: %#v", got)
	}
	if len(lastParts) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 attachment parts, got %d", len(lastParts))
	}
	if lastParts[0].fieldName != "attachment" || lastParts[0].filename != "invoice.pdf" || !bytes.Equal(lastParts[0].data, []byte("%PDF-1.4")) {
		mu.Unlock()
		t.Fatalf("unexpected regular attachment: %+v", lastParts[0])
	}
	if lastParts[1].fieldName != "inline" || lastParts[1].filename != "logo.png" || !bytes.Equal(lastParts[1].data, []byte{0x89, 'P', 'N', 'G'}) {
		mu.Unlock()
		t.Fatalf("unexpected inline attachment: %+v", lastParts[1])
	}
	mu.Unlock()

	// 2. Path-only attachment is rejected explicitly.
	_, err = mg.Send(context.Background(), mailkit.Message{
		To:      []mailkit.Address{mailkit.Addr("a@example.com")},
		Subject: "Path att",
		Text:    "hi",
		Attachments: []mailkit.Attachment{
			{Filename: "remote.pdf", Path: "https://example.com/remote.pdf"},
		},
	})
	if !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("expected ErrInvalidMessage for path-only attachment, got %v", err)
	}

	// 3. Error mapping & Permanent() classification + redirect refusal.
	mg422, _ := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
		APIKey: "k", Domain: "fail422.example.com", BaseURL: srv.URL, AllowInsecureBaseURL: true,
	})
	_, err = mg422.Send(context.Background(), mailkit.Message{
		From: mailkit.Addr("a@example.com"), To: []mailkit.Address{mailkit.Addr("b@example.com")}, Subject: "x", Text: "y",
	})
	var mgErr *mailkit.MailgunError
	if !errors.Is(err, mailkit.ErrMailgun) || !errors.As(err, &mgErr) || mgErr.HTTPStatus != 422 || !mgErr.Permanent() || mgErr.Message != "Invalid recipient" {
		t.Fatalf("unexpected 422 MailgunError: %#v (err=%v)", mgErr, err)
	}

	mg429, _ := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
		APIKey: "k", Domain: "fail429.example.com", BaseURL: srv.URL, AllowInsecureBaseURL: true,
	})
	_, err = mg429.Send(context.Background(), mailkit.Message{
		From: mailkit.Addr("a@example.com"), To: []mailkit.Address{mailkit.Addr("b@example.com")}, Subject: "x", Text: "y",
	})
	if !errors.As(err, &mgErr) || mgErr.HTTPStatus != 429 || mgErr.Permanent() {
		t.Fatalf("expected non-permanent 429 MailgunError, got %#v (err=%v)", mgErr, err)
	}

	mgRedir, _ := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
		APIKey: "k", Domain: "redirect.example.com", BaseURL: srv.URL, AllowInsecureBaseURL: true,
	})
	if _, err := mgRedir.Send(context.Background(), mailkit.Message{
		From: mailkit.Addr("a@example.com"), To: []mailkit.Address{mailkit.Addr("b@example.com")}, Subject: "x", Text: "y",
	}); !errors.Is(err, mailkit.ErrMailgun) {
		t.Fatalf("expected ErrMailgun on 307 redirect, got %v", err)
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("expected 0 redirect hops, got %d", redirectHits.Load())
	}

	// 4. Laravel Package integration registers mailgun mailer when configured via env.
	env := config.NewEnv(map[string]string{
		"APP_ENV":                         string(config.Testing),
		"APP_KEY":                         "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"CACHE_STORE":                     "memory",
		"SESSION_DRIVER":                  "memory",
		"MAIL_MAILER":                     "mailgun",
		"MAIL_FROM_ADDRESS":               "hello@mg.example.com",
		"MAIL_FROM_NAME":                  "Kitze Mail",
		"MAILGUN_API_KEY":                 "key-mg-secret",
		"MAILGUN_DOMAIN":                  "mg.example.com",
		"MAILGUN_BASE_URL":                srv.URL,
		"MAILGUN_ALLOW_INSECURE_BASE_URL": "true",
	})
	app, err := laravel.New(laravel.Options{
		Config:   config.FromEnv(env),
		Env:      env,
		Packages: []laravel.Package{mailkit.New()},
	})
	if err != nil {
		t.Fatalf("laravel.New with mailgun: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	ctx := app.Context(context.Background())
	if pkg := mailkit.From(ctx); pkg == nil || pkg.Mailgun() == nil {
		t.Fatalf("expected mailkit.From(ctx).Mailgun() to be configured")
	}
	if err := mail.To(mail.Addr("customer@example.com")).Send(ctx, mail.Message{
		Subject: "Laravel via Mailgun",
		HTML:    "<p>Works</p>",
	}); err != nil {
		t.Fatalf("Laravel mail.Send via mailgun failed: %v", err)
	}
}

type stubLaravelTransport struct {
	err  error
	sent []*mail.Email
	fn   func(ctx context.Context, email *mail.Email) error
}

func (s *stubLaravelTransport) Send(ctx context.Context, email *mail.Email) error {
	if s.fn != nil {
		return s.fn(ctx, email)
	}
	s.sent = append(s.sent, email)
	return s.err
}

func TestFallbackAlertTransportAlwaysPropagatesPrimaryError(t *testing.T) {
	t.Parallel()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. Primary succeeds -> no alert callback, no alert transport call.
	primaryOK := &stubLaravelTransport{}
	alertOK := &stubLaravelTransport{}
	var callbackHits int
	tOK := mailkit.NewFallbackAlertTransport(primaryOK, mailkit.FallbackAlertTransportConfig{
		AlertTransport: alertOK,
		AlertFrom:      mail.Addr("fallback@example.com", "Ops"),
		AlertTo:        []mail.Address{mail.Addr("alerts@example.com")},
		OnFailure: func(_ context.Context, _ *mail.Email, _ error) error {
			callbackHits++
			return nil
		},
		Logger: discardLogger,
	})
	if err := tOK.Send(context.Background(), &mail.Email{
		From:    mail.Addr("noreply@example.com"),
		To:      []mail.Address{mail.Addr("user@example.com")},
		Subject: "Welcome",
		HTML:    "<p>Hi</p>",
	}); err != nil {
		t.Fatalf("unexpected error on primary success: %v", err)
	}
	if callbackHits != 0 || len(alertOK.sent) != 0 {
		t.Fatalf("alert should not fire on success: callback=%d alertSent=%d", callbackHits, len(alertOK.sent))
	}

	// 2. Primary fails -> alerts ops via callback + AlertTransport AND returns exact primaryErr.
	primaryErr := errors.New("smtp connection refused")
	primaryFail := &stubLaravelTransport{err: primaryErr}
	alertRec := &stubLaravelTransport{}
	var cbErr error
	tFail := mailkit.NewFallbackAlertTransport(primaryFail, mailkit.FallbackAlertTransportConfig{
		AlertTransport: alertRec,
		AlertFrom:      mail.Addr("fallback@example.com", "Ops Fallback"),
		AlertTo:        []mail.Address{mail.Addr("alerts@example.com")},
		SubjectPrefix:  "[Sizzy email failed] ",
		OnFailure: func(_ context.Context, _ *mail.Email, err error) error {
			cbErr = err
			return nil
		},
		Logger: discardLogger,
	})
	err := tFail.Send(context.Background(), &mail.Email{
		From:    mail.Addr("contact@sizzy.co", "Sizzy"),
		To:      []mail.Address{mail.Addr("buyer@example.com")},
		Subject: "Receipt <script>",
		HTML:    "<p>Receipt body</p>",
	})
	if !errors.Is(err, primaryErr) || err != primaryErr {
		t.Fatalf("expected exact primaryErr %v, got %v", primaryErr, err)
	}
	if !errors.Is(cbErr, primaryErr) {
		t.Fatalf("OnFailure got %v, want %v", cbErr, primaryErr)
	}
	if len(alertRec.sent) != 1 {
		t.Fatalf("expected 1 alert email, got %d", len(alertRec.sent))
	}
	alertMsg := alertRec.sent[0]
	if alertMsg.Subject != "[Sizzy email failed] Receipt <script>" {
		t.Fatalf("unexpected alert subject: %q", alertMsg.Subject)
	}
	if len(alertMsg.To) != 1 || alertMsg.To[0].Email != "alerts@example.com" {
		t.Fatalf("unexpected alert recipients: %+v", alertMsg.To)
	}
	if !strings.Contains(alertMsg.HTML, "&lt;script&gt;") || !strings.Contains(alertMsg.HTML, "smtp connection refused") {
		t.Fatalf("expected escaped HTML alert body, got: %s", alertMsg.HTML)
	}

	// 3. Primary fails AND alerting ALSO fails (callback returns error + alert transport fails) -> primaryErr STILL returned!
	alertCallbackErr := errors.New("slack webhook 500")
	alertTransportErr := errors.New("ses down too")
	var alertErrors []error
	tBothFail := mailkit.NewFallbackAlertTransport(&stubLaravelTransport{err: primaryErr}, mailkit.FallbackAlertTransportConfig{
		AlertTransport: &stubLaravelTransport{err: alertTransportErr},
		AlertTo:        []mail.Address{mail.Addr("alerts@example.com")},
		OnFailure: func(_ context.Context, _ *mail.Email, _ error) error {
			return alertCallbackErr
		},
		OnAlertError: func(_ context.Context, pErr, aErr error) {
			if !errors.Is(pErr, primaryErr) {
				t.Errorf("OnAlertError primaryErr = %v, want %v", pErr, primaryErr)
			}
			alertErrors = append(alertErrors, aErr)
		},
		Logger: discardLogger,
	})
	err = tBothFail.Send(context.Background(), &mail.Email{
		From:    mail.Addr("noreply@example.com"),
		To:      []mail.Address{mail.Addr("buyer@example.com")},
		Subject: "Double failure",
		Text:    "Body",
	})
	if !errors.Is(err, primaryErr) || err != primaryErr {
		t.Fatalf("alert failures must never mask primaryErr: got %v, want %v", err, primaryErr)
	}
	if len(alertErrors) != 2 || !errors.Is(alertErrors[0], alertCallbackErr) || !errors.Is(alertErrors[1], alertTransportErr) {
		t.Fatalf("expected both alert errors reported to OnAlertError, got %+v", alertErrors)
	}

	// 4. Loop guard: failed email addressed to alerts@example.com skips AlertTo match, keeps other ops targets.
	alertLoop := &stubLaravelTransport{}
	tLoop := mailkit.NewFallbackAlertTransport(&stubLaravelTransport{err: primaryErr}, mailkit.FallbackAlertTransportConfig{
		AlertTransport: alertLoop,
		AlertTo:        []mail.Address{mail.Addr("ALERTS@example.com"), mail.Addr("backup-ops@example.com")},
		Logger:         discardLogger,
	})
	err = tLoop.Send(context.Background(), &mail.Email{
		From:    mail.Addr("noreply@example.com"),
		To:      []mail.Address{mail.Addr("alerts@example.com")},
		Subject: "Loop test",
		Text:    "hi",
	})
	if !errors.Is(err, primaryErr) {
		t.Fatalf("expected primaryErr, got %v", err)
	}
	if len(alertLoop.sent) != 1 || len(alertLoop.sent[0].To) != 1 || alertLoop.sent[0].To[0].Email != "backup-ops@example.com" {
		t.Fatalf("loop guard failed: %+v", alertLoop.sent)
	}

	// 5. Primary fails with context.DeadlineExceeded -> alert gets fresh non-expired context.
	var alertCtxErr error
	tTimeout := mailkit.NewFallbackAlertTransport(&stubLaravelTransport{
		fn: func(ctx context.Context, _ *mail.Email) error {
			return context.DeadlineExceeded
		},
	}, mailkit.FallbackAlertTransportConfig{
		AlertTransport: &stubLaravelTransport{
			fn: func(ctx context.Context, _ *mail.Email) error {
				alertCtxErr = ctx.Err()
				return nil
			},
		},
		AlertTo:      []mail.Address{mail.Addr("alerts@example.com")},
		AlertTimeout: 2 * time.Second,
		Logger:       discardLogger,
	})
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err = tTimeout.Send(expiredCtx, &mail.Email{
		From:    mail.Addr("noreply@example.com"),
		To:      []mail.Address{mail.Addr("buyer@example.com")},
		Subject: "Timeout",
		Text:    "hi",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if alertCtxErr != nil {
		t.Fatalf("expected fresh non-expired alert context, got err=%v", alertCtxErr)
	}
}

func TestFallbackAlertMailerPropagatesPrimaryErrorAndGuardsLoops(t *testing.T) {
	t.Parallel()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	primaryErr := errors.New("mailgun 503 unavailable")
	alertInbox := mailkit.NewMemoryInbox(10)

	var panicAlertErr error
	mailer := mailkit.NewFallbackAlertMailer(
		mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			return mailkit.SendResult{}, primaryErr
		}),
		mailkit.FallbackAlertMailerConfig{
			AlertMailer: alertInbox,
			AlertFrom:   mailkit.Addr("ops-bot@example.com", "Ops Bot"),
			AlertTo:     []mailkit.Address{mailkit.Addr("ops@example.com")},
			OnFailure: func(_ context.Context, _ mailkit.Message, _ error) error {
				panic("alert callback boom")
			},
			OnAlertError: func(_ context.Context, _, aErr error) {
				panicAlertErr = aErr
			},
			Logger: discardLogger,
		},
	)

	_, err := mailer.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("noreply@example.com"),
		To:      []mailkit.Address{mailkit.Addr("customer@example.com")},
		Subject: "Invoice #42",
		Text:    "Attached is your invoice.",
	})
	if !errors.Is(err, primaryErr) || err != primaryErr {
		t.Fatalf("expected exact primaryErr, got %v", err)
	}
	if panicAlertErr == nil || !strings.Contains(panicAlertErr.Error(), "alert callback boom") {
		t.Fatalf("expected recovered callback panic passed to OnAlertError, got %v", panicAlertErr)
	}
	if alertInbox.Len() != 1 {
		t.Fatalf("expected 1 alert captured in MemoryInbox, got %d", alertInbox.Len())
	}

	// Self-addressed alert email does not recurse.
	_, err = mailer.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("noreply@example.com"),
		To:      []mailkit.Address{mailkit.Addr("OPS@example.com")},
		Subject: "Self",
		Text:    "Body",
	})
	if !errors.Is(err, primaryErr) {
		t.Fatalf("expected primaryErr, got %v", err)
	}
	if alertInbox.Len() != 1 {
		t.Fatalf("loop guard should not enqueue second alert, got %d", alertInbox.Len())
	}
}
