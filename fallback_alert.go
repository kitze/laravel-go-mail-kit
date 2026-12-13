package mailkit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"

	"go.laravel.com/mail"
)

const (
	// DefaultAlertSubjectPrefix is prepended to ops failure alert email subjects.
	DefaultAlertSubjectPrefix = "[Email delivery failed] "
	// DefaultAlertTimeout bounds alert delivery when the primary send timed out.
	DefaultAlertTimeout = 10 * time.Second
)

// FallbackAlertTransportConfig configures FallbackAlertTransport.
type FallbackAlertTransportConfig struct {
	// AlertTransport is an optional fallback mail.Transport used exclusively to
	// notify ops when Primary fails. It is NEVER used to resend the customer email
	// and NEVER hides the primary error.
	AlertTransport mail.Transport
	// AlertFrom is the sender address for ops alert emails.
	// When zero, the failed email's From address is reused.
	AlertFrom mail.Address
	// AlertTo lists the ops recipient(s) notified via AlertTransport on failure.
	// Any recipient that was already a recipient of the failed email is skipped
	// automatically to prevent recursive alert loops.
	AlertTo []mail.Address
	// SubjectPrefix is prepended to the default ops alert subject
	// (defaults to DefaultAlertSubjectPrefix).
	SubjectPrefix string
	// BuildAlert optionally constructs a custom ops alert *mail.Email when Primary fails.
	// Returning nil suppresses sending via AlertTransport for that failure.
	BuildAlert func(ctx context.Context, failed *mail.Email, primaryErr error) *mail.Email
	// OnFailure is an optional ops notification callback (for example, Discord,
	// Slack, PagerDuty, or metrics) invoked whenever Primary.Send fails.
	// Any error returned by OnFailure is logged and passed to OnAlertError,
	// never replacing the original primary error.
	OnFailure func(ctx context.Context, failed *mail.Email, primaryErr error) error
	// OnAlertError is optionally invoked if OnFailure or AlertTransport.Send fails.
	OnAlertError func(ctx context.Context, primaryErr, alertErr error)
	// AlertTimeout bounds alert dispatch processing (default DefaultAlertTimeout).
	// Callbacks and alert transports should cooperate with context cancellation.
	AlertTimeout time.Duration
	// Logger overrides the logger used for delivery and alert error logging
	// (defaults to slog.Default()).
	Logger *slog.Logger
}

// FallbackAlertTransport wraps a primary go.laravel.com/mail.Transport and notifies
// ops via OnFailure and/or AlertTransport whenever primary delivery fails.
//
// FallbackAlertTransport ALWAYS propagates the original primary error unchanged:
// it never swallows primary failures and never hides or replaces the primary error
// when alerting also fails.
type FallbackAlertTransport struct {
	Primary mail.Transport
	Config  FallbackAlertTransportConfig
}

// NewFallbackAlertTransport wraps primary with failure-alerting hooks/transport.
func NewFallbackAlertTransport(primary mail.Transport, cfg FallbackAlertTransportConfig) *FallbackAlertTransport {
	return &FallbackAlertTransport{
		Primary: primary,
		Config:  cfg,
	}
}

// Send delivers email through Primary. If Primary fails, ops alerting is attempted
// and the original primary error is ALWAYS returned unchanged.
func (t *FallbackAlertTransport) Send(ctx context.Context, email *mail.Email) error {
	if t == nil || t.Primary == nil {
		return fmt.Errorf("%w: FallbackAlertTransport has nil Primary transport", ErrInvalidConfig)
	}
	primaryErr := t.Primary.Send(ctx, email)
	if primaryErr == nil {
		return nil
	}
	if isAlertDispatch(ctx) {
		return primaryErr
	}

	logger := cmp.Or(t.Config.Logger, slog.Default())
	subject := ""
	if email != nil {
		subject = email.Subject
	}
	logger.ErrorContext(ctx, "mailkit: primary email transport failed",
		"subject", subject,
		"error", primaryErr,
	)

	alertCtx, cancel := deriveAlertContext(ctx, t.Config.AlertTimeout)
	defer cancel()
	alertCtx = withAlertDispatch(alertCtx)

	if t.Config.OnFailure != nil {
		if alertErr := safeInvoke(func() error {
			return t.Config.OnFailure(alertCtx, email, primaryErr)
		}); alertErr != nil {
			logger.ErrorContext(alertCtx, "mailkit: failure alert callback failed",
				"primary_error", primaryErr,
				"alert_error", alertErr,
			)
			invokeOnAlertError(logger, alertCtx, t.Config.OnAlertError, primaryErr, alertErr)
		}
	}

	if t.Config.AlertTransport != nil {
		var alertEmail *mail.Email
		if buildErr := safeInvoke(func() error {
			alertEmail = t.buildAlertEmail(alertCtx, email, primaryErr)
			return nil
		}); buildErr != nil {
			logger.ErrorContext(alertCtx, "mailkit: fallback alert builder failed",
				"primary_error", primaryErr,
				"alert_error", buildErr,
			)
			invokeOnAlertError(logger, alertCtx, t.Config.OnAlertError, primaryErr, buildErr)
		} else if alertEmail != nil {
			if alertErr := safeInvoke(func() error {
				return t.Config.AlertTransport.Send(alertCtx, alertEmail)
			}); alertErr != nil {
				logger.ErrorContext(alertCtx, "mailkit: fallback alert transport failed",
					"primary_error", primaryErr,
					"alert_error", alertErr,
				)
				invokeOnAlertError(logger, alertCtx, t.Config.OnAlertError, primaryErr, alertErr)
			}
		}
	}

	return primaryErr
}

func (t *FallbackAlertTransport) buildAlertEmail(ctx context.Context, failed *mail.Email, primaryErr error) *mail.Email {
	if t.Config.BuildAlert != nil {
		return t.Config.BuildAlert(ctx, failed, primaryErr)
	}
	if len(t.Config.AlertTo) == 0 {
		return nil
	}

	var failedRecipients []string
	var fromAddr mail.Address
	var origFrom, origSubject, origHTML, origText string
	if failed != nil {
		for _, a := range failed.To {
			failedRecipients = append(failedRecipients, a.Email)
		}
		for _, a := range failed.CC {
			failedRecipients = append(failedRecipients, a.Email)
		}
		for _, a := range failed.BCC {
			failedRecipients = append(failedRecipients, a.Email)
		}
		fromAddr = failed.From
		origFrom = failed.From.String()
		origSubject = failed.Subject
		origHTML = failed.HTML
		origText = failed.Text
	}

	targets := filterLoopSafeLaravelRecipients(t.Config.AlertTo, failedRecipients)
	if len(targets) == 0 {
		return nil
	}

	if strings.TrimSpace(t.Config.AlertFrom.Email) != "" {
		fromAddr = t.Config.AlertFrom
	}

	prefix := t.Config.SubjectPrefix
	if prefix == "" {
		prefix = DefaultAlertSubjectPrefix
	}
	alertHTML, alertText := renderFailureAlertBodies(strings.Join(failedRecipients, ", "), origFrom, origSubject, primaryErr, origHTML, origText)

	return &mail.Email{
		From:    fromAddr,
		To:      targets,
		Subject: sanitizeAlertSubject(prefix + origSubject),
		HTML:    alertHTML,
		Text:    alertText,
	}
}

// FallbackAlertMailerConfig configures FallbackAlertMailer.
type FallbackAlertMailerConfig struct {
	// AlertMailer is an optional fallback Mailer used exclusively to notify ops
	// when Primary fails. It is NEVER used to resend to the original recipient
	// and NEVER hides the primary error.
	AlertMailer Mailer
	// AlertFrom is the sender address for ops alert emails.
	// When zero, the failed message's From address is reused.
	AlertFrom Address
	// AlertTo lists the ops recipient(s) notified via AlertMailer on failure.
	// Any recipient already present on the failed message is skipped to prevent loops.
	AlertTo []Address
	// SubjectPrefix is prepended to the default ops alert subject
	// (defaults to DefaultAlertSubjectPrefix).
	SubjectPrefix string
	// BuildAlert optionally constructs a custom ops alert Message when Primary fails.
	// Returning a Message with no recipients suppresses sending via AlertMailer.
	BuildAlert func(ctx context.Context, failed Message, primaryErr error) Message
	// OnFailure is an optional ops notification callback invoked whenever Primary.Send fails.
	OnFailure func(ctx context.Context, failed Message, primaryErr error) error
	// OnAlertError is optionally invoked if OnFailure or AlertMailer.Send fails.
	OnAlertError func(ctx context.Context, primaryErr, alertErr error)
	// AlertTimeout bounds alert dispatch processing (default DefaultAlertTimeout).
	// Callbacks and alert transports should cooperate with context cancellation.
	AlertTimeout time.Duration
	// Logger overrides the logger used for failure and alert error logging.
	Logger *slog.Logger
}

// FallbackAlertMailer wraps a primary mailkit.Mailer and notifies ops via
// OnFailure and/or AlertMailer whenever primary delivery fails.
//
// FallbackAlertMailer ALWAYS returns the original primary error unchanged:
// it never swallows primary failures and never masks them with alert errors.
type FallbackAlertMailer struct {
	Primary Mailer
	Config  FallbackAlertMailerConfig
}

// NewFallbackAlertMailer wraps primary with ops failure-alerting hooks/mailer.
func NewFallbackAlertMailer(primary Mailer, cfg FallbackAlertMailerConfig) *FallbackAlertMailer {
	return &FallbackAlertMailer{
		Primary: primary,
		Config:  cfg,
	}
}

// Transport adapts m to go.laravel.com/mail.Transport.
func (m *FallbackAlertMailer) Transport() *LaravelTransportAdapter {
	return NewLaravelTransport(m)
}

// Send delivers msg through Primary. If Primary fails, ops alerting is attempted
// and the original primary error is ALWAYS returned unchanged.
func (m *FallbackAlertMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	if m == nil || m.Primary == nil {
		return SendResult{}, fmt.Errorf("%w: FallbackAlertMailer has nil Primary mailer", ErrInvalidConfig)
	}
	res, primaryErr := m.Primary.Send(ctx, msg)
	if primaryErr == nil {
		return res, nil
	}
	if isAlertDispatch(ctx) {
		return res, primaryErr
	}

	logger := cmp.Or(m.Config.Logger, slog.Default())
	logger.ErrorContext(ctx, "mailkit: primary mailer failed",
		"subject", msg.Subject,
		"error", primaryErr,
	)

	alertCtx, cancel := deriveAlertContext(ctx, m.Config.AlertTimeout)
	defer cancel()
	alertCtx = withAlertDispatch(alertCtx)

	if m.Config.OnFailure != nil {
		if alertErr := safeInvoke(func() error {
			return m.Config.OnFailure(alertCtx, msg, primaryErr)
		}); alertErr != nil {
			logger.ErrorContext(alertCtx, "mailkit: failure alert callback failed",
				"primary_error", primaryErr,
				"alert_error", alertErr,
			)
			invokeOnAlertError(logger, alertCtx, m.Config.OnAlertError, primaryErr, alertErr)
		}
	}

	if m.Config.AlertMailer != nil {
		var alertMsg Message
		var ok bool
		if buildErr := safeInvoke(func() error {
			alertMsg, ok = m.buildAlertMessage(alertCtx, msg, primaryErr)
			return nil
		}); buildErr != nil {
			logger.ErrorContext(alertCtx, "mailkit: fallback alert builder failed",
				"primary_error", primaryErr,
				"alert_error", buildErr,
			)
			invokeOnAlertError(logger, alertCtx, m.Config.OnAlertError, primaryErr, buildErr)
		} else if ok {
			if alertErr := safeInvoke(func() error {
				_, err := m.Config.AlertMailer.Send(alertCtx, alertMsg)
				return err
			}); alertErr != nil {
				logger.ErrorContext(alertCtx, "mailkit: fallback alert mailer failed",
					"primary_error", primaryErr,
					"alert_error", alertErr,
				)
				invokeOnAlertError(logger, alertCtx, m.Config.OnAlertError, primaryErr, alertErr)
			}
		}
	}

	return res, primaryErr
}

func (m *FallbackAlertMailer) buildAlertMessage(ctx context.Context, failed Message, primaryErr error) (Message, bool) {
	if m.Config.BuildAlert != nil {
		custom := m.Config.BuildAlert(ctx, failed, primaryErr)
		if len(custom.AllRecipients()) == 0 {
			return Message{}, false
		}
		return custom, true
	}
	if len(m.Config.AlertTo) == 0 {
		return Message{}, false
	}

	failedAddrs := failed.AllRecipients()
	failedEmails := make([]string, 0, len(failedAddrs))
	for _, a := range failedAddrs {
		failedEmails = append(failedEmails, a.Email)
	}
	targets := filterLoopSafeRecipients(m.Config.AlertTo, failedEmails)
	if len(targets) == 0 {
		return Message{}, false
	}

	fromAddr := failed.From
	if !m.Config.AlertFrom.IsZero() {
		fromAddr = m.Config.AlertFrom
	}

	prefix := m.Config.SubjectPrefix
	if prefix == "" {
		prefix = DefaultAlertSubjectPrefix
	}
	alertHTML, alertText := renderFailureAlertBodies(strings.Join(failedEmails, ", "), failed.From.String(), failed.Subject, primaryErr, failed.HTML, failed.Text)

	return Message{
		From:    fromAddr,
		To:      targets,
		Subject: sanitizeAlertSubject(prefix + failed.Subject),
		HTML:    alertHTML,
		Text:    alertText,
	}, true
}

type alertDispatchKey struct{}

func withAlertDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, alertDispatchKey{}, true)
}

func isAlertDispatch(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(alertDispatchKey{}).(bool)
	return v
}

func invokeOnAlertError(logger *slog.Logger, ctx context.Context, fn func(context.Context, error, error), primaryErr, alertErr error) {
	if fn == nil {
		return
	}
	if panicErr := safeInvoke(func() error {
		fn(ctx, primaryErr, alertErr)
		return nil
	}); panicErr != nil {
		logger.ErrorContext(ctx, "mailkit: OnAlertError callback panicked",
			"primary_error", primaryErr,
			"alert_error", alertErr,
			"callback_error", panicErr,
		)
	}
}

func deriveAlertContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultAlertTimeout
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func safeInvoke(fn func() error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("mailkit: alert panic recovered: %v", rec)
		}
	}()
	return fn()
}

func filterLoopSafeRecipients(alertTo []Address, failedEmails []string) []Address {
	out := make([]Address, 0, len(alertTo))
	for _, target := range alertTo {
		if target.IsZero() || matchesAnyEmail(target.Email, failedEmails) {
			continue
		}
		out = append(out, target)
	}
	return out
}

func filterLoopSafeLaravelRecipients(alertTo []mail.Address, failedEmails []string) []mail.Address {
	out := make([]mail.Address, 0, len(alertTo))
	for _, target := range alertTo {
		if strings.TrimSpace(target.Email) == "" || matchesAnyEmail(target.Email, failedEmails) {
			continue
		}
		out = append(out, target)
	}
	return out
}

func matchesAnyEmail(candidate string, existing []string) bool {
	c := strings.TrimSpace(candidate)
	for _, e := range existing {
		if strings.EqualFold(c, strings.TrimSpace(e)) {
			return true
		}
	}
	return false
}

func sanitizeAlertSubject(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(s))
}

func renderFailureAlertBodies(to, from, subject string, primaryErr error, origHTML, origText string) (string, string) {
	errMsg := ""
	if primaryErr != nil {
		errMsg = primaryErr.Error()
	}
	var hb strings.Builder
	hb.WriteString("<p><strong>Email delivery failed.</strong></p>")
	hb.WriteString("<p><strong>Original to:</strong> " + html.EscapeString(to) + "</p>")
	hb.WriteString("<p><strong>Original from:</strong> " + html.EscapeString(from) + "</p>")
	hb.WriteString("<p><strong>Original subject:</strong> " + html.EscapeString(subject) + "</p>")
	hb.WriteString("<p><strong>Error:</strong> " + html.EscapeString(errMsg) + "</p>")
	if strings.TrimSpace(origHTML) != "" {
		hb.WriteString("<hr />" + origHTML)
	} else if strings.TrimSpace(origText) != "" {
		hb.WriteString("<hr /><pre>" + html.EscapeString(origText) + "</pre>")
	}

	var tb strings.Builder
	tb.WriteString("Email delivery failed.\n")
	tb.WriteString("Original to: " + to + "\n")
	tb.WriteString("Original from: " + from + "\n")
	tb.WriteString("Original subject: " + subject + "\n")
	tb.WriteString("Error: " + errMsg + "\n")
	if strings.TrimSpace(origText) != "" {
		tb.WriteString("\n---\n" + origText)
	}

	return hb.String(), tb.String()
}

var (
	_ mail.Transport = (*FallbackAlertTransport)(nil)
	_ Mailer         = (*FallbackAlertMailer)(nil)
)
