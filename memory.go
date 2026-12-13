package mailkit

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.laravel.com/mail"
)

const (
	DefaultPreviewCapacity = 100
	MinPreviewCapacity     = 1
	MaxPreviewCapacity     = 1000
	DefaultPreviewPath     = "/_mail"
	DefaultPreviewMailer   = "preview"
)

// CapturedAttachment holds attachment metadata captured by MemoryInbox.
type CapturedAttachment struct {
	FileName  string `json:"fileName"`
	MimeType  string `json:"mimeType"`
	ContentID string `json:"contentId,omitempty"`
	Size      int    `json:"size,omitempty"`
}

// HeaderPair represents a single key-value email header or tag for JSON responses.
type HeaderPair struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CapturedMessage represents an email stored in MemoryInbox and exposed via /_mail.
type CapturedMessage struct {
	ID          string               `json:"id"`
	From        string               `json:"from"`
	To          []string             `json:"to"`
	CC          []string             `json:"cc"`
	BCC         []string             `json:"bcc"`
	ReplyTo     []string             `json:"replyTo"`
	Subject     string               `json:"subject"`
	HTML        string               `json:"html,omitempty"`
	Text        string               `json:"text,omitempty"`
	Headers     []HeaderPair         `json:"headers"`
	Tags        []HeaderPair         `json:"tags"`
	Attachments []CapturedAttachment `json:"attachments"`
	ReceivedAt  int64                `json:"receivedAt"`
}

// MemoryInbox is a thread-safe, bounded ring buffer storing sent emails newest-first.
// It implements Mailer and pairs with PreviewTransport for go.laravel.com/mail.Transport.
type MemoryInbox struct {
	mu       sync.RWMutex
	messages []CapturedMessage
	capacity int
	seq      atomic.Uint64
}

// NewMemoryInbox creates an empty MemoryInbox with capacity clamped to 1..=1000.
func NewMemoryInbox(capacity int) *MemoryInbox {
	if capacity <= 0 {
		capacity = DefaultPreviewCapacity
	}
	if capacity < MinPreviewCapacity {
		capacity = MinPreviewCapacity
	}
	if capacity > MaxPreviewCapacity {
		capacity = MaxPreviewCapacity
	}
	return &MemoryInbox{
		messages: make([]CapturedMessage, 0, min(capacity, 64)),
		capacity: capacity,
	}
}

// Capacity returns the maximum number of messages retained in the ring buffer.
func (b *MemoryInbox) Capacity() int {
	return b.capacity
}

// Send records msg into the inbox and returns a synthetic SendResult.
func (b *MemoryInbox) Send(_ context.Context, msg Message) (SendResult, error) {
	if err := ValidateMessage(msg); err != nil {
		return SendResult{}, err
	}
	rec := b.Record(msg)
	return SendResult{
		ID:       "preview:" + rec.ID,
		Provider: "preview",
		SentAt:   time.Unix(rec.ReceivedAt, 0).UTC(),
	}, nil
}

// Record stores msg at the front of the inbox, evicting the oldest entry if full.
func (b *MemoryInbox) Record(msg Message) CapturedMessage {
	atts := make([]CapturedAttachment, 0, len(msg.Attachments))
	for _, a := range msg.Attachments {
		atts = append(atts, CapturedAttachment{
			FileName:  a.Filename,
			MimeType:  a.EffectiveContentType(),
			ContentID: a.ContentID,
			Size:      len(a.Data),
		})
	}

	rec := CapturedMessage{
		ID:          strings.TrimSpace(msg.IdempotencyKey),
		From:        msg.From.String(),
		To:          formatAddresses(msg.To),
		CC:          formatAddresses(msg.CC),
		BCC:         formatAddresses(msg.BCC),
		ReplyTo:     formatAddresses(msg.ReplyTo),
		Subject:     msg.Subject,
		HTML:        msg.HTML,
		Text:        msg.Text,
		Headers:     mapToPairs(msg.Headers),
		Tags:        mapToPairs(msg.Tags),
		Attachments: atts,
		ReceivedAt:  time.Now().UTC().Unix(),
	}
	return b.recordCaptured(rec)
}

// RecordLaravelEmail converts and stores a rendered go.laravel.com/mail.Email.
func (b *MemoryInbox) RecordLaravelEmail(email *mail.Email) CapturedMessage {
	atts := make([]CapturedAttachment, 0, len(email.Attachments))
	for _, a := range email.Attachments {
		atts = append(atts, CapturedAttachment{
			FileName:  a.Name(),
			MimeType:  a.ContentType(),
			ContentID: a.ContentID(),
		})
	}

	rec := CapturedMessage{
		ID:          strings.TrimSpace(email.ID),
		From:        email.From.String(),
		To:          formatLaravelAddresses(email.To),
		CC:          formatLaravelAddresses(email.CC),
		BCC:         formatLaravelAddresses(email.BCC),
		ReplyTo:     formatLaravelAddresses(email.ReplyTo),
		Subject:     email.Subject,
		HTML:        email.HTML,
		Text:        email.Text,
		Headers:     mapToPairs(email.Headers),
		Tags:        mapToPairs(email.Tags),
		Attachments: atts,
		ReceivedAt:  time.Now().UTC().Unix(),
	}
	return b.recordCaptured(rec)
}

// RecordCaptured inserts a pre-built CapturedMessage at the front of the inbox,
// ensuring its ID is unique among currently retained records.
func (b *MemoryInbox) RecordCaptured(rec CapturedMessage) {
	b.recordCaptured(rec)
}

func (b *MemoryInbox) recordCaptured(rec CapturedMessage) CapturedMessage {
	b.mu.Lock()
	defer b.mu.Unlock()

	rec = cloneCaptured(rec)
	rec.ID = b.allocateUniqueIDLocked(rec.ID)

	b.messages = append(b.messages, CapturedMessage{})
	copy(b.messages[1:], b.messages[:len(b.messages)-1])
	b.messages[0] = rec
	if len(b.messages) > b.capacity {
		clear(b.messages[b.capacity:])
		b.messages = b.messages[:b.capacity]
	}
	return cloneCaptured(rec)
}

func (b *MemoryInbox) allocateUniqueIDLocked(requested string) string {
	base := strings.TrimSpace(requested)
	if base == "" {
		for {
			candidate := fmt.Sprintf("preview-%d", b.seq.Add(1))
			if !b.hasIDLocked(candidate) {
				return candidate
			}
		}
	}
	if !b.hasIDLocked(base) {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s-%d", base, suffix)
		if !b.hasIDLocked(candidate) {
			return candidate
		}
	}
}

func (b *MemoryInbox) hasIDLocked(id string) bool {
	for _, m := range b.messages {
		if m.ID == id {
			return true
		}
	}
	return false
}

// List returns a copy of all captured messages ordered newest-first.
func (b *MemoryInbox) List() []CapturedMessage {
	b.mu.RLock()
	defer b.mu.RUnlock()

	out := make([]CapturedMessage, len(b.messages))
	for i, m := range b.messages {
		out[i] = cloneCaptured(m)
	}
	return out
}

// Get returns the captured message matching id.
func (b *MemoryInbox) Get(id string) (CapturedMessage, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, m := range b.messages {
		if m.ID == id {
			return cloneCaptured(m), true
		}
	}
	return CapturedMessage{}, false
}

// Delete removes the message with id, reporting whether one was found.
func (b *MemoryInbox) Delete(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	for i, m := range b.messages {
		if m.ID == id {
			b.messages = slices.Delete(b.messages, i, i+1)
			return true
		}
	}
	return false
}

// Clear removes all stored messages and returns the number cleared.
func (b *MemoryInbox) Clear() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(b.messages)
	clear(b.messages[:cap(b.messages)])
	b.messages = b.messages[:0]
	return n
}

// Len returns the number of messages currently stored.
func (b *MemoryInbox) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.messages)
}

func cloneCaptured(m CapturedMessage) CapturedMessage {
	m.To = slices.Clone(m.To)
	m.CC = slices.Clone(m.CC)
	m.BCC = slices.Clone(m.BCC)
	m.ReplyTo = slices.Clone(m.ReplyTo)
	m.Headers = slices.Clone(m.Headers)
	m.Tags = slices.Clone(m.Tags)
	m.Attachments = slices.Clone(m.Attachments)
	return m
}

func formatAddresses(in []Address) []string {
	out := make([]string, len(in))
	for i, a := range in {
		out[i] = a.String()
	}
	return out
}

func formatLaravelAddresses(in []mail.Address) []string {
	out := make([]string, len(in))
	for i, a := range in {
		out[i] = a.String()
	}
	return out
}

func mapToPairs(m map[string]string) []HeaderPair {
	if len(m) == 0 {
		return []HeaderPair{}
	}
	keys := slices.Sorted(maps.Keys(m))
	out := make([]HeaderPair, len(keys))
	for i, k := range keys {
		out[i] = HeaderPair{Name: k, Value: m[k]}
	}
	return out
}

// PreviewTransport implements go.laravel.com/mail.Transport by recording emails
// into a MemoryInbox.
type PreviewTransport struct {
	inbox *MemoryInbox
}

// NewPreviewTransport returns a go.laravel.com/mail.Transport backed by inbox.
func NewPreviewTransport(inbox *MemoryInbox) *PreviewTransport {
	return &PreviewTransport{inbox: inbox}
}

// Inbox returns the backing *MemoryInbox.
func (t *PreviewTransport) Inbox() *MemoryInbox { return t.inbox }

// Send records email into the backing MemoryInbox.
func (t *PreviewTransport) Send(_ context.Context, email *mail.Email) error {
	if t == nil || t.inbox == nil {
		return errors.New("mailkit: PreviewTransport has nil MemoryInbox")
	}
	if email == nil {
		return fmt.Errorf("%w: nil email", ErrInvalidMessage)
	}
	t.inbox.RecordLaravelEmail(email)
	return nil
}

var (
	_ Mailer         = (*MemoryInbox)(nil)
	_ mail.Transport = (*PreviewTransport)(nil)
)
