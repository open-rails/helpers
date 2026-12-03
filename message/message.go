// Package message is what a library hands its host to tell a person
// something: the words and facts, never the layout or the channel. A Sender
// delivers it: message/email and message/twilio directly, or a host's own
// (User Intelligence's queue and record).
package message

import (
	"context"
	"errors"
	"fmt"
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
	// Sensitive marks a secret: a code, or a sign-in or reset link. A sender
	// sends it at once and never stores its content.
	Sensitive bool
}

// Recipient is a person and their addresses.
type Recipient struct {
	// UserID is the person's stable id at the producer, empty before they
	// have an account.
	UserID string
	Email  string
	// Phone is an E.164 number.
	Phone string
}

// Field is one labelled fact, such as an amount, a date or a code.
type Field struct {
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
// single-line headers and an absolute http(s) link.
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
	if strings.TrimSpace(m.To.Email) == "" && strings.TrimSpace(m.To.Phone) == "" {
		return ErrNoAddress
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
