package mailkit_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/mail"

	"github.com/kitze/laravel-go-mail-kit"
)

func newTestApp(t testing.TB, envVars map[string]string, pkgOpts ...func(*mailkit.Config)) *laravel.App {
	t.Helper()
	vars := map[string]string{
		"APP_ENV":        string(config.Testing),
		"APP_KEY":        "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"APP_URL":        "http://localhost",
		"CACHE_STORE":    "memory",
		"SESSION_DRIVER": "memory",
	}
	for k, v := range envVars {
		vars[k] = v
	}
	env := config.NewEnv(vars)
	cfg := config.FromEnv(env)
	app, err := laravel.New(laravel.Options{
		Config:   cfg,
		Env:      env,
		Packages: []laravel.Package{mailkit.New(pkgOpts...)},
	})
	if err != nil {
		t.Fatalf("laravel.New failed: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func doReq(t testing.TB, app http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://localhost"+path, nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func TestAddressParsingAndMIME(t *testing.T) {
	t.Parallel()

	a := mailkit.ParseAddress(`"Alice Example" <alice@example.com>`)
	if a.Name != "Alice Example" || a.Email != "alice@example.com" {
		t.Fatalf("unexpected parsed address: %+v", a)
	}
	b := mailkit.ParseAddress("bob@example.com")
	if b.Name != "" || b.Email != "bob@example.com" {
		t.Fatalf("unexpected bare address: %+v", b)
	}

	msg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com", "Sender"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com", "To User")},
		CC:      []mailkit.Address{mailkit.Addr("cc@example.com")},
		BCC:     []mailkit.Address{mailkit.Addr("secret-bcc@example.com")},
		ReplyTo: []mailkit.Address{mailkit.Addr("reply@example.com")},
		Subject: "Hello World",
		HTML:    `<p>Hello <img src="cid:logo"></p>`,
		Text:    "Hello plain",
		Headers: map[string]string{"X-Custom": "val-1"},
		Attachments: []mailkit.Attachment{
			{Filename: "logo.png", ContentType: "image/png", ContentID: "logo", Data: []byte("PNGDATA")},
			{Filename: "note.txt", ContentType: "text/plain", Data: []byte("attached text")},
		},
		IdempotencyKey: "msg-123",
	}

	raw, err := mailkit.EncodeMIME(msg)
	if err != nil {
		t.Fatalf("EncodeMIME failed: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, "secret-bcc@example.com") {
		t.Fatalf("BCC recipient must not appear in MIME headers:\n%s", s)
	}
	for _, want := range []string{
		"Message-ID: <msg-123@example.com>",
		"X-Custom: val-1",
		"multipart/mixed",
		"multipart/related",
		"multipart/alternative",
		"Content-Id: <logo>",
		`filename=note.txt`,
		base64.StdEncoding.EncodeToString([]byte("attached text")),
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("MIME missing %q:\n%s", want, s)
		}
	}
}

func TestLogAndFailoverMailers(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logMailer := mailkit.NewLogMailer(logger)

	msg := mailkit.Message{
		From:    mailkit.Addr("noreply@example.com"),
		To:      []mailkit.Address{mailkit.Addr("user@example.com")},
		Subject: "Test Log",
		HTML:    "<p>Hi</p>",
		Text:    "Hi",
	}

	res, err := logMailer.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("LogMailer.Send error: %v", err)
	}
	if res.Provider != "log" || res.ID == "" {
		t.Fatalf("unexpected LogMailer result: %+v", res)
	}
	if !strings.Contains(logBuf.String(), "Test Log") {
		t.Fatalf("expected subject in log output, got: %s", logBuf.String())
	}

	// Failover: first fails, second succeeds.
	calls := 0
	primary := mailkit.MailerFunc(func(context.Context, mailkit.Message) (mailkit.SendResult, error) {
		calls++
		return mailkit.SendResult{}, errors.New("primary down")
	})
	backup := mailkit.MailerFunc(func(context.Context, mailkit.Message) (mailkit.SendResult, error) {
		calls++
		return mailkit.SendResult{ID: "backup-1", Provider: "backup"}, nil
	})
	fo := mailkit.NewFailoverMailer(logger, primary, backup)
	res, err = fo.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("FailoverMailer.Send error: %v", err)
	}
	if res.ID != "backup-1" || calls != 2 {
		t.Fatalf("expected backup-1 after 2 calls, got %+v (%d calls)", res, calls)
	}

	// Context cancellation stops failover immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	secondCalled := false
	foCancel := mailkit.NewFailoverMailer(logger,
		mailkit.MailerFunc(func(ctx context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			return mailkit.SendResult{}, ctx.Err()
		}),
		mailkit.MailerFunc(func(context.Context, mailkit.Message) (mailkit.SendResult, error) {
			secondCalled = true
			return mailkit.SendResult{}, nil
		}),
	)
	if _, err := foCancel.Send(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if secondCalled {
		t.Fatal("failover should not call next mailer after context cancellation")
	}

	// All failing returns joined error.
	foAllFail := mailkit.NewFailoverMailer(logger, primary, primary)
	if _, err := foAllFail.Send(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "primary down") {
		t.Fatalf("expected joined error, got %v", err)
	}
}

func TestSMTPEncryptionAndConfigValidation(t *testing.T) {
	t.Parallel()

	cases := map[string]mailkit.SMTPEncryption{
		"tls":        mailkit.EncryptionTLS,
		"TLS":        mailkit.EncryptionTLS,
		"ssl":        mailkit.EncryptionTLS,
		"smtps":      mailkit.EncryptionTLS,
		"starttls":   mailkit.EncryptionSTARTTLS,
		" STARTTLS ": mailkit.EncryptionSTARTTLS,
		"none":       mailkit.EncryptionNone,
		"plain":      mailkit.EncryptionNone,
		"":           mailkit.EncryptionNone,
	}
	for in, want := range cases {
		got, err := mailkit.ParseSMTPEncryption(in)
		if err != nil || got != want {
			t.Fatalf("ParseSMTPEncryption(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := mailkit.ParseSMTPEncryption("rot13"); !errors.Is(err, mailkit.ErrInvalidEncryption) {
		t.Fatalf("expected ErrInvalidEncryption, got %v", err)
	}

	cfg := mailkit.SMTPConfig{
		Host:       "smtp.example.com",
		Username:   "apikey",
		Password:   "super_secret_pw_999",
		Encryption: "starttls",
		Timeout:    500 * time.Millisecond,
	}
	if strings.Contains(cfg.String(), "super_secret_pw_999") || !strings.Contains(cfg.String(), "[REDACTED]") {
		t.Fatalf("password leaked in SMTPConfig.String(): %s", cfg.String())
	}
	val, err := cfg.Validate()
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if val.Port != 587 || val.Timeout != time.Second || !val.HasCredentials() {
		t.Fatalf("unexpected validated config: %+v", val)
	}
	if strings.Contains(val.String(), "super_secret_pw_999") {
		t.Fatalf("password leaked in ValidatedSMTPConfig.String(): %s", val.String())
	}

	// Bad configs rejected.
	for _, bad := range []mailkit.SMTPConfig{
		{Host: ""},
		{Host: "smtp://example.com"},
		{Host: "example.com", Port: 70000, Encryption: "none"},
		{Host: "example.com", Password: "bad\r\npass", Encryption: "starttls"},
	} {
		if _, err := bad.Validate(); err == nil {
			t.Fatalf("expected error for invalid config %+v", bad)
		}
	}
}

type mockSMTPResult struct {
	mu       sync.Mutex
	mailFrom string
	rcptTo   []string
	authLine string
	data     string
	usedTLS  bool
}

func startMockSMTPServer(t *testing.T, mode mailkit.SMTPEncryption, tlsCfg *tls.Config) (int, *mockSMTPResult) {
	t.Helper()

	var ln net.Listener
	var err error
	if mode == mailkit.EncryptionTLS {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("listen mock smtp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	res := &mockSMTPResult{}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		if mode == mailkit.EncryptionTLS {
			res.mu.Lock()
			res.usedTLS = true
			res.mu.Unlock()
		}

		write := func(s string) { _, _ = conn.Write([]byte(s)) }
		write("220 127.0.0.1 ESMTP mock\r\n")
		reader := bufio.NewReader(conn)

		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			upper := strings.ToUpper(trimmed)

			switch {
			case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
				if mode == mailkit.EncryptionSTARTTLS && !res.usedTLS {
					write("250-127.0.0.1\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
				} else {
					write("250-127.0.0.1\r\n250 AUTH PLAIN\r\n")
				}
			case upper == "STARTTLS":
				write("220 Ready to start TLS\r\n")
				tlsConn := tls.Server(conn, tlsCfg)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				conn = tlsConn
				reader = bufio.NewReader(conn)
				res.mu.Lock()
				res.usedTLS = true
				res.mu.Unlock()
			case strings.HasPrefix(upper, "AUTH "):
				res.mu.Lock()
				res.authLine = trimmed
				res.mu.Unlock()
				write("235 Authentication succeeded\r\n")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				res.mu.Lock()
				res.mailFrom = trimmed
				res.mu.Unlock()
				write("250 OK\r\n")
			case strings.HasPrefix(upper, "RCPT TO:"):
				res.mu.Lock()
				res.rcptTo = append(res.rcptTo, trimmed)
				res.mu.Unlock()
				write("250 OK\r\n")
			case upper == "DATA":
				write("354 Go ahead\r\n")
				var dataBuf strings.Builder
				for {
					dl, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if dl == ".\r\n" || dl == ".\n" {
						break
					}
					dataBuf.WriteString(dl)
				}
				res.mu.Lock()
				res.data = dataBuf.String()
				res.mu.Unlock()
				write("250 OK queued\r\n")
			case upper == "QUIT":
				write("221 Bye\r\n")
				return
			default:
				write("250 OK\r\n")
			}
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, res
}

func selfSignedTLSConfig(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)

	serverCfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	clientCfg := &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	return serverCfg, clientCfg
}

func TestSMTPMailerPlainSTARTTLSAndTLS(t *testing.T) {
	t.Parallel()

	serverTLS, clientTLS := selfSignedTLSConfig(t)

	for _, mode := range []mailkit.SMTPEncryption{
		mailkit.EncryptionNone,
		mailkit.EncryptionSTARTTLS,
		mailkit.EncryptionTLS,
	} {
		t.Run(string(mode), func(t *testing.T) {
			port, captured := startMockSMTPServer(t, mode, serverTLS)
			mailer, err := mailkit.NewSMTPMailer(mailkit.SMTPConfig{
				Host:       "127.0.0.1",
				Port:       port,
				Username:   "user1",
				Password:   "pass1",
				Encryption: string(mode),
				Timeout:    5 * time.Second,
				TLSConfig:  clientTLS,
			})
			if err != nil {
				t.Fatalf("NewSMTPMailer: %v", err)
			}

			res, err := mailer.Send(context.Background(), mailkit.Message{
				From:    mailkit.Addr("sender@example.com", "Sender"),
				To:      []mailkit.Address{mailkit.Addr("to@example.com")},
				CC:      []mailkit.Address{mailkit.Addr("cc@example.com")},
				BCC:     []mailkit.Address{mailkit.Addr("bcc@example.com")},
				Subject: "SMTP " + string(mode),
				HTML:    "<p>Hello</p>",
				Text:    "Hello",
			})
			if err != nil {
				t.Fatalf("Send failed: %v", err)
			}
			if res.Provider != "smtp" || res.ID == "" {
				t.Fatalf("unexpected SendResult: %+v", res)
			}

			captured.mu.Lock()
			defer captured.mu.Unlock()
			if !strings.Contains(captured.mailFrom, "sender@example.com") {
				t.Fatalf("unexpected MAIL FROM: %q", captured.mailFrom)
			}
			if len(captured.rcptTo) != 3 {
				t.Fatalf("expected 3 RCPT TO (to+cc+bcc), got %v", captured.rcptTo)
			}
			if captured.authLine == "" {
				t.Fatal("expected SMTP AUTH PLAIN to be sent")
			}
			if mode != mailkit.EncryptionNone && !captured.usedTLS {
				t.Fatalf("expected TLS to be used for mode %s", mode)
			}
			if strings.Contains(captured.data, "bcc@example.com") {
				t.Fatal("BCC must not appear in MIME data")
			}
			wantMsgID := "Message-ID: <" + res.ID + "@example.com>"
			if !strings.Contains(captured.data, wantMsgID) {
				t.Fatalf("captured MIME missing %q:\n%s", wantMsgID, captured.data)
			}
		})
	}
}

func TestMemoryInboxConcurrencyAndRingEviction(t *testing.T) {
	t.Parallel()

	inbox := mailkit.NewMemoryInbox(3)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := inbox.Send(context.Background(), mailkit.Message{
				From:    mailkit.Addr("from@example.com"),
				To:      []mailkit.Address{mailkit.Addr("to@example.com")},
				Subject: fmt.Sprintf("Msg %d", i),
				Text:    "body",
			})
			if err != nil {
				t.Errorf("Send failed: %v", err)
			}
			_ = inbox.List()
		}(i)
	}
	wg.Wait()

	if inbox.Len() != 3 {
		t.Fatalf("expected ring buffer capped at 3, got %d", inbox.Len())
	}

	// Deterministic newest-first ordering check.
	inbox.Clear()
	for i := 1; i <= 4; i++ {
		inbox.Record(mailkit.Message{
			From:           mailkit.Addr("a@example.com"),
			To:             []mailkit.Address{mailkit.Addr("b@example.com")},
			Subject:        fmt.Sprintf("S%d", i),
			Text:           "t",
			IdempotencyKey: fmt.Sprintf("id-%d", i),
		})
	}
	list := inbox.List()
	if len(list) != 3 || list[0].ID != "id-4" || list[1].ID != "id-3" || list[2].ID != "id-2" {
		t.Fatalf("unexpected ring buffer order: %+v", list)
	}
	if !inbox.Delete("id-3") || inbox.Len() != 2 {
		t.Fatalf("Delete failed, len=%d", inbox.Len())
	}
	if _, ok := inbox.Get("id-3"); ok {
		t.Fatal("deleted message still found")
	}
}

func TestTemplatesEscapingValidationAndAllVariants(t *testing.T) {
	t.Parallel()

	brand := mailkit.Brand{
		Name:         `Acme <Corp> & "Co"`,
		AccentColor:  "#4f46e5",
		LogoURL:      "https://acme.example.com/logo.png",
		SupportEmail: "support@acme.example.com",
		AppURL:       "https://acme.example.com",
		FooterText:   "Sent with care.",
	}
	tmpl := mailkit.NewTemplates(brand)

	tests := []struct {
		name   string
		render func() (mailkit.RenderedEmail, error)
		want   string
	}{
		{
			name: "Welcome",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.Welcome(mailkit.WelcomeData{
					UserName: `<script>alert(1)</script>`,
					CTAText:  "Open Dashboard",
					CTAURL:   "https://acme.example.com/dashboard?a=1&b=2",
				})
			},
			want: "Open Dashboard",
		},
		{
			name: "VerifyEmail",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.VerifyEmail(mailkit.VerifyEmailData{
					UserName:  "Ada",
					VerifyURL: "https://acme.example.com/verify/tok",
					ExpiresIn: "24 hours",
				})
			},
			want: "Verify Your Email Address",
		},
		{
			name: "ResetPassword",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.ResetPassword(mailkit.ResetPasswordData{
					UserName:  "Ada",
					ResetURL:  "https://acme.example.com/reset/tok",
					ExpiresIn: "60 minutes",
				})
			},
			want: "Reset Your Password",
		},
		{
			name: "MagicLink",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.MagicLink(mailkit.MagicLinkData{
					UserName:  "Ada",
					SignInURL: "https://acme.example.com/magic/tok",
					ExpiresIn: "15 minutes",
					IPAddress: "203.0.113.10",
					UserAgent: "Chrome on Linux",
				})
			},
			want: "203.0.113.10",
		},
		{
			name: "GenericNotification",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.GenericNotification(mailkit.NotificationData{
					Subject:    "Invoice Paid\r\nInjected",
					Heading:    "Payment Received",
					Greeting:   "Hi Ada,",
					IntroLines: []string{"Your invoice #42 has been paid."},
					ActionText: "Download PDF",
					ActionURL:  "https://acme.example.com/invoices/42",
					OutroLines: []string{"Thanks for your business."},
				})
			},
			want: "Payment Received",
		},
		{
			name: "ContactSubmission",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.ContactSubmission(mailkit.ContactSubmissionData{
					SenderName:  "<b>Bob</b>",
					SenderEmail: "bob@example.com",
					Subject:     "Pricing Question",
					Message:     "Hello <img src=x onerror=alert(1)>",
					Metadata:    map[string]string{"Plan": "Enterprise"},
					SubmittedAt: "2026-12-05T10:00:00Z",
				})
			},
			want: "Pricing Question",
		},
		{
			name: "ChangeEmail",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.ChangeEmail(mailkit.ChangeEmailData{
					UserName:   "Ada",
					NewEmail:   "ada.new@example.com",
					ConfirmURL: "https://acme.example.com/confirm-email",
				})
			},
			want: "ada.new@example.com",
		},
		{
			name: "Changelog",
			render: func() (mailkit.RenderedEmail, error) {
				return tmpl.Changelog(mailkit.ChangelogData{
					Version:       "2.0.0",
					ReleaseDate:   "December 5, 2026",
					MajorFeatures: []string{"Fast sync", "Dark mode"},
					BugFixes:      []string{"Fixed crash"},
					CTAURL:        "https://acme.example.com/changelog",
					ShowBetaBadge: true,
				})
			},
			want: "BETA",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.render()
			if err != nil {
				t.Fatalf("render %s failed: %v", tc.name, err)
			}
			if out.Subject == "" || out.HTML == "" || out.Text == "" {
				t.Fatalf("expected non-empty subject/html/text for %s", tc.name)
			}
			if strings.Contains(out.HTML, "ZgotmplZ") {
				t.Fatalf("%s HTML contains ZgotmplZ:\n%s", tc.name, out.HTML)
			}
			if strings.Contains(out.HTML, "<script>") || strings.Contains(out.HTML, "<img src=x") {
				t.Fatalf("%s failed to escape raw HTML payload:\n%s", tc.name, out.HTML)
			}
			if strings.ContainsAny(out.Subject, "\r\n") {
				t.Fatalf("%s subject contains newline: %q", tc.name, out.Subject)
			}
			if !strings.Contains(out.HTML, tc.want) || !strings.Contains(out.Text, tc.want) {
				t.Fatalf("%s missing %q in HTML/Text", tc.name, tc.want)
			}
			if !strings.Contains(out.HTML, "#4f46e5") && tc.name != "ContactSubmission" {
				t.Fatalf("%s missing accent color #4f46e5", tc.name)
			}
		})
	}

	// Unsafe URLs and CSS injection must be rejected.
	if _, err := tmpl.VerifyEmail(mailkit.VerifyEmailData{VerifyURL: "javascript:alert(1)"}); !errors.Is(err, mailkit.ErrInvalidTemplateURL) {
		t.Fatalf("expected ErrInvalidTemplateURL for javascript: URL, got %v", err)
	}
	if _, err := tmpl.MagicLink(mailkit.MagicLinkData{SignInURL: "data:text/html,hi"}); !errors.Is(err, mailkit.ErrInvalidTemplateURL) {
		t.Fatalf("expected ErrInvalidTemplateURL for data: URL, got %v", err)
	}
	badBrandTmpl := mailkit.NewTemplates(mailkit.Brand{Name: "Bad", AccentColor: "red;background:url(evil)"})
	if _, err := badBrandTmpl.Welcome(mailkit.WelcomeData{UserName: "Ada"}); !errors.Is(err, mailkit.ErrInvalidBrand) {
		t.Fatalf("expected ErrInvalidBrand for CSS injection accent color, got %v", err)
	}
}

func TestLaravelPackagePreviewRoutesAndProdGuard(t *testing.T) {
	t.Parallel()

	// 1. Non-production (local) mounts preview routes & captures mail sent via mail.Use("preview").
	app := newTestApp(t, map[string]string{
		"APP_ENV":           "local",
		"APP_NAME":          "TestApp",
		"MAIL_MAILER":       "preview",
		"MAIL_FROM_ADDRESS": "hello@example.com",
		"MAIL_FROM_NAME":    "TestApp",
	})

	ctx := app.Context(context.Background())
	kit := mailkit.From(ctx)
	rendered, err := kit.Templates().Welcome(mailkit.WelcomeData{
		UserName: "Alice",
		CTAURL:   "https://example.com/start",
	})
	if err != nil {
		t.Fatalf("render welcome: %v", err)
	}

	if err := mail.To(mail.Addr("alice@example.com")).Send(ctx, rendered); err != nil {
		t.Fatalf("mail.Send via preview failed: %v", err)
	}

	// GET /_mail/api/messages returns the captured message.
	listResp := doReq(t, app, http.MethodGet, "/_mail/api/messages")
	if listResp.Code != http.StatusOK {
		t.Fatalf("GET /_mail/api/messages status = %d, want 200", listResp.Code)
	}
	if cc := listResp.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("expected private, no-store cache-control, got %q", cc)
	}
	var listBody struct {
		Count    int                       `json:"count"`
		Messages []mailkit.CapturedMessage `json:"messages"`
	}
	if err := json.Unmarshal(listResp.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if listBody.Count != 1 || len(listBody.Messages) != 1 {
		t.Fatalf("expected 1 message, got %+v", listBody)
	}
	msgID := listBody.Messages[0].ID

	// GET /_mail renders inbox UI without ZgotmplZ and with sandboxed iframe.
	indexResp := doReq(t, app, http.MethodGet, "/_mail")
	if indexResp.Code != http.StatusOK {
		t.Fatalf("GET /_mail status = %d, want 200", indexResp.Code)
	}
	indexHTML := indexResp.Body.String()
	if strings.Contains(indexHTML, "ZgotmplZ") {
		t.Fatalf("/_mail index contains ZgotmplZ:\n%s", indexHTML)
	}
	if !strings.Contains(indexHTML, `sandbox=""`) || !strings.Contains(indexHTML, "Welcome to TestApp!") {
		t.Fatalf("/_mail index missing expected content:\n%s", indexHTML)
	}

	// GET /_mail/{id} renders HTML preview, GET /_mail/{id}/text renders plain text.
	htmlResp := doReq(t, app, http.MethodGet, "/_mail/"+msgID)
	if htmlResp.Code != http.StatusOK || !strings.Contains(htmlResp.Body.String(), "Hello Alice,") {
		t.Fatalf("GET /_mail/%s unexpected: code=%d body=%s", msgID, htmlResp.Code, htmlResp.Body.String())
	}
	textResp := doReq(t, app, http.MethodGet, "/_mail/"+msgID+"/text")
	if textResp.Code != http.StatusOK || !strings.Contains(textResp.Body.String(), "https://example.com/start") {
		t.Fatalf("GET /_mail/%s/text unexpected: code=%d body=%s", msgID, textResp.Code, textResp.Body.String())
	}
	apiItemResp := doReq(t, app, http.MethodGet, "/_mail/api/messages/"+msgID)
	if apiItemResp.Code != http.StatusOK || !strings.Contains(apiItemResp.Body.String(), "alice@example.com") {
		t.Fatalf("GET /_mail/api/messages/%s unexpected: code=%d", msgID, apiItemResp.Code)
	}
	if nf := doReq(t, app, http.MethodGet, "/_mail/does-not-exist"); nf.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown message, got %d", nf.Code)
	}

	// POST /_mail/clear empties the inbox.
	clearResp := doReq(t, app, http.MethodPost, "/_mail/clear")
	if clearResp.Code != http.StatusOK || !strings.Contains(clearResp.Body.String(), `"cleared":1`) {
		t.Fatalf("POST /_mail/clear unexpected: code=%d body=%s", clearResp.Code, clearResp.Body.String())
	}
	afterClear := doReq(t, app, http.MethodGet, "/_mail/api/messages")
	if afterClear.Code != http.StatusOK || !strings.Contains(afterClear.Body.String(), `"count":0`) {
		t.Fatalf("expected empty inbox after clear: %s", afterClear.Body.String())
	}

	// 2. Production MUST disable all /_mail routes EVEN when MAIL_PREVIEW_ENABLED=true!
	prodApp := newTestApp(t, map[string]string{
		"APP_ENV":              string(config.Production),
		"MAIL_MAILER":          "preview",
		"MAIL_PREVIEW_ENABLED": "true",
		"MAIL_PREVIEW_PATH":    "/_mail",
	})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/_mail"},
		{http.MethodGet, "/_mail/api/messages"},
		{http.MethodPost, "/_mail/clear"},
		{http.MethodGet, "/_mail/some-id"},
		{http.MethodGet, "/_mail/some-id/text"},
	} {
		if rec := doReq(t, prodApp, tc.method, tc.path); rec.Code != http.StatusNotFound {
			t.Fatalf("prod %s %s returned %d, want 404", tc.method, tc.path, rec.Code)
		}
	}

	// 3. Local with explicit MAIL_PREVIEW_ENABLED=false disables preview routes.
	disabledApp := newTestApp(t, map[string]string{
		"APP_ENV":              "local",
		"MAIL_PREVIEW_ENABLED": "false",
	})
	if rec := doReq(t, disabledApp, http.MethodGet, "/_mail"); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled GET /_mail returned %d, want 404", rec.Code)
	}
	if rec := doReq(t, disabledApp, http.MethodGet, "/_mail/api/messages"); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled GET /_mail/api/messages returned %d, want 404", rec.Code)
	}
}

func TestLaravelTransportAdapterBidirectional(t *testing.T) {
	t.Parallel()

	inbox := mailkit.NewMemoryInbox(10)
	adapter := mailkit.NewLaravelTransport(inbox)

	// mail.Transport -> mailkit.Mailer
	if err := adapter.Send(context.Background(), &mail.Email{
		ID:      "em-bridge-1",
		From:    mail.Addr("from@example.com", "Bridge"),
		To:      []mail.Address{mail.Addr("to@example.com")},
		Subject: "Bridged",
		HTML:    "<p>Hi</p>",
		Text:    "Hi",
		Attachments: []mail.Attachment{
			mail.AttachData([]byte("hello"), "hello.txt"),
		},
	}); err != nil {
		t.Fatalf("adapter.Send failed: %v", err)
	}
	got, ok := inbox.Get("em-bridge-1")
	if !ok || got.Subject != "Bridged" || len(got.Attachments) != 1 {
		t.Fatalf("unexpected captured bridged email: %+v (ok=%v)", got, ok)
	}

	// mailkit.Mailer -> mail.Transport
	var captured *mail.Email
	m := mailkit.FromLaravelTransport(transportFunc(func(_ context.Context, email *mail.Email) error {
		captured = email
		return nil
	}), "custom")
	res, err := m.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("from@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Reverse Bridge",
		Text:    "Plain",
	})
	if err != nil {
		t.Fatalf("FromLaravelTransport.Send failed: %v", err)
	}
	if res.Provider != "custom" || captured == nil || captured.Subject != "Reverse Bridge" {
		t.Fatalf("unexpected reverse bridge result: %+v, captured=%+v", res, captured)
	}
}

type transportFunc func(ctx context.Context, email *mail.Email) error

func (f transportFunc) Send(ctx context.Context, email *mail.Email) error {
	return f(ctx, email)
}

func TestLaravelSMTPTransportEndToEnd(t *testing.T) {
	t.Parallel()

	port, captured := startMockSMTPServer(t, mailkit.EncryptionNone, nil)
	app := newTestApp(t, map[string]string{
		"MAIL_MAILER":       "smtp",
		"MAIL_FROM_ADDRESS": "sender@example.com",
		"MAIL_FROM_NAME":    "Mail Kit",
		"MAIL_HOST":         "127.0.0.1",
		"MAIL_PORT":         fmt.Sprintf("%d", port),
		"MAIL_ENCRYPTION":   "none",
	})

	ctx := app.Context(context.Background())
	err := mail.To(mail.Addr("alice@example.com")).
		CC(mail.Addr("cc@example.com")).
		BCC(mail.Addr("bcc@example.com")).
		Send(ctx, mail.Message{
			Subject:     "Laravel SMTP Test",
			HTML:        "<p>Hello SMTP</p>",
			Text:        "Hello SMTP",
			Headers:     map[string]string{"X-Test": "smtp-ok"},
			Attachments: []mail.Attachment{mail.AttachData([]byte("pdf-bytes"), "doc.pdf")},
		})
	if err != nil {
		t.Fatalf("mail.Send via smtp failed: %v", err)
	}

	captured.mu.Lock()
	defer captured.mu.Unlock()
	if !strings.Contains(captured.mailFrom, "sender@example.com") {
		t.Fatalf("unexpected MAIL FROM: %q", captured.mailFrom)
	}
	if len(captured.rcptTo) != 3 {
		t.Fatalf("expected 3 RCPT TO, got %v", captured.rcptTo)
	}
	if !strings.Contains(captured.data, "X-Test: smtp-ok") || !strings.Contains(captured.data, "doc.pdf") {
		t.Fatalf("MIME data missing expected headers/attachment:\n%s", captured.data)
	}
	if strings.Contains(captured.data, "bcc@example.com") {
		t.Fatal("BCC must not appear in MIME headers")
	}
}

func TestIdempotencyKeyHeaderInjectionAndPathAttachmentGuards(t *testing.T) {
	t.Parallel()

	// 1. CRLF in IdempotencyKey rejected by ValidateMessage and EncodeMIME.
	injected := mailkit.Message{
		From:           mailkit.Addr("sender@example.com"),
		To:             []mailkit.Address{mailkit.Addr("victim@example.com")},
		Subject:        "Hello",
		Text:           "Body",
		IdempotencyKey: "x@example.com>\r\nBcc: attacker@evil.example\r\nX-Pad: x",
	}
	if err := mailkit.ValidateMessage(injected); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("ValidateMessage CRLF IdempotencyKey err=%v, want ErrInvalidMessage", err)
	}
	if _, err := mailkit.EncodeMIME(injected); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("EncodeMIME CRLF IdempotencyKey err=%v, want ErrInvalidMessage", err)
	}

	// Non-CRLF angle bracket breakout also rejected by EncodeMIME.
	angleBreakout := injected
	angleBreakout.IdempotencyKey = "x> <y"
	if _, err := mailkit.EncodeMIME(angleBreakout); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("EncodeMIME angle-bracket IdempotencyKey err=%v, want ErrInvalidMessage", err)
	}

	// 2. Path-only attachment is allowed by ValidateMessage (for REST providers) but rejected by EncodeMIME.
	pathOnly := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Invoice",
		Text:    "Attached",
		Attachments: []mailkit.Attachment{
			{Filename: "invoice.pdf", Path: "https://files.example.com/invoice.pdf"},
		},
	}
	if err := mailkit.ValidateMessage(pathOnly); err != nil {
		t.Fatalf("ValidateMessage should allow URL-backed attachment for REST providers: %v", err)
	}
	if _, err := mailkit.EncodeMIME(pathOnly); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("EncodeMIME path-only attachment err=%v, want ErrInvalidMessage", err)
	}
}

func TestSMTPDefaultEncryptionWithPortAndQuitDropAfter250(t *testing.T) {
	t.Parallel()

	// 1. Omitted Encryption with explicit Port=587 MUST default to STARTTLS (not plaintext).
	val, err := (mailkit.SMTPConfig{
		Host:     "smtp.example.com",
		Port:     587,
		Username: "alice",
		Password: "secret",
	}).Validate()
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if val.Encryption != mailkit.EncryptionSTARTTLS {
		t.Fatalf("omitted Encryption with Port=587 resolved to %q, want %q", val.Encryption, mailkit.EncryptionSTARTTLS)
	}

	// 2. Server closing immediately after DATA 250 OK (causing QUIT EOF) must not fail delivery or trigger failover.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(s string) { _, _ = conn.Write([]byte(s)) }
		write("220 127.0.0.1 ESMTP mock\r\n")
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
			switch {
			case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
				write("250 127.0.0.1\r\n")
			case strings.HasPrefix(upper, "MAIL FROM:") || strings.HasPrefix(upper, "RCPT TO:"):
				write("250 OK\r\n")
			case upper == "DATA":
				write("354 Go ahead\r\n")
				for {
					dl, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if dl == ".\r\n" || dl == ".\n" {
						break
					}
				}
				write("250 OK queued\r\n")
				// Drop connection before QUIT so client.Quit() gets EOF.
				return
			}
		}
	}()

	mailer, err := mailkit.NewSMTPMailer(mailkit.SMTPConfig{
		Host:       "127.0.0.1",
		Port:       ln.Addr().(*net.TCPAddr).Port,
		Encryption: "none",
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}

	backupCalled := false
	fo := mailkit.NewFailoverMailer(nil, mailer, mailkit.MailerFunc(func(context.Context, mailkit.Message) (mailkit.SendResult, error) {
		backupCalled = true
		return mailkit.SendResult{ID: "backup"}, nil
	}))
	res, err := fo.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "No Duplicate",
		Text:    "Hello",
	})
	if err != nil {
		t.Fatalf("FailoverMailer.Send after DATA 250 + QUIT EOF failed: %v", err)
	}
	if res.Provider != "smtp" || backupCalled {
		t.Fatalf("expected primary smtp success without backup failover, got res=%+v backupCalled=%v", res, backupCalled)
	}
}

func TestLaravelEmailFromMessageContentIDAndInvalidMimeGuard(t *testing.T) {
	t.Parallel()

	// 1. Inline attachment ContentID is preserved and emitted as multipart/related Content-Id.
	inlineMsg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Inline Logo",
		HTML:    `<p><img src="cid:logo"></p>`,
		Attachments: []mailkit.Attachment{{
			Filename:    "logo.png",
			ContentType: "image/png",
			ContentID:   "logo",
			Data:        []byte("PNGDATA"),
		}},
	}
	email := mailkit.LaravelEmailFromMessage(inlineMsg)
	if len(email.Attachments) != 1 || email.Attachments[0].ContentID() != "logo" {
		t.Fatalf("expected ContentID=logo preserved, got %+v", email.Attachments)
	}
	rawMIME, err := email.MIME(context.Background())
	if err != nil {
		t.Fatalf("email.MIME failed: %v", err)
	}
	if !strings.Contains(string(rawMIME), "multipart/related") || !strings.Contains(string(rawMIME), "Content-Id: <logo>") {
		t.Fatalf("expected multipart/related + Content-Id in MIME:\n%s", string(rawMIME))
	}

	// 2. Malformed attachment ContentType is rejected by ValidateMessage and never panics in LaravelEmailFromMessage + MIME.
	badMimeMsg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Bad MIME",
		Text:    "Hi",
		Attachments: []mailkit.Attachment{{
			Filename:    "x.txt",
			ContentType: "text/plain; broken",
			Data:        []byte("x"),
		}},
	}
	if err := mailkit.ValidateMessage(badMimeMsg); !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("ValidateMessage bad ContentType err=%v, want ErrInvalidMessage", err)
	}
	safeEmail := mailkit.LaravelEmailFromMessage(badMimeMsg)
	if _, err := safeEmail.MIME(context.Background()); err != nil {
		t.Fatalf("safeEmail.MIME should not panic or fail after fallback normalization: %v", err)
	}

	// 3. Support email rejects mailto: query injection, and NewTemplates preserves LogoURL when Name/AccentColor are empty.
	if _, err := (mailkit.Brand{SupportEmail: "support@example.com?bcc=evil@attacker.com"}).Validate(); !errors.Is(err, mailkit.ErrInvalidBrand) {
		t.Fatalf("expected ErrInvalidBrand for mailto query injection, got %v", err)
	}
	tpl := mailkit.NewTemplates(mailkit.Brand{LogoURL: "https://acme.example.com/logo.png"})
	if tpl.Brand.LogoURL != "https://acme.example.com/logo.png" || tpl.Brand.Name != "App" || tpl.Brand.AccentColor != mailkit.DefaultBrandAccentColor {
		t.Fatalf("NewTemplates unexpectedly dropped Brand fields: %+v", tpl.Brand)
	}
}
