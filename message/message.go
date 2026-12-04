// Package message is what a library hands its host to tell a person
// something: the words and facts, never the layout or the channel. A Sender
// delivers it: message/email and message/twilio directly, or a host's own
// (User Intelligence's queue and record). Contacts is where a sender that
// knows only a person's id reaches them.
package message

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
)

// Message is one communication to one person. Its producer writes the words;
// a sender decides how they look on its channel.
type Message struct {
	// ID is the producer's stable id for this message, empty for none. A
	// sender that queues sends one message per ID and channel.
	ID string
	// To is who it is for and where they can be reached. A sender uses the
	// address of its channel.
	To Recipient
	// Category is what it is, namespaced by its producer, such as
	// "authkit.password_reset" or "openrails.payment_failed".
	Category string
	// Title is the subject line.
	Title string
	// Body is plain text; a blank line separates paragraphs.
	Body   string
	Fields []Field
	Link   *Link
	// Locale is the BCP 47 tag of the words, such as "en" or "pt-BR".
	Locale string
	// From replaces the sender's own name and address (email only).
	From *Address
	// ReplyTo is where a reply goes instead of From (email only).
	ReplyTo *Address
	// Brand names the look a sender renders the message in, such as the
	// site it was asked from; empty, or one the sender lacks, is its own.
	Brand string
	// Sensitive marks a secret: a code, or a sign-in or reset link. A sender
	// sends it at once and never stores its content.
	Sensitive bool
	// Unsubscribe is a marketing message's one-click unsubscribe (RFC 8058):
	// an https URL that unsubscribes the person when posted to. message/email
	// sends it as List-Unsubscribe and List-Unsubscribe-Post and links it in
	// the footer; SMS ignores it, since the provider handles STOP.
	Unsubscribe string
}

// Recipient is a person and their addresses.
type Recipient struct {
	// UserID is the person's stable id at the producer, empty before they
	// have an account.
	UserID string
	// Name is how the person is addressed, such as in a greeting; empty for
	// none. Senders do not show it.
	Name  string
	Email string
	// Phone is an E.164 number.
	Phone string
}

// Contacts is the host's directory as a sender reads it: where each person
// is reached now. AuthKit's Client.Contacts is one; User Intelligence's
// inbox and OpenRails' built-in notifier take one.
type Contacts interface {
	// Recipients returns the people among ids that scope's directory holds,
	// keyed by id, each with the name and addresses it holds for them (empty
	// where it holds none). One it does not hold is absent, not an error; an
	// error says nothing about any id. Each answer is current: the caller
	// keeps no copy.
	Recipients(ctx context.Context, scope Scope, ids []string) (map[string]Recipient, error)
}

// Scope is whose people a lookup names, as the producer knows them. Tenant
// is whose they are, such as a merchant's id. Issuer is the OpenID Connect
// issuer whose subjects the ids are: "" is the host's own users, and only a
// directory that keeps that issuer's users for Tenant holds any other's.
type Scope struct {
	Tenant string
	Issuer string
}

// ContactsFunc is a function as Contacts.
type ContactsFunc func(ctx context.Context, scope Scope, ids []string) (map[string]Recipient, error)

// Recipients calls f.
func (f ContactsFunc) Recipients(ctx context.Context, scope Scope, ids []string) (map[string]Recipient, error) {
	return f(ctx, scope, ids)
}

// Field is one fact, such as an amount, a date or a code.
type Field struct {
	// Key is the fact's stable name, such as "new_address", for a host that
	// renders the message itself; senders do not show it.
	Key   string
	Label string
	Value string
	Type  FieldType
}

// FieldType says how a sender shows a field.
type FieldType string

const (
	// FieldText is a plain fact.
	FieldText FieldType = ""
	// FieldCode is a one-time code the person types in: shown prominently,
	// and on SMS bound to the site's origin.
	FieldCode FieldType = "code"
	// FieldData is a fact for a host that renders the message itself, such
	// as what a code is for: the direct senders do not show it. It needs a
	// Key.
	FieldData FieldType = "data"
)

// Link is the message's one action.
type Link struct {
	Label string
	URL   string
}

// Address is an email sender's name and address.
type Address struct {
	Name  string
	Email string
}

// Sender delivers messages. CheckHealth reports, without sending, whether
// Send would reach the provider.
type Sender interface {
	Send(context.Context, Message) error
	CheckHealth(context.Context) error
}

// ErrNoAddress is a message naming no address the sender reaches.
var ErrNoAddress = errors.New("message: no address this sender reaches")

// Refused is a destination the provider refuses for good, such as a number
// that replied STOP or a mailbox that does not exist. Retrying cannot help.
type Refused struct {
	// Reason is a short code, such as "opted_out" or "invalid_number".
	Reason string
}

func (e *Refused) Error() string { return "message: destination refused: " + e.Reason }

// Refuse is the provider's refusal of the destination.
func Refuse(reason string) error { return &Refused{Reason: reason} }

// IsRefused reports whether err is a Refused destination.
func IsRefused(err error) bool {
	var r *Refused
	return errors.As(err, &r)
}

var category = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)

// Validate checks what every sender needs: a category, a title, an address,
// single-line headers, a reply-to that is one bare address, an absolute
// http(s) link, an https unsubscribe and a key on every data field.
func (m Message) Validate() error {
	if len(m.Category) > 128 || !category.MatchString(m.Category) {
		return fmt.Errorf("message: category %q: lowercase dotted words", m.Category)
	}
	if strings.TrimSpace(m.Title) == "" {
		return errors.New("message: a title is required")
	}
	if strings.ContainsAny(m.Title, "\r\n") || m.From != nil && strings.ContainsAny(m.From.Name+m.From.Email, "\r\n") {
		return errors.New("message: title and from must be one line")
	}
	if r := m.ReplyTo; r != nil {
		a, err := mail.ParseAddress(r.Email)
		if strings.ContainsAny(r.Name, "\r\n") || err != nil || a.Name != "" || a.Address != r.Email {
			return fmt.Errorf("message: reply-to %q must be one address", r.Email)
		}
	}
	if strings.TrimSpace(m.To.Email) == "" && strings.TrimSpace(m.To.Phone) == "" {
		return ErrNoAddress
	}
	for _, f := range m.Fields {
		if f.Type == FieldData && strings.TrimSpace(f.Key) == "" {
			return errors.New("message: a data field needs a key")
		}
	}
	if m.Unsubscribe != "" {
		u, err := url.Parse(m.Unsubscribe)
		if err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(m.Unsubscribe, " \t\r\n<>,") {
			return fmt.Errorf("message: unsubscribe %q must be one https URL", m.Unsubscribe)
		}
	}
	if m.Link != nil {
		u, err := url.Parse(m.Link.URL)
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
			return fmt.Errorf("message: link %q must be an absolute http(s) URL", m.Link.URL)
		}
	}
	return nil
}

// Code is the value of the message's first code field, empty for none.
func (m Message) Code() string {
	for _, f := range m.Fields {
		if f.Type == FieldCode {
			return f.Value
		}
	}
	return ""
}

// Value is the value of the first field keyed key, empty for none.
func (m Message) Value(key string) string {
	for _, f := range m.Fields {
		if f.Key == key {
			return f.Value
		}
	}
	return ""
}

// Shown is the fields a person sees: all but the data fields.
func (m Message) Shown() []Field {
	var out []Field
	for _, f := range m.Fields {
		if f.Type != FieldData {
			out = append(out, f)
		}
	}
	return out
}
