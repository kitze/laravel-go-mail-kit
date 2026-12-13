// Package mailkit provides a unified Mailer interface, SMTP/log/failover/memory
// mailers, a strict non-production /_mail dev preview inbox, responsive
// HTML/plain-text transactional email templates, and go.laravel.com/mail bridges.
package mailkit

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	stdmail "net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"go.laravel.com/mail"
)

// Common validation and delivery errors returned by mailkit.
var (
	ErrInvalidConfig      = errors.New("mailkit: invalid configuration")
	ErrInvalidEncryption  = errors.New("mailkit: invalid SMTP encryption mode")
	ErrInvalidSender      = errors.New("mailkit: invalid sender address")
	ErrInvalidRecipient   = errors.New("mailkit: invalid recipient address")
	ErrInvalidMessage     = errors.New("mailkit: invalid email message")
	ErrInvalidTemplateURL = errors.New("mailkit: invalid template URL")
	ErrInvalidBrand       = errors.New("mailkit: invalid brand configuration")
	ErrNoMailers          = errors.New("mailkit: failover mailer has no configured mailers")
	ErrDeliveryUnknown    = errors.New("mailkit: delivery outcome unknown")
)

// Address represents an email address with an optional display name.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Addr constructs an Address from email and an optional display name.
func Addr(email string, name ...string) Address {
	var display string
	if len(name) > 0 {
		display = name[0]
	}
	return Address{
		Name:  strings.TrimSpace(display),
		Email: strings.TrimSpace(email),
	}
}

// ParseAddress parses a bare email ("user@example.com") or RFC 5322 display
// address (`"Alice" <user@example.com>` / `Alice <user@example.com>`).
func ParseAddress(raw string) Address {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Address{}
	}
	if parsed, err := stdmail.ParseAddress(trimmed); err == nil {
		return Address{
			Name:  strings.TrimSpace(parsed.Name),
			Email: strings.TrimSpace(parsed.Address),
		}
	}
	if lt, gt := strings.LastIndex(trimmed, "<"), strings.LastIndex(trimmed, ">"); lt >= 0 && gt == len(trimmed)-1 && lt < gt {
		email := strings.TrimSpace(trimmed[lt+1 : gt])
		if email != "" && !strings.ContainsAny(email, "<>") {
			name := strings.TrimSpace(strings.Trim(strings.TrimSpace(trimmed[:lt]), `"`))
			return Address{Name: name, Email: email}
		}
	}
	return Address{Email: trimmed}
}

// NormalizeFrom normalizes a sender address and optional display name into an Address.
//
// address may be a bare email ("hello@example.com") or an RFC 5322 display-name
// address (`"My App" <hello@example.com>` or `My App <hello@example.com>`).
// If address already embeds a display name, that embedded name is preserved;
// otherwise name is used (with surrounding whitespace and double quotes trimmed).
// If address contains no email, NormalizeFrom returns the zero Address.
func NormalizeFrom(address, name string) Address {
	parsed := ParseAddress(address)
	if parsed.IsZero() {
		return Address{}
	}
	parsed.Name = cleanDisplayName(parsed.Name)
	if parsed.Name == "" {
		parsed.Name = cleanDisplayName(name)
	}
	return parsed
}

// FormatFrom normalizes address and name via NormalizeFrom and returns the
// RFC 5322 formatted header string, or "" when no email address is present.
func FormatFrom(address, name string) string {
	addr := NormalizeFrom(address, name)
	if addr.IsZero() {
		return ""
	}
	return addr.String()
}

// ResolveFrom resolves an explicit sender Address against fallback defaultAddress
// and defaultName strings, normalizing embedded `"Display Name <email>"` values
// in either input.
func ResolveFrom(explicit Address, defaultAddress, defaultName string) Address {
	if !explicit.IsZero() {
		return NormalizeFrom(explicit.Email, explicit.Name)
	}
	return NormalizeFrom(defaultAddress, defaultName)
}

func cleanDisplayName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	return trimmed
}

// String formats the address for RFC 5322 email headers.
func (a Address) String() string {
	email := strings.TrimSpace(a.Email)
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return email
	}
	return (&stdmail.Address{Name: name, Address: email}).String()
}

// IsZero reports whether the address has no email set.
func (a Address) IsZero() bool {
	return strings.TrimSpace(a.Email) == ""
}

// Validate checks that the address is a valid email without control characters.
func (a Address) Validate(role string) error {
	email := strings.TrimSpace(a.Email)
	if email == "" {
		return fmt.Errorf("%w: %s email must not be empty", roleError(role), role)
	}
	if hasControlChars(email) {
		return fmt.Errorf("%w: %s email contains control characters", roleError(role), role)
	}
	parsed, err := stdmail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return fmt.Errorf("%w: %s address %q is not a valid email address", roleError(role), role, email)
	}
	if hasHeaderBreak(a.Name) {
		return fmt.Errorf("%w: %s name contains invalid control characters", roleError(role), role)
	}
	return nil
}

func roleError(role string) error {
	if role == "sender" || role == "from" {
		return ErrInvalidSender
	}
	return ErrInvalidRecipient
}

// Attachment represents a file or inline image attached to a Message.
type Attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"contentType,omitempty"`
	Data        []byte `json:"data,omitempty"`
	ContentID   string `json:"contentId,omitempty"`
	Path        string `json:"path,omitempty"`
}

// EffectiveContentType returns ContentType or infers it from Filename.
func (a Attachment) EffectiveContentType() string {
	if ct := strings.TrimSpace(a.ContentType); ct != "" {
		return ct
	}
	if extIdx := strings.LastIndex(a.Filename, "."); extIdx >= 0 {
		if inferred := mime.TypeByExtension(a.Filename[extIdx:]); inferred != "" {
			return inferred
		}
	}
	return "application/octet-stream"
}

// Message describes an outbound transactional email.
type Message struct {
	From           Address           `json:"from"`
	To             []Address         `json:"to"`
	CC             []Address         `json:"cc,omitempty"`
	BCC            []Address         `json:"bcc,omitempty"`
	ReplyTo        []Address         `json:"replyTo,omitempty"`
	Subject        string            `json:"subject"`
	HTML           string            `json:"html,omitempty"`
	Text           string            `json:"text,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
	Attachments    []Attachment      `json:"attachments,omitempty"`
	IdempotencyKey string            `json:"idempotencyKey,omitempty"`
}

// AllRecipients returns To, CC, and BCC concatenated in order.
func (m Message) AllRecipients() []Address {
	out := make([]Address, 0, len(m.To)+len(m.CC)+len(m.BCC))
	out = append(out, m.To...)
	out = append(out, m.CC...)
	out = append(out, m.BCC...)
	return out
}

// SendResult describes the provider response for a delivered email.
type SendResult struct {
	ID       string    `json:"id,omitempty"`
	Provider string    `json:"provider,omitempty"`
	Skipped  bool      `json:"skipped,omitempty"`
	SentAt   time.Time `json:"sentAt"`
}

// Mailer delivers outbound email Messages.
type Mailer interface {
	Send(ctx context.Context, msg Message) (SendResult, error)
}

// MailerFunc adapts a function to the Mailer interface.
type MailerFunc func(ctx context.Context, msg Message) (SendResult, error)

// Send invokes f(ctx, msg).
func (f MailerFunc) Send(ctx context.Context, msg Message) (SendResult, error) {
	return f(ctx, msg)
}

// ValidateMessage verifies addresses, headers, and bodies on msg before sending.
func ValidateMessage(msg Message) error {
	if err := msg.From.Validate("sender"); err != nil {
		return err
	}
	recipients := msg.AllRecipients()
	if len(recipients) == 0 {
		return fmt.Errorf("%w: email must have at least one recipient (to, cc, or bcc)", ErrInvalidRecipient)
	}
	for _, addr := range recipients {
		if err := addr.Validate("recipient"); err != nil {
			return err
		}
	}
	for _, addr := range msg.ReplyTo {
		if err := addr.Validate("reply-to"); err != nil {
			return err
		}
	}
	if hasHeaderBreak(msg.Subject) {
		return fmt.Errorf("%w: subject contains line breaks or control characters", ErrInvalidMessage)
	}
	if strings.TrimSpace(msg.HTML) == "" && strings.TrimSpace(msg.Text) == "" {
		return fmt.Errorf("%w: email must include an HTML or plain-text body", ErrInvalidMessage)
	}
	if hasControlChars(msg.IdempotencyKey) {
		return fmt.Errorf("%w: idempotency key contains control characters", ErrInvalidMessage)
	}
	for name, val := range msg.Headers {
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r > '~' || r == ':' }) {
			return fmt.Errorf("%w: header name %q must be printable ASCII without spaces or colons", ErrInvalidMessage, name)
		}
		if hasHeaderBreak(val) {
			return fmt.Errorf("%w: header %q contains line breaks or control characters", ErrInvalidMessage, name)
		}
	}
	for _, att := range msg.Attachments {
		if strings.TrimSpace(att.Filename) == "" || hasHeaderBreak(att.Filename) {
			return fmt.Errorf("%w: attachment filename %q is invalid", ErrInvalidMessage, att.Filename)
		}
		if ct := strings.TrimSpace(att.ContentType); ct != "" {
			if _, _, err := mime.ParseMediaType(ct); err != nil {
				return fmt.Errorf("%w: attachment %q has invalid content type %q", ErrInvalidMessage, att.Filename, ct)
			}
		}
		if att.ContentID != "" && hasHeaderBreak(att.ContentID) {
			return fmt.Errorf("%w: attachment content ID %q is invalid", ErrInvalidMessage, att.ContentID)
		}
	}
	return nil
}

// EncodeMIME encodes msg into an RFC 5322 MIME message supporting HTML,
// plain text, inline CID images, regular attachments, and custom headers.
// BCC recipients are intentionally omitted from headers and must be supplied
// via the SMTP envelope.
func EncodeMIME(msg Message) ([]byte, error) {
	if err := ValidateMessage(msg); err != nil {
		return nil, err
	}

	msgID := strings.TrimSpace(msg.IdempotencyKey)
	if msgID == "" {
		msgID = uuid.NewString()
	} else if !isValidMessageIDLocal(msgID) {
		return nil, fmt.Errorf("%w: idempotency key %q contains characters not allowed in Message-ID", ErrInvalidMessage, msgID)
	}
	for _, att := range msg.Attachments {
		if strings.TrimSpace(att.Path) != "" && len(att.Data) == 0 {
			return nil, fmt.Errorf("%w: attachment %q has path %q without inline Data; populate Data before MIME encoding", ErrInvalidMessage, att.Filename, att.Path)
		}
	}
	_, domain, _ := strings.Cut(strings.TrimSpace(msg.From.Email), "@")
	if domain == "" {
		domain = "localhost"
	}

	var out bytes.Buffer
	writeRawHeader := func(line string) {
		out.WriteString(line)
		out.WriteString("\r\n")
	}
	writeHeader := func(name, value string) error {
		line, err := foldUnstructuredHeader(name, value)
		if err != nil {
			return err
		}
		writeRawHeader(line)
		return nil
	}

	msgIDHeader := "Message-ID: <" + msgID + "@" + domain + ">"
	if len(msgIDHeader) > mimeHardLineLimit {
		return nil, fmt.Errorf("%w: Message-ID header exceeds RFC 5322 %d-byte line limit", ErrInvalidMessage, mimeHardLineLimit)
	}
	writeRawHeader(msgIDHeader)
	writeRawHeader("Date: " + time.Now().UTC().Format(time.RFC1123Z))
	fromHeader, err := foldAddressListHeader("From", []Address{msg.From})
	if err != nil {
		return nil, err
	}
	writeRawHeader(fromHeader)
	if len(msg.To) > 0 {
		h, err := foldAddressListHeader("To", msg.To)
		if err != nil {
			return nil, err
		}
		writeRawHeader(h)
	}
	if len(msg.CC) > 0 {
		h, err := foldAddressListHeader("Cc", msg.CC)
		if err != nil {
			return nil, err
		}
		writeRawHeader(h)
	}
	if len(msg.ReplyTo) > 0 {
		h, err := foldAddressListHeader("Reply-To", msg.ReplyTo)
		if err != nil {
			return nil, err
		}
		writeRawHeader(h)
	}
	if err := writeHeader("Subject", mime.QEncoding.Encode("utf-8", msg.Subject)); err != nil {
		return nil, err
	}

	for _, name := range slices.Sorted(maps.Keys(msg.Headers)) {
		if isReservedHeader(name) {
			continue
		}
		if err := writeHeader(name, mime.QEncoding.Encode("utf-8", msg.Headers[name])); err != nil {
			return nil, err
		}
	}
	writeRawHeader("MIME-Version: 1.0")

	var inlineIdx, attachedIdx []int
	for i, att := range msg.Attachments {
		if strings.TrimSpace(att.ContentID) != "" && msg.HTML != "" {
			inlineIdx = append(inlineIdx, i)
		} else {
			attachedIdx = append(attachedIdx, i)
		}
	}

	body := buildAlternativePart(msg.Text, msg.HTML)
	if len(inlineIdx) > 0 {
		parts := []mimePart{body}
		for _, i := range inlineIdx {
			parts = append(parts, buildAttachmentPart(msg.Attachments[i], "inline"))
		}
		body = buildMultipart("related", parts)
	}
	if len(attachedIdx) > 0 {
		parts := []mimePart{body}
		for _, i := range attachedIdx {
			parts = append(parts, buildAttachmentPart(msg.Attachments[i], "attachment"))
		}
		body = buildMultipart("mixed", parts)
	}

	for _, name := range slices.Sorted(maps.Keys(body.header)) {
		if err := writeHeader(name, body.header.Get(name)); err != nil {
			return nil, err
		}
	}
	out.WriteString("\r\n")
	out.Write(body.body)

	return out.Bytes(), nil
}

type mimePart struct {
	header textproto.MIMEHeader
	body   []byte
}

func buildAlternativePart(text, html string) mimePart {
	switch {
	case html == "":
		return buildTextPart("text/plain", text)
	case text == "":
		return buildTextPart("text/html", html)
	default:
		return buildMultipart("alternative", []mimePart{
			buildTextPart("text/plain", text),
			buildTextPart("text/html", html),
		})
	}
}

func buildTextPart(contentType, body string) mimePart {
	var buf bytes.Buffer
	w := quotedprintable.NewWriter(&buf)
	_, _ = w.Write([]byte(body))
	_ = w.Close()

	return mimePart{
		header: textproto.MIMEHeader{
			"Content-Type":              {contentType + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		},
		body: buf.Bytes(),
	}
}

func buildAttachmentPart(att Attachment, disposition string) mimePart {
	ct := att.EffectiveContentType()
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || mediaType == "" {
		mediaType = "application/octet-stream"
		params = map[string]string{}
	}
	params["name"] = att.Filename

	header := textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(mediaType, params)},
		"Content-Disposition":       {mime.FormatMediaType(disposition, map[string]string{"filename": att.Filename})},
		"Content-Transfer-Encoding": {"base64"},
	}
	if cid := strings.TrimSpace(att.ContentID); cid != "" {
		header.Set("Content-ID", "<"+cid+">")
	}

	encoded := base64.StdEncoding.EncodeToString(att.Data)
	var buf bytes.Buffer
	for len(encoded) > 76 {
		buf.WriteString(encoded[:76])
		buf.WriteString("\r\n")
		encoded = encoded[76:]
	}
	buf.WriteString(encoded)
	buf.WriteString("\r\n")

	return mimePart{header: header, body: buf.Bytes()}
}

func buildMultipart(subtype string, parts []mimePart) mimePart {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		pw, _ := w.CreatePart(p.header)
		_, _ = pw.Write(p.body)
	}
	_ = w.Close()

	return mimePart{
		header: textproto.MIMEHeader{
			"Content-Type": {"multipart/" + subtype + "; boundary=" + w.Boundary()},
		},
		body: buf.Bytes(),
	}
}

const (
	mimeSoftLineLimit = 78
	mimeHardLineLimit = 998
)

func isFoldableSpace(s string, i int) bool {
	if i <= 0 || i+1 >= len(s) {
		return false
	}
	if s[i] != ' ' && s[i] != '\t' {
		return false
	}
	prev := s[i-1]
	next := s[i+1]
	return prev != ' ' && prev != '\t' && next != ' ' && next != '\t'
}

func foldUnstructuredHeader(name, value string) (string, error) {
	prefix := name + ": "
	if len(prefix)+len(value) <= mimeSoftLineLimit {
		return prefix + value, nil
	}

	var out strings.Builder
	out.WriteString(prefix)
	lineLen := len(prefix)
	rest := value
	firstChunk := true

	for len(rest) > 0 {
		if lineLen+len(rest) <= mimeSoftLineLimit {
			out.WriteString(rest)
			break
		}

		maxChunk := mimeSoftLineLimit - lineLen
		splitIdx := -1
		firstFoldable := -1
		for i := 0; i < len(rest); i++ {
			if !isFoldableSpace(rest, i) {
				continue
			}
			if firstFoldable == -1 {
				firstFoldable = i
			}
			if i <= maxChunk {
				splitIdx = i
			} else if splitIdx != -1 {
				break
			}
		}

		if splitIdx != -1 {
			out.WriteString(rest[:splitIdx])
			out.WriteString("\r\n")
			out.WriteByte(rest[splitIdx])
			rest = rest[splitIdx+1:]
			lineLen = 1
			firstChunk = false
			continue
		}

		if firstChunk && lineLen > 1 && len(rest)+1 <= mimeHardLineLimit &&
			(firstFoldable == -1 || firstFoldable+1 <= mimeSoftLineLimit || lineLen+firstFoldable > mimeHardLineLimit) {
			s := out.String()
			out.Reset()
			out.WriteString(strings.TrimSuffix(s, " "))
			out.WriteString("\r\n ")
			lineLen = 1
			firstChunk = false
			continue
		}

		if firstFoldable != -1 {
			if lineLen+firstFoldable > mimeHardLineLimit {
				return "", fmt.Errorf("%w: header %q exceeds RFC 5322 %d-byte line limit", ErrInvalidMessage, name, mimeHardLineLimit)
			}
			out.WriteString(rest[:firstFoldable])
			out.WriteString("\r\n")
			out.WriteByte(rest[firstFoldable])
			rest = rest[firstFoldable+1:]
			lineLen = 1
			firstChunk = false
			continue
		}

		if lineLen+len(rest) > mimeHardLineLimit {
			return "", fmt.Errorf("%w: header %q exceeds RFC 5322 %d-byte line limit", ErrInvalidMessage, name, mimeHardLineLimit)
		}
		out.WriteString(rest)
		break
	}

	result := out.String()
	for line := range strings.SplitSeq(result, "\r\n") {
		if len(line) > mimeHardLineLimit {
			return "", fmt.Errorf("%w: header %q exceeds RFC 5322 %d-byte line limit", ErrInvalidMessage, name, mimeHardLineLimit)
		}
	}
	return result, nil
}

func foldSingleAddress(addrStr string) (string, error) {
	if len(addrStr) <= mimeSoftLineLimit {
		return addrStr, nil
	}
	var out strings.Builder
	lineLen := 1 // worst-case continuation indent
	rest := addrStr
	for len(rest) > 0 {
		if lineLen+len(rest) <= mimeSoftLineLimit {
			out.WriteString(rest)
			break
		}
		maxChunk := mimeSoftLineLimit - lineLen
		splitIdx := -1
		firstFoldable := -1
		for i := 0; i < len(rest); i++ {
			if !isFoldableSpace(rest, i) {
				continue
			}
			if firstFoldable == -1 {
				firstFoldable = i
			}
			if i <= maxChunk {
				splitIdx = i
			} else if splitIdx != -1 {
				break
			}
		}
		if splitIdx != -1 {
			out.WriteString(rest[:splitIdx])
			out.WriteString("\r\n")
			out.WriteByte(rest[splitIdx])
			rest = rest[splitIdx+1:]
			lineLen = 1
			continue
		}
		if firstFoldable != -1 {
			if lineLen+firstFoldable > mimeHardLineLimit {
				return "", fmt.Errorf("exceeds RFC 5322 %d-byte line limit", mimeHardLineLimit)
			}
			out.WriteString(rest[:firstFoldable])
			out.WriteString("\r\n")
			out.WriteByte(rest[firstFoldable])
			rest = rest[firstFoldable+1:]
			lineLen = 1
			continue
		}
		if lineLen+len(rest) > mimeHardLineLimit {
			return "", fmt.Errorf("exceeds RFC 5322 %d-byte line limit", mimeHardLineLimit)
		}
		out.WriteString(rest)
		break
	}
	return out.String(), nil
}

func firstLineLen(s string) int {
	if idx := strings.Index(s, "\r\n"); idx >= 0 {
		return idx
	}
	return len(s)
}

func foldAddressListHeader(name string, addrs []Address) (string, error) {
	if len(addrs) == 0 {
		return "", nil
	}
	formatted := make([]string, len(addrs))
	for i, a := range addrs {
		formatted[i] = a.String()
	}
	joined := strings.Join(formatted, ", ")
	if len(name)+2+len(joined) <= mimeSoftLineLimit {
		return name + ": " + joined, nil
	}

	var out strings.Builder
	out.WriteString(name)
	out.WriteString(": ")
	lineLen := len(name) + 2

	for i, addrStr := range formatted {
		foldedAddr, err := foldSingleAddress(addrStr)
		if err != nil {
			return "", fmt.Errorf("%w: header %q %v", ErrInvalidMessage, name, err)
		}
		if i > 0 {
			if lineLen+2+firstLineLen(foldedAddr) > mimeSoftLineLimit {
				out.WriteString(",\r\n ")
				lineLen = 1
			} else {
				out.WriteString(", ")
				lineLen += 2
			}
		} else if lineLen+firstLineLen(foldedAddr) > mimeHardLineLimit {
			s := out.String()
			out.Reset()
			out.WriteString(strings.TrimSuffix(s, " "))
			out.WriteString("\r\n ")
			lineLen = 1
		}
		out.WriteString(foldedAddr)
		if nl := strings.LastIndex(foldedAddr, "\r\n"); nl >= 0 {
			lineLen = len(foldedAddr) - (nl + 2)
		} else {
			lineLen += len(foldedAddr)
		}
	}

	result := out.String()
	for line := range strings.SplitSeq(result, "\r\n") {
		if len(line) > mimeHardLineLimit {
			return "", fmt.Errorf("%w: header %q exceeds RFC 5322 %d-byte line limit", ErrInvalidMessage, name, mimeHardLineLimit)
		}
	}
	return result, nil
}

func formatAddressList(addrs []Address) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func hasControlChars(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func isValidMessageIDLocal(s string) bool {
	if s == "" || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r > '~' || strings.ContainsRune(`<>@"(),:;[]\`, r) {
			return false
		}
	}
	return true
}

func hasHeaderBreak(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t'
	})
}

func isReservedHeader(name string) bool {
	switch strings.ToLower(name) {
	case "bcc", "cc", "content-transfer-encoding", "content-type", "date",
		"from", "message-id", "mime-version", "reply-to", "sender", "subject", "to":
		return true
	default:
		return false
	}
}

// LogMailer writes outbound emails to an slog.Logger instead of delivering over the network.
type LogMailer struct {
	Logger *slog.Logger
}

// NewLogMailer creates a LogMailer writing to logger (defaults to slog.Default()).
func NewLogMailer(logger *slog.Logger) *LogMailer {
	return &LogMailer{Logger: logger}
}

// Send logs msg and returns a synthetic SendResult.
func (m *LogMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	if err := ValidateMessage(msg); err != nil {
		return SendResult{}, err
	}
	logger := cmp.Or(m.Logger, slog.Default())
	id := strings.TrimSpace(msg.IdempotencyKey)
	if id == "" {
		id = "log:" + uuid.NewString()
	}
	logger.InfoContext(ctx, "mail logged",
		"id", id,
		"from", msg.From.String(),
		"to", formatAddressList(msg.To),
		"cc", formatAddressList(msg.CC),
		"bcc", formatAddressList(msg.BCC),
		"subject", msg.Subject,
		"attachments", len(msg.Attachments),
		"text", msg.Text,
	)
	if msg.HTML != "" {
		logger.DebugContext(ctx, "mail logged html", "id", id, "html", msg.HTML)
	}
	return SendResult{
		ID:       id,
		Provider: "log",
		SentAt:   time.Now().UTC(),
	}, nil
}

// FailoverMailer tries each configured Mailer in order until one succeeds.
type FailoverMailer struct {
	Mailers []Mailer
	Logger  *slog.Logger
	// RetryOnUnknownDelivery opts into continuing failover even when a mailer
	// returns ErrDeliveryUnknown (for example, lost acknowledgment after DATA
	// or malformed HTTP 2xx response). Defaults to false to avoid duplicate delivery.
	RetryOnUnknownDelivery bool
}

// NewFailoverMailer constructs a FailoverMailer that tries mailers in sequence.
func NewFailoverMailer(logger *slog.Logger, mailers ...Mailer) *FailoverMailer {
	return &FailoverMailer{
		Mailers: slices.Clone(mailers),
		Logger:  logger,
	}
}

// Send attempts delivery through each mailer in order, stopping immediately on
// context cancellation, unknown delivery outcome (unless RetryOnUnknownDelivery
// is true), or the first successful delivery.
func (f *FailoverMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(f.Mailers) == 0 {
		return SendResult{}, ErrNoMailers
	}
	logger := cmp.Or(f.Logger, slog.Default())
	var errs []error
	for i, mailer := range f.Mailers {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if len(errs) > 0 {
				return SendResult{}, errors.Join(append([]error{ctxErr}, errs...)...)
			}
			return SendResult{}, ctxErr
		}
		if mailer == nil {
			errs = append(errs, fmt.Errorf("mailkit: failover mailer[%d] is nil", i))
			continue
		}
		res, err := mailer.Send(ctx, msg)
		if err == nil {
			return res, nil
		}
		if errors.Is(err, ErrDeliveryUnknown) && !f.RetryOnUnknownDelivery {
			logger.WarnContext(ctx, "mailkit failover: delivery outcome unknown, stopping failover",
				"index", i,
				"error", err,
			)
			return res, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return res, err
			}
			return res, errors.Join(ctxErr, err)
		}
		logger.WarnContext(ctx, "mailkit failover: mailer failed, trying next",
			"index", i,
			"error", err,
		)
		errs = append(errs, fmt.Errorf("mailer[%d]: %w", i, err))
	}
	return SendResult{}, errors.Join(errs...)
}

// LaravelTransportAdapter adapts any mailkit.Mailer to satisfy go.laravel.com/mail.Transport.
type LaravelTransportAdapter struct {
	Mailer Mailer
}

// NewLaravelTransport wraps a mailkit.Mailer as a go.laravel.com/mail.Transport.
func NewLaravelTransport(m Mailer) *LaravelTransportAdapter {
	return &LaravelTransportAdapter{Mailer: m}
}

// Send converts email into a mailkit.Message (reading attachments within
// mail.AttachmentLimit) and delivers it through the underlying Mailer.
func (a *LaravelTransportAdapter) Send(ctx context.Context, email *mail.Email) error {
	if a == nil || a.Mailer == nil {
		return errors.New("mailkit: LaravelTransportAdapter has nil Mailer")
	}
	msg, err := MessageFromLaravel(ctx, email)
	if err != nil {
		return err
	}
	_, err = a.Mailer.Send(ctx, msg)
	return err
}

// TransportMailer adapts a go.laravel.com/mail.Transport to satisfy mailkit.Mailer.
type TransportMailer struct {
	Transport mail.Transport
	Provider  string
}

// FromLaravelTransport wraps a go.laravel.com/mail.Transport as a mailkit.Mailer.
func FromLaravelTransport(t mail.Transport, provider ...string) *TransportMailer {
	name := "laravel"
	if len(provider) > 0 && strings.TrimSpace(provider[0]) != "" {
		name = strings.TrimSpace(provider[0])
	}
	return &TransportMailer{Transport: t, Provider: name}
}

// Send converts msg to *mail.Email and delivers it through the underlying mail.Transport.
func (t *TransportMailer) Send(ctx context.Context, msg Message) (SendResult, error) {
	if t == nil || t.Transport == nil {
		return SendResult{}, errors.New("mailkit: TransportMailer has nil Transport")
	}
	if err := ValidateMessage(msg); err != nil {
		return SendResult{}, err
	}
	email, err := LaravelEmailFromMessageChecked(msg)
	if err != nil {
		return SendResult{}, err
	}
	if err := t.Transport.Send(ctx, email); err != nil {
		return SendResult{}, err
	}
	return SendResult{
		ID:       email.ID,
		Provider: cmp.Or(t.Provider, "laravel"),
		SentAt:   time.Now().UTC(),
	}, nil
}

// MessageFromLaravel converts a rendered go.laravel.com/mail.Email to a mailkit.Message.
func MessageFromLaravel(ctx context.Context, email *mail.Email) (Message, error) {
	if email == nil {
		return Message{}, fmt.Errorf("%w: nil email", ErrInvalidMessage)
	}
	msg := Message{
		From:           Address{Name: email.From.Name, Email: email.From.Email},
		To:             addressesFromLaravel(email.To),
		CC:             addressesFromLaravel(email.CC),
		BCC:            addressesFromLaravel(email.BCC),
		ReplyTo:        addressesFromLaravel(email.ReplyTo),
		Subject:        email.Subject,
		HTML:           email.HTML,
		Text:           email.Text,
		Headers:        maps.Clone(email.Headers),
		Tags:           maps.Clone(email.Tags),
		IdempotencyKey: email.ID,
	}

	remaining := int64(mail.AttachmentLimit)
	for _, att := range email.Attachments {
		entry := Attachment{
			Filename:    att.Name(),
			ContentType: att.ContentType(),
			ContentID:   att.ContentID(),
			Path:        att.URL(),
		}
		if entry.Path == "" {
			data, err := att.Read(ctx)
			if err != nil {
				return Message{}, err
			}
			remaining -= int64(len(data))
			if remaining < 0 {
				return Message{}, fmt.Errorf("mailkit: attachment %s exceeds %d MiB limit", att.Name(), mail.AttachmentLimit>>20)
			}
			entry.Data = data
		}
		msg.Attachments = append(msg.Attachments, entry)
	}
	return msg, nil
}

// LaravelEmailFromMessage converts a mailkit.Message into a go.laravel.com/mail.Email.
// Prefer LaravelEmailFromMessageChecked when attachment conversion errors must be handled explicitly.
func LaravelEmailFromMessage(msg Message) *mail.Email {
	email, _ := laravelEmailFromMessage(msg, false)
	return email
}

// LaravelEmailFromMessageChecked converts a mailkit.Message into a go.laravel.com/mail.Email,
// returning an error if any inline attachment fails to preserve its ContentID.
// When an attachment specifies both Data and Path, populated Data takes precedence,
// matching EncodeMIME and MailgunMailer.
func LaravelEmailFromMessageChecked(msg Message) (*mail.Email, error) {
	return laravelEmailFromMessage(msg, true)
}

func laravelEmailFromMessage(msg Message, strict bool) (*mail.Email, error) {
	id := strings.TrimSpace(msg.IdempotencyKey)
	if id == "" {
		id = uuid.NewString()
	}
	email := &mail.Email{
		ID:      id,
		From:    mail.Address{Name: msg.From.Name, Email: msg.From.Email},
		To:      addressesToLaravel(msg.To),
		CC:      addressesToLaravel(msg.CC),
		BCC:     addressesToLaravel(msg.BCC),
		ReplyTo: addressesToLaravel(msg.ReplyTo),
		Subject: msg.Subject,
		HTML:    msg.HTML,
		Text:    msg.Text,
		Headers: maps.Clone(msg.Headers),
		Tags:    maps.Clone(msg.Tags),
	}
	for i, att := range msg.Attachments {
		ct := normalizedAttachmentContentType(att.ContentType)
		cid := strings.TrimSpace(att.ContentID)
		path := strings.TrimSpace(att.Path)
		useData := len(att.Data) > 0 || path == ""

		var a mail.Attachment
		if cid != "" {
			wire := struct {
				Data        []byte `json:"data,omitzero"`
				URL         string `json:"url,omitzero"`
				Name        string `json:"name,omitzero"`
				ContentType string `json:"content_type,omitzero"`
				ContentID   string `json:"content_id,omitzero"`
			}{
				Name:        att.Filename,
				ContentType: ct,
				ContentID:   cid,
			}
			if useData {
				wire.Data = att.Data
			} else {
				wire.URL = path
			}
			raw, err := json.Marshal(wire)
			if err == nil {
				err = a.UnmarshalJSON(raw)
			}
			if err == nil && a.ContentID() == cid {
				email.Attachments = append(email.Attachments, a)
				continue
			}
			if strict {
				if err == nil {
					err = errors.New("inline content ID was not preserved")
				}
				return nil, fmt.Errorf("%w: attachment[%d] %q inline conversion failed: %v", ErrInvalidMessage, i, att.Filename, err)
			}
		}
		if useData {
			a = mail.AttachData(att.Data, att.Filename)
		} else {
			a = mail.AttachURL(path).As(att.Filename)
		}
		if ct != "" {
			a = a.WithMime(ct)
		}
		email.Attachments = append(email.Attachments, a)
	}
	return email, nil
}

func normalizedAttachmentContentType(raw string) string {
	ct := strings.TrimSpace(raw)
	if ct == "" {
		return ""
	}
	if _, _, err := mime.ParseMediaType(ct); err != nil {
		return "application/octet-stream"
	}
	return ct
}

func addressesFromLaravel(in []mail.Address) []Address {
	if len(in) == 0 {
		return nil
	}
	out := make([]Address, len(in))
	for i, a := range in {
		out[i] = Address{Name: a.Name, Email: a.Email}
	}
	return out
}

func addressesToLaravel(in []Address) []mail.Address {
	if len(in) == 0 {
		return nil
	}
	out := make([]mail.Address, len(in))
	for i, a := range in {
		out[i] = mail.Address{Name: a.Name, Email: a.Email}
	}
	return out
}

var (
	_ Mailer         = (*LogMailer)(nil)
	_ Mailer         = (*FailoverMailer)(nil)
	_ Mailer         = (*TransportMailer)(nil)
	_ mail.Transport = (*LaravelTransportAdapter)(nil)
)
