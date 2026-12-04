package message_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/open-rails/helpers/message"
)

func TestValidate(t *testing.T) {
	ok := message.Message{To: message.Recipient{Email: "a@example.com"}, Category: "authkit.password_reset", Title: "Reset"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*message.Message){
		"no category":  func(m *message.Message) { m.Category = "" },
		"bad category": func(m *message.Message) { m.Category = "Billing Receipt" },
		"no title":     func(m *message.Message) { m.Title = " " },
		"two lines":    func(m *message.Message) { m.Title = "a\r\nBcc: x@example.com" },
		"from header":  func(m *message.Message) { m.From = &message.Address{Name: "a\nb", Email: "a@example.com"} },
		"reply header": func(m *message.Message) {
			m.ReplyTo = &message.Address{Name: "a\r\nBcc: x@example.com", Email: "a@example.com"}
		},
		"reply list":         func(m *message.Message) { m.ReplyTo = &message.Address{Email: "a@example.com, b@example.com"} },
		"reply name":         func(m *message.Message) { m.ReplyTo = &message.Address{Email: "Ana <a@example.com>"} },
		"reply none":         func(m *message.Message) { m.ReplyTo = &message.Address{Name: "Ana"} },
		"no address":         func(m *message.Message) { m.To = message.Recipient{UserID: "u1", Name: "Ana"} },
		"relative link":      func(m *message.Message) { m.Link = &message.Link{URL: "/reset"} },
		"script link":        func(m *message.Message) { m.Link = &message.Link{URL: "javascript:alert(1)"} },
		"keyless data":       func(m *message.Message) { m.Fields = []message.Field{{Value: "signup", Type: message.FieldData}} },
		"http unsubscribe":   func(m *message.Message) { m.Unsubscribe = "http://shop.example/u" },
		"mailto unsubscribe": func(m *message.Message) { m.Unsubscribe = "mailto:u@shop.example" },
		"two unsubscribes":   func(m *message.Message) { m.Unsubscribe = "https://shop.example/u>, <https://evil.example" },
	}
	for name, change := range bad {
		m := ok
		change(&m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m := ok
	m.ReplyTo, m.Brand = &message.Address{Name: "Ana Lima", Email: "ana@example.com"}, "sister"
	if err := m.Validate(); err != nil {
		t.Fatalf("reply-to: %v", err)
	}
	m = ok
	m.Unsubscribe = "https://shop.example/api/inbox/unsubscribe/t0k.en"
	if err := m.Validate(); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	m = ok
	m.To = message.Recipient{}
	if err := m.Validate(); !errors.Is(err, message.ErrNoAddress) {
		t.Fatalf("no address: %v", err)
	}
}

func TestCodeAndRefusal(t *testing.T) {
	m := message.Message{Fields: []message.Field{{Label: "Amount", Value: "1"}, {Label: "Code", Value: "123456", Type: message.FieldCode}}}
	if m.Code() != "123456" {
		t.Fatalf("code %q", m.Code())
	}
	m.Fields = append(m.Fields, message.Field{Key: "purpose", Value: "signup", Type: message.FieldData}, message.Field{Key: "purpose", Value: "second"})
	if m.Value("purpose") != "signup" || m.Value("none") != "" || len(m.Shown()) != 3 {
		t.Fatalf("value %q, shown %+v", m.Value("purpose"), m.Shown())
	}
	err := fmt.Errorf("send: %w", message.Refuse("opted_out"))
	var r *message.Refused
	if !message.IsRefused(err) || !errors.As(err, &r) || r.Reason != "opted_out" {
		t.Fatalf("refusal %v", err)
	}
	if message.IsRefused(errors.New("timeout")) {
		t.Fatal("an ordinary error is a refusal")
	}
}

// A function is a host's directory: asked with the producer's scope, it
// answers the people it holds and omits the rest.
func TestContactsFunc(t *testing.T) {
	var asked message.Scope
	var contacts message.Contacts = message.ContactsFunc(func(_ context.Context, scope message.Scope, ids []string) (map[string]message.Recipient, error) {
		asked = scope
		out := map[string]message.Recipient{}
		for _, id := range ids {
			if id == "u1" {
				out[id] = message.Recipient{UserID: id, Name: "Ana", Email: "ana@example.com", Phone: "+14155550100"}
			}
		}
		return out, nil
	})
	scope := message.Scope{Tenant: "merchant-1", Issuer: "https://app.example"}
	got, err := contacts.Recipients(t.Context(), scope, []string{"u1", "u2"})
	if err != nil || asked != scope || len(got) != 1 || got["u1"].Email != "ana@example.com" || got["u1"].Name != "Ana" {
		t.Fatalf("recipients %+v (asked %+v): %v", got, asked, err)
	}
}
