package mailkit

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"go.laravel.com/config"
	"go.laravel.com/mail"
)

// DefaultBrandAccentColor is the default CTA button hex color for email templates.
const DefaultBrandAccentColor = "#111827"

// Brand holds reusable visual and footer identity settings for email templates.
type Brand struct {
	Name         string `json:"name"`
	AccentColor  string `json:"accentColor"`
	LogoURL      string `json:"logoUrl,omitempty"`
	SupportEmail string `json:"supportEmail,omitempty"`
	AppURL       string `json:"appUrl,omitempty"`
	FooterText   string `json:"footerText,omitempty"`
}

// DefaultBrand returns a Brand with sensible defaults.
func DefaultBrand() Brand {
	return Brand{
		Name:        "App",
		AccentColor: DefaultBrandAccentColor,
	}
}

// BrandFromConfig constructs a Brand from MailKit Config with fallbacks to
// Laravel's application config (APP_NAME, APP_URL, MAIL_LOGO_URL).
func BrandFromConfig(cfg Config, appCfg *config.Config) Brand {
	b := DefaultBrand()

	name := strings.TrimSpace(cfg.BrandName)
	if name == "" && appCfg != nil {
		name = strings.TrimSpace(appCfg.App.Name)
	}
	if name != "" {
		b.Name = name
	}

	if accent := strings.TrimSpace(cfg.BrandAccentColor); accent != "" {
		b.AccentColor = accent
	}

	logo := strings.TrimSpace(cfg.BrandLogoURL)
	if logo == "" && appCfg != nil {
		logo = strings.TrimSpace(appCfg.Mail.LogoURL)
	}
	b.LogoURL = logo

	b.SupportEmail = strings.TrimSpace(cfg.BrandSupportEmail)

	appURL := strings.TrimSpace(cfg.BrandAppURL)
	if appURL == "" && appCfg != nil {
		appURL = strings.TrimSpace(appCfg.App.URL)
	}
	b.AppURL = appURL

	b.FooterText = strings.TrimSpace(cfg.BrandFooterText)
	return b
}

// Validate checks and normalizes all Brand fields, rejecting unsafe URLs,
// invalid hex colors, and malformed support addresses.
func (b Brand) Validate() (Brand, error) {
	out := b
	out.Name = strings.TrimSpace(out.Name)
	if out.Name == "" {
		out.Name = "App"
	}
	accent := strings.TrimSpace(out.AccentColor)
	if accent == "" {
		accent = DefaultBrandAccentColor
	}
	validAccent, err := ValidateAccentColor(accent)
	if err != nil {
		return Brand{}, err
	}
	out.AccentColor = validAccent

	if rawLogo := strings.TrimSpace(out.LogoURL); rawLogo != "" {
		validLogo, err := ValidateHTTPURL(rawLogo, "logo_url")
		if err != nil {
			return Brand{}, err
		}
		out.LogoURL = validLogo
	} else {
		out.LogoURL = ""
	}

	if rawApp := strings.TrimSpace(out.AppURL); rawApp != "" {
		validApp, err := ValidateHTTPURL(rawApp, "app_url")
		if err != nil {
			return Brand{}, err
		}
		out.AppURL = validApp
	} else {
		out.AppURL = ""
	}

	if rawSupport := strings.TrimSpace(out.SupportEmail); rawSupport != "" {
		validSupport, err := validateSupportEmail(rawSupport)
		if err != nil {
			return Brand{}, err
		}
		out.SupportEmail = validSupport
	} else {
		out.SupportEmail = ""
	}

	out.FooterText = strings.TrimSpace(out.FooterText)
	return out, nil
}

// ValidateHTTPURL ensures raw is a safe http:// or https:// URL with a host and
// no control characters or whitespace.
func ValidateHTTPURL(raw, label string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be empty", ErrInvalidTemplateURL, label)
	}
	if strings.ContainsFunc(trimmed, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return "", fmt.Errorf("%w: %s must not contain control characters or whitespace", ErrInvalidTemplateURL, label)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid %s: %v", ErrInvalidTemplateURL, label, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: %s scheme %q is not allowed; only http:// and https:// URLs are permitted", ErrInvalidTemplateURL, label, parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("%w: %s must include a host", ErrInvalidTemplateURL, label)
	}
	return parsed.String(), nil
}

// ValidateAccentColor validates a CSS hex color (#RGB, #RRGGBB, or #RRGGBBAA).
func ValidateAccentColor(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "#") {
		return "", fmt.Errorf("%w: invalid accent color %q; expected hex like #111827", ErrInvalidBrand, trimmed)
	}
	hex := trimmed[1:]
	if len(hex) != 3 && len(hex) != 6 && len(hex) != 8 {
		return "", fmt.Errorf("%w: invalid accent color %q; expected #RGB, #RRGGBB, or #RRGGBBAA", ErrInvalidBrand, trimmed)
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", fmt.Errorf("%w: invalid hex digit in accent color %q", ErrInvalidBrand, trimmed)
		}
	}
	return trimmed, nil
}

func validateSupportEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune(`<>\"':?#&%,`, r)
	}) {
		return "", fmt.Errorf("%w: invalid support email %q", ErrInvalidBrand, trimmed)
	}
	local, domain, ok := strings.Cut(trimmed, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return "", fmt.Errorf("%w: invalid support email %q", ErrInvalidBrand, trimmed)
	}
	return trimmed, nil
}

func sanitizeSubject(input string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, input)
	return strings.Join(strings.Fields(cleaned), " ")
}

// RenderedEmail holds the rendered subject, HTML body, and plain-text body.
// It implements go.laravel.com/mail.Mailable so it can be passed directly to
// mail.To(user).Send(ctx, rendered).
type RenderedEmail struct {
	Subject string `json:"subject"`
	HTML    string `json:"html"`
	Text    string `json:"text"`
}

// Build implements go.laravel.com/mail.Mailable.
func (r RenderedEmail) Build(_ context.Context) mail.Message {
	return mail.Message{
		Subject: r.Subject,
		HTML:    r.HTML,
		Text:    r.Text,
	}
}

// ToMessage converts r into a mailkit.Message addressed from sender to recipients.
func (r RenderedEmail) ToMessage(from Address, to ...Address) Message {
	return Message{
		From:    from,
		To:      slices.Clone(to),
		Subject: r.Subject,
		HTML:    r.HTML,
		Text:    r.Text,
	}
}

// Templates renders responsive inline-styled HTML and plain-text transactional emails.
type Templates struct {
	Brand Brand
}

// NewTemplates returns a Templates renderer using brand, filling default Name and AccentColor if empty.
func NewTemplates(brand Brand) *Templates {
	if strings.TrimSpace(brand.Name) == "" {
		brand.Name = DefaultBrand().Name
	}
	if strings.TrimSpace(brand.AccentColor) == "" {
		brand.AccentColor = DefaultBrandAccentColor
	}
	return &Templates{Brand: brand}
}

// WelcomeData configures the Welcome transactional email template.
type WelcomeData struct {
	UserName string
	CTAText  string
	CTAURL   string
}

// VerifyEmailData configures the VerifyEmail transactional email template.
type VerifyEmailData struct {
	UserName  string
	VerifyURL string
	ExpiresIn string
}

// ResetPasswordData configures the ResetPassword transactional email template.
type ResetPasswordData struct {
	UserName  string
	ResetURL  string
	ExpiresIn string
}

// MagicLinkData configures the MagicLink sign-in email template.
type MagicLinkData struct {
	UserName  string
	SignInURL string
	ExpiresIn string
	IPAddress string
	UserAgent string
}

// NotificationData configures the GenericNotification email template.
type NotificationData struct {
	Subject    string
	Preheader  string
	Heading    string
	Greeting   string
	IntroLines []string
	OutroLines []string
	ActionText string
	ActionURL  string
	SafetyNote string
}

// ContactSubmissionData configures the ContactSubmission notification email template.
type ContactSubmissionData struct {
	SenderName  string
	SenderEmail string
	Subject     string
	Message     string
	Metadata    map[string]string
	SubmittedAt string
}

// ChangeEmailData configures the ChangeEmail confirmation template.
type ChangeEmailData struct {
	UserName   string
	NewEmail   string
	ConfirmURL string
}

// ChangelogData configures the Changelog release notes template.
type ChangelogData struct {
	Version       string
	ReleaseDate   string
	Title         string
	UserName      string
	MajorFeatures []string
	BugFixes      []string
	CTAText       string
	CTAURL        string
	ShowBetaBadge bool
}

type layoutModel struct {
	BrandName    string
	AccentColor  template.CSS
	LogoURL      string
	SupportEmail string
	AppURL       string
	FooterText   string
	Preheader    string
	Heading      string
	ShowBeta     bool
	Greeting     string
	Paragraphs   []string
	MutedNote    string
	Sections     []templateSection
	Details      []detailRow
	MessageBox   string
	CTA          *ctaModel
	OutroLines   []string
	SafetyNote   string
}

type templateSection struct {
	Title string
	Items []string
}

type detailRow struct {
	Label string
	Value string
}

type ctaModel struct {
	Label       string
	URL         string
	AccentColor template.CSS
}

var emailLayoutTmpl = template.Must(template.New("mailkit_layout").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>{{.BrandName}}</title>
</head>
<body style="margin:0;padding:32px 12px;background-color:#f9fafb;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#111827;">
  {{- if .Preheader}}
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;color:transparent;">{{.Preheader}}</div>
  {{- end}}
  <div style="max-width:560px;margin:0 auto;background-color:#ffffff;border:1px solid #e5e7eb;border-radius:12px;padding:32px;">
    <div style="text-align:center;margin:0 0 24px;">
      {{- if .LogoURL}}
        {{- if .AppURL}}
        <a href="{{.AppURL}}" style="text-decoration:none;"><img src="{{.LogoURL}}" alt="{{.BrandName}}" style="max-height:40px;max-width:180px;display:inline-block;border:0;" /></a>
        {{- else}}
        <img src="{{.LogoURL}}" alt="{{.BrandName}}" style="max-height:40px;max-width:180px;display:inline-block;border:0;" />
        {{- end}}
      {{- else if .AppURL}}
      <a href="{{.AppURL}}" style="color:#111827;font-size:18px;font-weight:700;text-decoration:none;">{{.BrandName}}</a>
      {{- else}}
      <span style="color:#111827;font-size:18px;font-weight:700;">{{.BrandName}}</span>
      {{- end}}
    </div>
    <h1 style="margin:0 0 20px;font-size:24px;font-weight:700;line-height:1.3;text-align:center;color:#111827;">{{.Heading}}{{if .ShowBeta}} <span style="background-color:#ef4444;border-radius:9999px;color:#ffffff;font-size:11px;font-weight:700;letter-spacing:0.04em;margin-left:8px;padding:3px 9px;vertical-align:middle;">BETA</span>{{end}}</h1>
    {{- if .Greeting}}
    <p style="margin:0 0 14px;font-size:15px;line-height:24px;color:#374151;">{{.Greeting}}</p>
    {{- end}}
    {{- range .Paragraphs}}
    <p style="margin:0 0 14px;font-size:15px;line-height:24px;color:#374151;">{{.}}</p>
    {{- end}}
    {{- if .MutedNote}}
    <p style="margin:0 0 14px;font-size:14px;line-height:22px;color:#6b7280;">{{.MutedNote}}</p>
    {{- end}}
    {{- if .Details}}
    <table role="presentation" cellpadding="0" cellspacing="0" style="width:100%;margin:16px 0 20px;border-collapse:collapse;background-color:#f9fafb;border:1px solid #e5e7eb;border-radius:8px;">
      {{- range .Details}}
      <tr>
        <td style="padding:10px 14px;border-bottom:1px solid #e5e7eb;font-size:13px;font-weight:600;color:#4b5563;width:140px;vertical-align:top;">{{.Label}}</td>
        <td style="padding:10px 14px;border-bottom:1px solid #e5e7eb;font-size:14px;color:#111827;vertical-align:top;word-break:break-word;">{{.Value}}</td>
      </tr>
      {{- end}}
    </table>
    {{- end}}
    {{- if .MessageBox}}
    <div style="margin:16px 0 20px;padding:16px;background-color:#f9fafb;border:1px solid #e5e7eb;border-radius:8px;font-size:14px;line-height:22px;color:#1f2937;white-space:pre-wrap;">{{.MessageBox}}</div>
    {{- end}}
    {{- range .Sections}}
    <h2 style="margin:24px 0 12px;padding:0 0 6px;border-bottom:2px solid #f3f4f6;font-size:18px;font-weight:700;color:#1f2937;">{{.Title}}</h2>
    <ul style="margin:0 0 16px;padding:0 0 0 22px;color:#374151;">
      {{- range .Items}}
      <li style="margin:8px 0;font-size:15px;line-height:24px;">{{.}}</li>
      {{- end}}
    </ul>
    {{- end}}
    {{- if .CTA}}
    <div style="margin:28px 0;text-align:center;">
      <a href="{{.CTA.URL}}" style="display:inline-block;background-color:{{.CTA.AccentColor}};color:#ffffff;font-size:14px;font-weight:600;line-height:1;padding:14px 26px;border-radius:8px;text-decoration:none;">{{.CTA.Label}}</a>
    </div>
    <p style="margin:20px 0 6px;font-size:13px;line-height:20px;color:#525f7f;">If you cannot click the link, copy and paste this URL into your browser:</p>
    <p style="margin:0 0 20px;font-size:13px;line-height:20px;color:#525f7f;word-break:break-all;"><a href="{{.CTA.URL}}" style="color:#525f7f;text-decoration:underline;">{{.CTA.URL}}</a></p>
    {{- end}}
    {{- range .OutroLines}}
    <p style="margin:0 0 14px;font-size:14px;line-height:22px;color:#4b5563;">{{.}}</p>
    {{- end}}
    <hr style="margin:26px 0 20px;border:0;border-top:1px solid #e5e7eb;" />
    <div style="text-align:center;">
      {{- if .SafetyNote}}
      <p style="margin:0 0 12px;font-size:12px;line-height:20px;color:#6b7280;">{{.SafetyNote}}</p>
      {{- end}}
      {{- if .FooterText}}
      <p style="margin:0 0 8px;font-size:12px;line-height:20px;color:#6b7280;">{{.FooterText}}</p>
      {{- end}}
      {{- if or .SupportEmail .AppURL}}
      <p style="margin:0;font-size:12px;line-height:20px;color:#6b7280;">
        {{- if .SupportEmail}}Questions? Contact <a href="mailto:{{.SupportEmail}}" style="color:#4b5563;text-decoration:underline;">{{.SupportEmail}}</a>{{end}}
        {{- if and .SupportEmail .AppURL}} &middot; {{end}}
        {{- if .AppURL}}<a href="{{.AppURL}}" style="color:#4b5563;text-decoration:underline;">{{.BrandName}}</a>{{end}}
      </p>
      {{- end}}
    </div>
  </div>
</body>
</html>`))

func (t *Templates) render(subject string, m layoutModel) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	m.BrandName = brand.Name
	m.AccentColor = template.CSS(brand.AccentColor)
	m.LogoURL = brand.LogoURL
	m.SupportEmail = brand.SupportEmail
	m.AppURL = brand.AppURL
	m.FooterText = brand.FooterText
	if m.CTA != nil {
		m.CTA.AccentColor = template.CSS(brand.AccentColor)
	}

	var htmlBuf bytes.Buffer
	if err := emailLayoutTmpl.Execute(&htmlBuf, m); err != nil {
		return RenderedEmail{}, fmt.Errorf("mailkit: render HTML template: %w", err)
	}

	var text strings.Builder
	if m.Heading != "" {
		if m.ShowBeta {
			fmt.Fprintf(&text, "%s [BETA]\n\n", m.Heading)
		} else {
			fmt.Fprintf(&text, "%s\n\n", m.Heading)
		}
	}
	if m.Greeting != "" {
		fmt.Fprintf(&text, "%s\n\n", m.Greeting)
	}
	for _, p := range m.Paragraphs {
		fmt.Fprintf(&text, "%s\n\n", p)
	}
	if m.MutedNote != "" {
		fmt.Fprintf(&text, "%s\n\n", m.MutedNote)
	}
	if len(m.Details) > 0 {
		for _, d := range m.Details {
			fmt.Fprintf(&text, "%s: %s\n", d.Label, d.Value)
		}
		text.WriteString("\n")
	}
	if m.MessageBox != "" {
		fmt.Fprintf(&text, "%s\n\n", m.MessageBox)
	}
	for _, s := range m.Sections {
		fmt.Fprintf(&text, "%s:\n", s.Title)
		for _, item := range s.Items {
			fmt.Fprintf(&text, "- %s\n", item)
		}
		text.WriteString("\n")
	}
	if m.CTA != nil {
		fmt.Fprintf(&text, "%s: %s\n\n", m.CTA.Label, m.CTA.URL)
	}
	for _, line := range m.OutroLines {
		fmt.Fprintf(&text, "%s\n\n", line)
	}
	if m.SafetyNote != "" {
		fmt.Fprintf(&text, "---\n%s\n", m.SafetyNote)
	}
	if brand.FooterText != "" {
		fmt.Fprintf(&text, "\n%s\n", brand.FooterText)
	}
	if brand.SupportEmail != "" {
		fmt.Fprintf(&text, "\nSupport: %s\n", brand.SupportEmail)
	}
	if brand.AppURL != "" {
		fmt.Fprintf(&text, "%s: %s\n", brand.Name, brand.AppURL)
	}

	return RenderedEmail{
		Subject: sanitizeSubject(subject),
		HTML:    htmlBuf.String(),
		Text:    strings.TrimRight(text.String(), "\n") + "\n",
	}, nil
}

// Welcome renders an onboarding welcome email.
func (t *Templates) Welcome(data WelcomeData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	var cta *ctaModel
	if rawURL := strings.TrimSpace(data.CTAURL); rawURL != "" {
		validURL, err := ValidateHTTPURL(rawURL, "cta_url")
		if err != nil {
			return RenderedEmail{}, err
		}
		label := strings.TrimSpace(data.CTAText)
		if label == "" {
			label = "Get Started"
		}
		cta = &ctaModel{Label: label, URL: validURL}
	}
	name := strings.TrimSpace(data.UserName)
	if name == "" {
		name = "there"
	}

	return t.render(fmt.Sprintf("Welcome to %s!", brand.Name), layoutModel{
		Preheader: fmt.Sprintf("Welcome aboard, %s!", name),
		Heading:   fmt.Sprintf("Welcome to %s!", brand.Name),
		Greeting:  fmt.Sprintf("Hello %s,", name),
		Paragraphs: []string{
			fmt.Sprintf("We're glad to have you here. Explore %s and reach out anytime if you have questions.", brand.Name),
		},
		CTA:        cta,
		SafetyNote: fmt.Sprintf("You received this email because you signed up for %s.", brand.Name),
	})
}

// VerifyEmail renders an email address verification message.
func (t *Templates) VerifyEmail(data VerifyEmailData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	verifyURL, err := ValidateHTTPURL(data.VerifyURL, "verify_url")
	if err != nil {
		return RenderedEmail{}, err
	}
	var greeting string
	if name := strings.TrimSpace(data.UserName); name != "" {
		greeting = fmt.Sprintf("Hello %s,", name)
	}
	var muted string
	if exp := strings.TrimSpace(data.ExpiresIn); exp != "" {
		muted = fmt.Sprintf("This verification link will expire in %s.", exp)
	}

	return t.render(fmt.Sprintf("Verify your email address — %s", brand.Name), layoutModel{
		Preheader: fmt.Sprintf("Verify your email address for %s.", brand.Name),
		Heading:   "Verify Your Email Address",
		Greeting:  greeting,
		Paragraphs: []string{
			fmt.Sprintf("Please confirm your email address to finish setting up your %s account.", brand.Name),
		},
		MutedNote:  muted,
		CTA:        &ctaModel{Label: "Verify Email", URL: verifyURL},
		SafetyNote: "If you didn't create an account, you can safely ignore this email.",
	})
}

// ResetPassword renders a password reset message.
func (t *Templates) ResetPassword(data ResetPasswordData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	resetURL, err := ValidateHTTPURL(data.ResetURL, "reset_url")
	if err != nil {
		return RenderedEmail{}, err
	}
	var greeting string
	if name := strings.TrimSpace(data.UserName); name != "" {
		greeting = fmt.Sprintf("Hello %s,", name)
	}
	var muted string
	if exp := strings.TrimSpace(data.ExpiresIn); exp != "" {
		muted = fmt.Sprintf("This password reset link will expire in %s.", exp)
	}

	return t.render(fmt.Sprintf("Reset your password — %s", brand.Name), layoutModel{
		Preheader: fmt.Sprintf("Reset your %s password.", brand.Name),
		Heading:   "Reset Your Password",
		Greeting:  greeting,
		Paragraphs: []string{
			"We received a request to reset the password for your account. Use the button below to choose a new password:",
		},
		MutedNote:  muted,
		CTA:        &ctaModel{Label: "Reset Password", URL: resetURL},
		SafetyNote: "If you didn't request a password reset, you can safely ignore this email. Your password will not be changed.",
	})
}

// MagicLink renders a passwordless sign-in link email.
func (t *Templates) MagicLink(data MagicLinkData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	signInURL, err := ValidateHTTPURL(data.SignInURL, "sign_in_url")
	if err != nil {
		return RenderedEmail{}, err
	}
	var greeting string
	if name := strings.TrimSpace(data.UserName); name != "" {
		greeting = fmt.Sprintf("Hello %s,", name)
	}
	var muted string
	if exp := strings.TrimSpace(data.ExpiresIn); exp != "" {
		muted = fmt.Sprintf("This sign-in link is single-use and expires in %s.", exp)
	}
	var details []detailRow
	if ip := strings.TrimSpace(data.IPAddress); ip != "" {
		details = append(details, detailRow{Label: "Requested From", Value: ip})
	}
	if ua := strings.TrimSpace(data.UserAgent); ua != "" {
		details = append(details, detailRow{Label: "Device", Value: ua})
	}

	return t.render(fmt.Sprintf("Sign in to %s", brand.Name), layoutModel{
		Preheader: fmt.Sprintf("Your one-time sign-in link for %s.", brand.Name),
		Heading:   fmt.Sprintf("Sign in to %s", brand.Name),
		Greeting:  greeting,
		Paragraphs: []string{
			fmt.Sprintf("Click the button below to sign in to your %s account without a password:", brand.Name),
		},
		MutedNote:  muted,
		Details:    details,
		CTA:        &ctaModel{Label: "Sign In", URL: signInURL},
		SafetyNote: "If you didn't request this sign-in link, you can safely ignore this email.",
	})
}

// GenericNotification renders a flexible transactional notification email.
func (t *Templates) GenericNotification(data NotificationData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	var cta *ctaModel
	if rawURL := strings.TrimSpace(data.ActionURL); rawURL != "" {
		validURL, err := ValidateHTTPURL(rawURL, "action_url")
		if err != nil {
			return RenderedEmail{}, err
		}
		label := strings.TrimSpace(data.ActionText)
		if label == "" {
			label = "View Details"
		}
		cta = &ctaModel{Label: label, URL: validURL}
	}

	subject := strings.TrimSpace(data.Subject)
	if subject == "" {
		subject = strings.TrimSpace(data.Heading)
	}
	if subject == "" {
		subject = fmt.Sprintf("Notification from %s", brand.Name)
	}
	heading := strings.TrimSpace(data.Heading)
	if heading == "" {
		heading = subject
	}
	preheader := strings.TrimSpace(data.Preheader)
	if preheader == "" {
		preheader = subject
	}

	return t.render(subject, layoutModel{
		Preheader:  preheader,
		Heading:    heading,
		Greeting:   strings.TrimSpace(data.Greeting),
		Paragraphs: nonEmptyLines(data.IntroLines),
		CTA:        cta,
		OutroLines: nonEmptyLines(data.OutroLines),
		SafetyNote: strings.TrimSpace(data.SafetyNote),
	})
}

// ContactSubmission renders an inbound contact form submission email.
func (t *Templates) ContactSubmission(data ContactSubmissionData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}

	senderName := strings.TrimSpace(data.SenderName)
	if senderName == "" {
		senderName = "Visitor"
	}
	senderEmail := strings.TrimSpace(data.SenderEmail)
	topic := strings.TrimSpace(data.Subject)

	subject := fmt.Sprintf("New contact submission — %s", brand.Name)
	if topic != "" {
		subject = fmt.Sprintf("Contact: %s — %s", topic, brand.Name)
	}

	details := []detailRow{
		{Label: "From", Value: senderName},
	}
	if senderEmail != "" {
		details = append(details, detailRow{Label: "Email", Value: senderEmail})
	}
	if topic != "" {
		details = append(details, detailRow{Label: "Subject", Value: topic})
	}
	if ts := strings.TrimSpace(data.SubmittedAt); ts != "" {
		details = append(details, detailRow{Label: "Submitted", Value: ts})
	}
	for _, k := range slices.Sorted(maps.Keys(data.Metadata)) {
		if v := strings.TrimSpace(data.Metadata[k]); v != "" {
			details = append(details, detailRow{Label: k, Value: v})
		}
	}

	return t.render(subject, layoutModel{
		Preheader: fmt.Sprintf("New message from %s via %s.", senderName, brand.Name),
		Heading:   "New Contact Submission",
		Paragraphs: []string{
			fmt.Sprintf("You received a new contact form submission on %s.", brand.Name),
		},
		Details:    details,
		MessageBox: strings.TrimSpace(data.Message),
		SafetyNote: fmt.Sprintf("Delivered by %s contact form.", brand.Name),
	})
}

// ChangeEmail renders a confirmation email for updating an account email address.
func (t *Templates) ChangeEmail(data ChangeEmailData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	confirmURL, err := ValidateHTTPURL(data.ConfirmURL, "confirm_url")
	if err != nil {
		return RenderedEmail{}, err
	}
	var greeting string
	if name := strings.TrimSpace(data.UserName); name != "" {
		greeting = fmt.Sprintf("Hello %s,", name)
	}
	para := "You recently requested to change the email address associated with your account."
	if ne := strings.TrimSpace(data.NewEmail); ne != "" {
		para = fmt.Sprintf("You recently requested to change the email address associated with your account to %s.", ne)
	}

	return t.render(fmt.Sprintf("Confirm your new email address — %s", brand.Name), layoutModel{
		Preheader: fmt.Sprintf("Confirm your new email address for %s.", brand.Name),
		Heading:   "Confirm Your New Email Address",
		Greeting:  greeting,
		Paragraphs: []string{
			para,
			"Click the button below to confirm this change:",
		},
		CTA:        &ctaModel{Label: "Confirm New Email", URL: confirmURL},
		SafetyNote: "If you didn't request this change, you can safely ignore this email. Your email address will not be updated.",
	})
}

// Changelog renders product release notes with feature and bug fix sections.
func (t *Templates) Changelog(data ChangelogData) (RenderedEmail, error) {
	brand, err := t.Brand.Validate()
	if err != nil {
		return RenderedEmail{}, err
	}
	var cta *ctaModel
	if rawURL := strings.TrimSpace(data.CTAURL); rawURL != "" {
		validURL, err := ValidateHTTPURL(rawURL, "cta_url")
		if err != nil {
			return RenderedEmail{}, err
		}
		label := strings.TrimSpace(data.CTAText)
		if label == "" {
			label = "View Full Changelog"
		}
		cta = &ctaModel{Label: label, URL: validURL}
	}

	version := strings.TrimSpace(data.Version)
	releaseDate := strings.TrimSpace(data.ReleaseDate)
	title := strings.TrimSpace(data.Title)

	subject := fmt.Sprintf("%s v%s Release Notes", brand.Name, version)
	heading := fmt.Sprintf("%s v%s", brand.Name, version)
	if title != "" {
		subject = fmt.Sprintf("%s v%s: %s", brand.Name, version, title)
		heading = title
	}

	var greeting string
	if name := strings.TrimSpace(data.UserName); name != "" {
		greeting = fmt.Sprintf("Hello %s,", name)
	}

	feats := nonEmptyLines(data.MajorFeatures)
	fixes := nonEmptyLines(data.BugFixes)
	var sections []templateSection
	if len(feats) > 0 {
		sections = append(sections, templateSection{Title: "New Features", Items: feats})
	}
	if len(fixes) > 0 {
		sections = append(sections, templateSection{Title: "Bug Fixes", Items: fixes})
	}

	intro := fmt.Sprintf("We're excited to announce version %s. Here's what's new:", version)
	if releaseDate != "" {
		intro = fmt.Sprintf("We're excited to announce version %s on %s. Here's what's new:", version, releaseDate)
	}

	return t.render(subject, layoutModel{
		Preheader: fmt.Sprintf("%s v%s Release — %d new features and %d bug fixes",
			brand.Name, version, len(feats), len(fixes)),
		Heading:    heading,
		ShowBeta:   data.ShowBetaBadge,
		Greeting:   greeting,
		Paragraphs: []string{intro},
		Sections:   sections,
		CTA:        cta,
		SafetyNote: fmt.Sprintf("Thank you for using %s.", brand.Name),
	})
}

func nonEmptyLines(lines []string) []string {
	var out []string
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

var _ mail.Mailable = RenderedEmail{}
