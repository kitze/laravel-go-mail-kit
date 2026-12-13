package mailkit_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	stdmail "net/mail"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.laravel.com/mail"

	mailkit "github.com/kitze/laravel-go-mail-kit"
)

func TestMailgunAcceptedMalformedResponseDoesNotFailover(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/badjson.example.com/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"<partial`))
		case "/v3/toolarge.example.com/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), (4<<20)+64))
		case "/v3/truncated.example.com/messages":
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"1"}`))
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	msg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("user@example.com")},
		Subject: "Order Confirmation",
		Text:    "Thanks!",
	}

	for _, domain := range []string{"badjson.example.com", "toolarge.example.com", "truncated.example.com"} {
		t.Run(domain, func(t *testing.T) {
			t.Parallel()
			mg, err := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
				APIKey:               "key-test",
				Domain:               domain,
				BaseURL:              srv.URL,
				AllowInsecureBaseURL: true,
			})
			if err != nil {
				t.Fatalf("NewMailgunMailer: %v", err)
			}

			var backupCalls atomic.Int32
			backup := mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
				backupCalls.Add(1)
				return mailkit.SendResult{ID: "backup-1", Provider: "backup"}, nil
			})

			fo := mailkit.NewFailoverMailer(logger, mg, backup)
			res, err := fo.Send(context.Background(), msg)
			if !errors.Is(err, mailkit.ErrDeliveryUnknown) {
				t.Fatalf("expected ErrDeliveryUnknown, got res=%+v err=%v", res, err)
			}
			if res.Provider != "mailgun" {
				t.Fatalf("expected partial SendResult with provider=mailgun, got %+v", res)
			}
			if backupCalls.Load() != 0 {
				t.Fatalf("backup mailer must not be called on unknown delivery outcome, called %d times", backupCalls.Load())
			}
		})
	}
}

func TestSMTPAmbiguousDATACloseDoesNotFailoverButExplicitRejectionDoes(t *testing.T) {
	t.Parallel()

	startServer := func(t *testing.T, afterDATA func(conn net.Conn)) int {
		t.Helper()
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
			_, _ = conn.Write([]byte("220 127.0.0.1 ESMTP\r\n"))
			r := bufio.NewReader(conn)
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
				switch {
				case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
					_, _ = conn.Write([]byte("250 127.0.0.1\r\n"))
				case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
					_, _ = conn.Write([]byte("250 OK\r\n"))
				case upper == "DATA":
					_, _ = conn.Write([]byte("354 Go ahead\r\n"))
					for {
						dl, err := r.ReadString('\n')
						if err != nil {
							return
						}
						if dl == ".\r\n" || dl == ".\n" {
							break
						}
					}
					afterDATA(conn)
					return
				default:
					_, _ = conn.Write([]byte("250 OK\r\n"))
				}
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	msg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("user@example.com")},
		Subject: "Hello",
		Text:    "Body",
	}

	t.Run("lost_ack_stops_failover", func(t *testing.T) {
		t.Parallel()
		port := startServer(t, func(conn net.Conn) {
			// Drop connection after consuming full DATA without sending 250 OK.
			_ = conn.Close()
		})
		primary, err := mailkit.NewSMTPMailer(mailkit.SMTPConfig{
			Host:       "127.0.0.1",
			Port:       port,
			Encryption: "none",
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewSMTPMailer: %v", err)
		}
		var backupCalls atomic.Int32
		backup := mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			backupCalls.Add(1)
			return mailkit.SendResult{ID: "backup-ok"}, nil
		})
		fo := mailkit.NewFailoverMailer(logger, primary, backup)
		_, err = fo.Send(context.Background(), msg)
		if !errors.Is(err, mailkit.ErrDeliveryUnknown) {
			t.Fatalf("expected ErrDeliveryUnknown, got %v", err)
		}
		if backupCalls.Load() != 0 {
			t.Fatalf("backup must not be called on ambiguous DATA close, got %d calls", backupCalls.Load())
		}
	})

	t.Run("explicit_550_rejection_fails_over", func(t *testing.T) {
		t.Parallel()
		port := startServer(t, func(conn net.Conn) {
			_, _ = conn.Write([]byte("550 5.7.1 Message rejected\r\n"))
		})
		primary, err := mailkit.NewSMTPMailer(mailkit.SMTPConfig{
			Host:       "127.0.0.1",
			Port:       port,
			Encryption: "none",
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewSMTPMailer: %v", err)
		}
		var backupCalls atomic.Int32
		backup := mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			backupCalls.Add(1)
			return mailkit.SendResult{ID: "backup-ok", Provider: "backup"}, nil
		})
		fo := mailkit.NewFailoverMailer(logger, primary, backup)
		res, err := fo.Send(context.Background(), msg)
		if err != nil || res.ID != "backup-ok" || backupCalls.Load() != 1 {
			t.Fatalf("expected failover to backup on explicit 550, got res=%+v err=%v calls=%d", res, err, backupCalls.Load())
		}
	})
}

func TestFallbackAlertPanicRecoveryAndPartialResult(t *testing.T) {
	t.Parallel()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	primaryErr := errors.New("primary transport down")
	partialRes := mailkit.SendResult{ID: "queued-123", Provider: "custom"}

	cases := []struct {
		name           string
		panicInBuild   bool
		panicInFail    bool
		panicInOnAlert bool
		panicInSend    bool
	}{
		{name: "BuildAlert panics", panicInBuild: true},
		{name: "OnFailure panics", panicInFail: true},
		{name: "OnAlertError panics", panicInFail: true, panicInOnAlert: true},
		{name: "Alert delivery panics", panicInSend: true},
		{name: "All hooks panic", panicInBuild: true, panicInFail: true, panicInOnAlert: true, panicInSend: true},
	}

	for _, tc := range cases {
		t.Run("Transport_"+tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := mailkit.FallbackAlertTransportConfig{
				AlertTransport: &stubLaravelTransport{
					fn: func(_ context.Context, _ *mail.Email) error {
						if tc.panicInSend {
							panic("alert transport panic")
						}
						return errors.New("alert transport fail")
					},
				},
				AlertTo: []mail.Address{mail.Addr("ops@example.com")},
				Logger:  discardLogger,
			}
			if tc.panicInBuild {
				cfg.BuildAlert = func(_ context.Context, _ *mail.Email, _ error) *mail.Email {
					panic("build alert panic")
				}
			}
			if tc.panicInFail {
				cfg.OnFailure = func(_ context.Context, _ *mail.Email, _ error) error {
					panic("on failure panic")
				}
			}
			if tc.panicInOnAlert {
				cfg.OnAlertError = func(_ context.Context, _, _ error) {
					panic("on alert error panic")
				}
			}
			wrapper := mailkit.NewFallbackAlertTransport(&stubLaravelTransport{err: primaryErr}, cfg)
			err := wrapper.Send(context.Background(), &mail.Email{
				From:    mail.Addr("a@example.com"),
				To:      []mail.Address{mail.Addr("b@example.com")},
				Subject: "Hi",
				Text:    "Body",
			})
			if err != primaryErr {
				t.Fatalf("got err=%v, want exact primaryErr %v", err, primaryErr)
			}
		})

		t.Run("Mailer_"+tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := mailkit.FallbackAlertMailerConfig{
				AlertMailer: mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
					if tc.panicInSend {
						panic("alert mailer panic")
					}
					return mailkit.SendResult{}, errors.New("alert mailer fail")
				}),
				AlertTo: []mailkit.Address{mailkit.Addr("ops@example.com")},
				Logger:  discardLogger,
			}
			if tc.panicInBuild {
				cfg.BuildAlert = func(_ context.Context, _ mailkit.Message, _ error) mailkit.Message {
					panic("build alert panic")
				}
			}
			if tc.panicInFail {
				cfg.OnFailure = func(_ context.Context, _ mailkit.Message, _ error) error {
					panic("on failure panic")
				}
			}
			if tc.panicInOnAlert {
				cfg.OnAlertError = func(_ context.Context, _, _ error) {
					panic("on alert error panic")
				}
			}
			wrapper := mailkit.NewFallbackAlertMailer(
				mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
					return partialRes, primaryErr
				}),
				cfg,
			)
			res, err := wrapper.Send(context.Background(), mailkit.Message{
				From:    mailkit.Addr("a@example.com"),
				To:      []mailkit.Address{mailkit.Addr("b@example.com")},
				Subject: "Hi",
				Text:    "Body",
			})
			if err != primaryErr {
				t.Fatalf("got err=%v, want exact primaryErr %v", err, primaryErr)
			}
			if res != partialRes {
				t.Fatalf("primary SendResult was lost: got %+v, want %+v", res, partialRes)
			}
		})
	}
}

func TestFallbackAlertNestedWrappersTerminateRecursion(t *testing.T) {
	t.Parallel()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	errA := errors.New("primary A failed")
	errB := errors.New("primary B failed")

	// Nested FallbackAlertMailer A <-> B with custom BuildAlert generating distinct recipients.
	var callsA, callsB atomic.Int32
	var mailerA, mailerB *mailkit.FallbackAlertMailer

	mailerA = mailkit.NewFallbackAlertMailer(
		mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			if callsA.Add(1) > 5 {
				t.Errorf("unbounded recursion in mailerA")
			}
			return mailkit.SendResult{}, errA
		}),
		mailkit.FallbackAlertMailerConfig{
			Logger: discardLogger,
			BuildAlert: func(_ context.Context, _ mailkit.Message, _ error) mailkit.Message {
				return mailkit.Message{
					From:    mailkit.Addr("ops@example.com"),
					To:      []mailkit.Address{mailkit.Addr("team-b@example.com")},
					Subject: "Alert from A",
					Text:    "A failed",
				}
			},
		},
	)
	mailerB = mailkit.NewFallbackAlertMailer(
		mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
			if callsB.Add(1) > 5 {
				t.Errorf("unbounded recursion in mailerB")
			}
			return mailkit.SendResult{}, errB
		}),
		mailkit.FallbackAlertMailerConfig{
			AlertMailer: mailerA,
			Logger:      discardLogger,
			BuildAlert: func(_ context.Context, _ mailkit.Message, _ error) mailkit.Message {
				return mailkit.Message{
					From:    mailkit.Addr("ops@example.com"),
					To:      []mailkit.Address{mailkit.Addr("team-a@example.com")},
					Subject: "Alert from B",
					Text:    "B failed",
				}
			},
		},
	)
	mailerA.Config.AlertMailer = mailerB

	_, err := mailerA.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("customer@example.com")},
		Subject: "Hello",
		Text:    "Hi",
	})
	if err != errA {
		t.Fatalf("got err=%v, want %v", err, errA)
	}
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Fatalf("expected callsA=1 callsB=1, got A=%d B=%d", callsA.Load(), callsB.Load())
	}

	// Nested FallbackAlertTransport A <-> B.
	var tCallsA, tCallsB atomic.Int32
	var transA, transB *mailkit.FallbackAlertTransport
	transA = mailkit.NewFallbackAlertTransport(&stubLaravelTransport{
		fn: func(_ context.Context, _ *mail.Email) error {
			if tCallsA.Add(1) > 5 {
				t.Errorf("unbounded recursion in transA")
			}
			return errA
		},
	}, mailkit.FallbackAlertTransportConfig{
		Logger: discardLogger,
		BuildAlert: func(_ context.Context, _ *mail.Email, _ error) *mail.Email {
			return &mail.Email{From: mail.Addr("ops@example.com"), To: []mail.Address{mail.Addr("b@example.com")}, Subject: "A", Text: "A"}
		},
	})
	transB = mailkit.NewFallbackAlertTransport(&stubLaravelTransport{
		fn: func(_ context.Context, _ *mail.Email) error {
			if tCallsB.Add(1) > 5 {
				t.Errorf("unbounded recursion in transB")
			}
			return errB
		},
	}, mailkit.FallbackAlertTransportConfig{
		AlertTransport: transA,
		Logger:         discardLogger,
		BuildAlert: func(_ context.Context, _ *mail.Email, _ error) *mail.Email {
			return &mail.Email{From: mail.Addr("ops@example.com"), To: []mail.Address{mail.Addr("a@example.com")}, Subject: "B", Text: "B"}
		},
	})
	transA.Config.AlertTransport = transB

	err = transA.Send(context.Background(), &mail.Email{
		From: mail.Addr("sender@example.com"), To: []mail.Address{mail.Addr("customer@example.com")}, Subject: "Hi", Text: "Hi",
	})
	if err != errA {
		t.Fatalf("got err=%v, want %v", err, errA)
	}
	if tCallsA.Load() != 1 || tCallsB.Load() != 1 {
		t.Fatalf("expected tCallsA=1 tCallsB=1, got A=%d B=%d", tCallsA.Load(), tCallsB.Load())
	}
}

func TestFallbackAlertTimeoutBoundsAllContexts(t *testing.T) {
	t.Parallel()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	primaryErr := errors.New("smtp down")

	runCase := func(t *testing.T, parentCtx context.Context, alertTimeout time.Duration, maxElapsed time.Duration) {
		t.Helper()
		var observedDeadline bool
		start := time.Now()
		wrapper := mailkit.NewFallbackAlertMailer(
			mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
				return mailkit.SendResult{}, primaryErr
			}),
			mailkit.FallbackAlertMailerConfig{
				AlertTimeout: alertTimeout,
				Logger:       discardLogger,
				OnFailure: func(ctx context.Context, _ mailkit.Message, _ error) error {
					_, observedDeadline = ctx.Deadline()
					<-ctx.Done()
					return ctx.Err()
				},
			},
		)
		_, err := wrapper.Send(parentCtx, mailkit.Message{
			From: mailkit.Addr("a@example.com"), To: []mailkit.Address{mailkit.Addr("b@example.com")}, Subject: "x", Text: "y",
		})
		elapsed := time.Since(start)
		if err != primaryErr {
			t.Fatalf("got err=%v, want %v", err, primaryErr)
		}
		if !observedDeadline {
			t.Fatal("expected alert context to have a deadline")
		}
		if elapsed > maxElapsed {
			t.Fatalf("alert took %v, expected <= %v", elapsed, maxElapsed)
		}
	}

	t.Run("background_context_bounded_by_AlertTimeout", func(t *testing.T) {
		t.Parallel()
		runCase(t, context.Background(), 40*time.Millisecond, 500*time.Millisecond)
	})

	t.Run("shorter_parent_deadline_preserved", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		runCase(t, ctx, 2*time.Second, 500*time.Millisecond)
	})

	t.Run("expired_parent_deadline_gets_fresh_AlertTimeout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		runCase(t, ctx, 40*time.Millisecond, 500*time.Millisecond)
	})
}

func TestFailoverPreCanceledContextInvokesZeroMailers(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var calls atomic.Int32
	succeeding := mailkit.MailerFunc(func(_ context.Context, _ mailkit.Message) (mailkit.SendResult, error) {
		calls.Add(1)
		return mailkit.SendResult{ID: "should-not-run"}, nil
	})
	fo := mailkit.NewFailoverMailer(logger, succeeding, mailkit.NewLogMailer(logger))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := fo.Send(ctx, mailkit.Message{
		From: mailkit.Addr("a@example.com"), To: []mailkit.Address{mailkit.Addr("b@example.com")}, Subject: "x", Text: "y",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 mailer invocations for pre-canceled context, got %d", calls.Load())
	}
}

func TestMailgunInlineCustomContentIDAndTrailingQueryRejected(t *testing.T) {
	t.Parallel()

	// Trailing empty query "?" must be rejected by Validate().
	badCfg := mailkit.MailgunConfig{
		APIKey:  "key-1",
		Domain:  "mg.example.com",
		BaseURL: "https://api.mailgun.net?",
	}
	if _, err := badCfg.Validate(); !errors.Is(err, mailkit.ErrInvalidConfig) {
		t.Fatalf("BaseURL ending in '?' should fail with ErrInvalidConfig, got %v", err)
	}

	// Custom ContentID differing from Filename must be emitted as the Mailgun inline part filename.
	var mu sync.Mutex
	var inlineField, inlineFilename, inlineContentType, htmlField string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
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
			mu.Lock()
			if part.FormName() == "html" {
				htmlField = string(raw)
			}
			if part.FileName() != "" {
				inlineField = part.FormName()
				inlineFilename = part.FileName()
				inlineContentType = part.Header.Get("Content-Type")
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"<ok@mg.example.com>","message":"Queued."}`))
	}))
	t.Cleanup(srv.Close)

	mg, err := mailkit.NewMailgunMailer(mailkit.MailgunConfig{
		APIKey:               "key-1",
		Domain:               "mg.example.com",
		BaseURL:              srv.URL,
		AllowInsecureBaseURL: true,
	})
	if err != nil {
		t.Fatalf("NewMailgunMailer: %v", err)
	}
	_, err = mg.Send(context.Background(), mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Inline CID",
		HTML:    `<p><img src="cid:company-logo"></p>`,
		Attachments: []mailkit.Attachment{
			{
				Filename:    "logo.png",
				ContentType: "image/png",
				ContentID:   "company-logo",
				Data:        []byte{0x89, 'P', 'N', 'G'},
			},
		},
	})
	if err != nil {
		t.Fatalf("MailgunMailer.Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if inlineField != "inline" || inlineFilename != "company-logo" || inlineContentType != "image/png" {
		t.Fatalf("inline part = (field=%q filename=%q ct=%q), want (inline, company-logo, image/png)", inlineField, inlineFilename, inlineContentType)
	}
	if !strings.Contains(htmlField, "cid:"+inlineFilename) {
		t.Fatalf("HTML %q does not match inline filename %q", htmlField, inlineFilename)
	}
}

func TestAttachmentPrecedenceAndCheckedLaravelConversion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	msg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Attachments",
		HTML:    `<p><img src="cid:logo-cid"><img src="cid:remote-cid"></p>`,
		Attachments: []mailkit.Attachment{
			// Data-only regular
			{Filename: "data.txt", ContentType: "text/plain", Data: []byte("inline-bytes")},
			// Path-only regular
			{Filename: "remote.pdf", ContentType: "application/pdf", Path: "https://example.com/remote.pdf"},
			// Combined Data + Path regular -> must prefer Data
			{Filename: "both.txt", ContentType: "text/plain", Data: []byte("preferred-data"), Path: "https://example.com/ignored.txt"},
			// Combined Data + Path inline -> must prefer Data and preserve ContentID
			{Filename: "logo.png", ContentType: "image/png", ContentID: "logo-cid", Data: []byte("png-data"), Path: "https://example.com/ignored.png"},
			// Path-only inline -> must use Path and preserve ContentID
			{Filename: "remote.png", ContentType: "image/png", ContentID: "remote-cid", Path: "https://example.com/remote.png"},
		},
	}

	email, err := mailkit.LaravelEmailFromMessageChecked(msg)
	if err != nil {
		t.Fatalf("LaravelEmailFromMessageChecked: %v", err)
	}
	if len(email.Attachments) != 5 {
		t.Fatalf("expected 5 attachments, got %d", len(email.Attachments))
	}

	// Verify Data-only
	if got, err := email.Attachments[0].Read(ctx); err != nil || string(got) != "inline-bytes" || email.Attachments[0].URL() != "" {
		t.Fatalf("att[0] data-only = (%q, url=%q, err=%v)", got, email.Attachments[0].URL(), err)
	}
	// Verify Path-only
	if email.Attachments[1].URL() != "https://example.com/remote.pdf" {
		t.Fatalf("att[1] path-only url = %q", email.Attachments[1].URL())
	}
	// Verify Combined regular prefers Data
	if got, err := email.Attachments[2].Read(ctx); err != nil || string(got) != "preferred-data" || email.Attachments[2].URL() != "" {
		t.Fatalf("att[2] combined regular should prefer Data: got=(%q, url=%q, err=%v)", got, email.Attachments[2].URL(), err)
	}
	// Verify Combined inline prefers Data AND preserves ContentID
	if got, err := email.Attachments[3].Read(ctx); err != nil || string(got) != "png-data" || email.Attachments[3].URL() != "" || email.Attachments[3].ContentID() != "logo-cid" {
		t.Fatalf("att[3] combined inline: got=(%q, url=%q, cid=%q, err=%v)", got, email.Attachments[3].URL(), email.Attachments[3].ContentID(), err)
	}
	// Verify Path-only inline uses Path AND preserves ContentID
	if email.Attachments[4].URL() != "https://example.com/remote.png" || email.Attachments[4].ContentID() != "remote-cid" {
		t.Fatalf("att[4] path-only inline: url=%q cid=%q", email.Attachments[4].URL(), email.Attachments[4].ContentID())
	}
}

func TestMemoryInboxDeduplicatesIDsAndAllowsIndependentAccess(t *testing.T) {
	t.Parallel()

	inbox := mailkit.NewMemoryInbox(20)
	baseMsg := mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "First",
		Text:    "one",
	}

	// Repeated explicit IdempotencyKey gets deterministic unique IDs.
	m1 := baseMsg
	m1.IdempotencyKey = "dup-key"
	r1 := inbox.Record(m1)

	m2 := baseMsg
	m2.Subject = "Second"
	m2.IdempotencyKey = "dup-key"
	r2 := inbox.Record(m2)

	if r1.ID != "dup-key" || r2.ID == r1.ID || r2.ID != "dup-key-2" {
		t.Fatalf("expected unique IDs dup-key and dup-key-2, got r1=%q r2=%q", r1.ID, r2.ID)
	}

	// Explicit "preview-1" must not collide with auto-generated sequence ID.
	m3 := baseMsg
	m3.Subject = "Explicit preview-1"
	m3.IdempotencyKey = "preview-1"
	r3 := inbox.Record(m3)

	m4 := baseMsg
	m4.Subject = "Auto generated"
	r4 := inbox.Record(m4)

	if r3.ID != "preview-1" || r4.ID == "preview-1" {
		t.Fatalf("generated ID collided with explicit preview-1: r3=%q r4=%q", r3.ID, r4.ID)
	}

	// Independent retrieval and deletion of each retained record.
	got1, ok1 := inbox.Get(r1.ID)
	got2, ok2 := inbox.Get(r2.ID)
	if !ok1 || !ok2 || got1.Subject != "First" || got2.Subject != "Second" {
		t.Fatalf("independent Get failed: got1=%+v(%v) got2=%+v(%v)", got1, ok1, got2, ok2)
	}
	if !inbox.Delete(r1.ID) {
		t.Fatalf("Delete(%q) failed", r1.ID)
	}
	if _, ok := inbox.Get(r1.ID); ok {
		t.Fatalf("r1 should be deleted")
	}
	if still, ok := inbox.Get(r2.ID); !ok || still.Subject != "Second" {
		t.Fatalf("deleting r1 affected r2: (%+v, %v)", still, ok)
	}
}

func TestMIMEHeaderFoldingAndMessageIDDotAtom(t *testing.T) {
	t.Parallel()

	// Message-ID dot-atom validation table.
	idCases := []struct {
		key   string
		valid bool
	}{
		{"invoice.123", true},
		{"550e8400-e29b-41d4-a716-446655440000", true},
		{".leading", false},
		{"trailing.", false},
		{"invoice..123", false},
		{".", false},
	}
	for _, tc := range idCases {
		_, err := mailkit.EncodeMIME(mailkit.Message{
			From:           mailkit.Addr("sender@example.com"),
			To:             []mailkit.Address{mailkit.Addr("to@example.com")},
			Subject:        "Test",
			Text:           "Body",
			IdempotencyKey: tc.key,
		})
		if tc.valid && err != nil {
			t.Fatalf("IdempotencyKey %q should be valid, got %v", tc.key, err)
		}
		if !tc.valid && !errors.Is(err, mailkit.ErrInvalidMessage) {
			t.Fatalf("IdempotencyKey %q should fail with ErrInvalidMessage, got %v", tc.key, err)
		}
	}

	// Long ASCII subject, long Unicode subject, long recipient list, long custom header.
	var recipients []mailkit.Address
	for i := range 45 {
		recipients = append(recipients, mailkit.Addr(fmt.Sprintf("recipient-%02d@example.com", i), fmt.Sprintf("Recipient %02d", i)))
	}
	longASCIISubject := strings.TrimSpace(strings.Repeat("Quarterly billing statement summary ", 35))
	longCustomHeader := strings.TrimSpace(strings.Repeat("trace-segment-alpha ", 60))

	raw, err := mailkit.EncodeMIME(mailkit.Message{
		From:    mailkit.Addr("sender@example.com", "Sender Name"),
		To:      recipients,
		Subject: longASCIISubject,
		Text:    "Body",
		Headers: map[string]string{"X-Long-Trace": longCustomHeader},
	})
	if err != nil {
		t.Fatalf("EncodeMIME long headers: %v", err)
	}

	headerBlock, _, found := strings.Cut(string(raw), "\r\n\r\n")
	if !found {
		t.Fatal("MIME missing header/body separator")
	}
	for line := range strings.SplitSeq(headerBlock, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("MIME header line exceeds 998 bytes (%d): %q", len(line), line[:80])
		}
	}

	parsed, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage: %v", err)
	}
	if parsed.Header.Get("Subject") != longASCIISubject {
		t.Fatalf("unfolded ASCII subject mismatch:\ngot:  %q\nwant: %q", parsed.Header.Get("Subject"), longASCIISubject)
	}
	if parsed.Header.Get("X-Long-Trace") != longCustomHeader {
		t.Fatalf("unfolded custom header mismatch")
	}
	parsedTo, err := parsed.Header.AddressList("To")
	if err != nil || len(parsedTo) != len(recipients) {
		t.Fatalf("AddressList(To) len=%d err=%v, want %d", len(parsedTo), err, len(recipients))
	}

	// Long Unicode subject.
	longUnicodeSubject := strings.Repeat("日本語メール件名テスト ", 40)
	rawUni, err := mailkit.EncodeMIME(mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: longUnicodeSubject,
		Text:    "Body",
	})
	if err != nil {
		t.Fatalf("EncodeMIME long unicode subject: %v", err)
	}
	uniHeaders, _, _ := strings.Cut(string(rawUni), "\r\n\r\n")
	for line := range strings.SplitSeq(uniHeaders, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("Unicode MIME header line exceeds 998 bytes (%d)", len(line))
		}
	}
	parsedUni, err := stdmail.ReadMessage(bytes.NewReader(rawUni))
	if err != nil {
		t.Fatalf("ReadMessage unicode: %v", err)
	}
	dec := new(mime.WordDecoder)
	decodedSubj, err := dec.DecodeHeader(parsedUni.Header.Get("Subject"))
	if err != nil || decodedSubj != longUnicodeSubject {
		t.Fatalf("decoded unicode subject mismatch (err=%v): got %q, want %q", err, decodedSubj, longUnicodeSubject)
	}

	// Unbreakable token > 998 bytes must be rejected with ErrInvalidMessage.
	_, err = mailkit.EncodeMIME(mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: strings.Repeat("x", 1050),
		Text:    "Body",
	})
	if !errors.Is(err, mailkit.ErrInvalidMessage) {
		t.Fatalf("expected ErrInvalidMessage for unbreakable >998-byte header, got %v", err)
	}
}

func TestSMTPCancellationPreservesContextError(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	enteredMailFrom := make(chan struct{}, 1)
	doneServer := make(chan struct{})
	t.Cleanup(func() { close(doneServer) })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("220 127.0.0.1 ESMTP\r\n"))
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
			if strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO") {
				_, _ = conn.Write([]byte("250 127.0.0.1\r\n"))
			} else if strings.HasPrefix(upper, "MAIL FROM:") {
				select {
				case enteredMailFrom <- struct{}{}:
				default:
				}
				// Stall indefinitely until test finishes or client closes.
				<-doneServer
				return
			}
		}
	}()

	mailer, err := mailkit.NewSMTPMailer(mailkit.SMTPConfig{
		Host:       "127.0.0.1",
		Port:       ln.Addr().(*net.TCPAddr).Port,
		Encryption: "none",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-enteredMailFrom
		cancel()
	}()

	start := time.Now()
	_, err = mailer.Send(ctx, mailkit.Message{
		From:    mailkit.Addr("sender@example.com"),
		To:      []mailkit.Address{mailkit.Addr("to@example.com")},
		Subject: "Stall",
		Text:    "Body",
	})
	if time.Since(start) > 2*time.Second {
		t.Fatalf("SMTP cancel took too long: %v", time.Since(start))
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled), got %v", err)
	}
}

func TestPreviewUIRawControlsAndErrorHandlingMarkup(t *testing.T) {
	t.Parallel()

	html := mailkit.RenderInboxHTML("/_mail", []mailkit.CapturedMessage{
		{
			ID:         "msg-1",
			From:       "sender@example.com",
			To:         []string{"to@example.com"},
			Subject:    "First",
			HTML:       "<p>Hi</p>",
			Text:       "Hi",
			ReceivedAt: 1700000000,
		},
	})

	for _, want := range []string{
		`id="error-banner"`,
		`function requestJSON(url, options)`,
		`rawHTML.href = API_BASE + "/" + encodedId;`,
		`rawText.href = API_BASE + "/" + encodedId + "/text";`,
		`showError("Failed to delete message: " + err.message)`,
		`showError("Failed to clear messages: " + err.message)`,
		`showError("Failed to load messages: " + err.message)`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("RenderInboxHTML missing %q", want)
		}
	}
}

func TestChangelogFilteredPreheaderCountsAndOmittedReleaseDate(t *testing.T) {
	t.Parallel()

	tmpl := mailkit.NewTemplates(mailkit.Brand{Name: "Acme"})
	out, err := tmpl.Changelog(mailkit.ChangelogData{
		Version:       "2.1.0",
		ReleaseDate:   "   ",
		MajorFeatures: []string{"Fast search", "", "   "},
		BugFixes:      []string{"\t", "Fix crash", "Fix leak", " "},
	})
	if err != nil {
		t.Fatalf("Changelog render: %v", err)
	}
	wantPreheader := "Acme v2.1.0 Release — 1 new features and 2 bug fixes"
	if !strings.Contains(out.HTML, wantPreheader) {
		t.Fatalf("HTML preheader missing %q:\n%s", wantPreheader, out.HTML)
	}
	wantIntro := "We're excited to announce version 2.1.0. Here's what's new:"
	if !strings.Contains(out.Text, wantIntro) || !strings.Contains(stdhtml.UnescapeString(out.HTML), wantIntro) {
		t.Fatalf("expected clean intro %q without empty date phrase;\ntext=%s\nhtml=%s", wantIntro, out.Text, out.HTML)
	}
	if strings.Contains(out.Text, "on .") || strings.Contains(out.HTML, "on .") {
		t.Fatalf("found broken empty date phrase 'on .' in output")
	}
}
