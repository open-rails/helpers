package email_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/helpers/smtp"
	"github.com/open-rails/helpers/smtp/smtptest"
)

func sender(t *testing.T, srv *smtptest.Server) *email.Sender {
	t.Helper()
	server, err := smtp.New(smtp.Config{Host: srv.Host, Port: srv.Port, From: "Shop <support@shop.example>"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := email.New(email.Config{Transport: server, AppName: "Shop", Footer: "Shop Ltd, 1 Main St"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A message arrives through a real SMTP exchange as HTML and text, every
// value escaped, the code shown, the link a button and the From replaced.
func TestSendsTheLayout(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	s := sender(t, srv)
	m := message.Message{
		To:       message.Recipient{UserID: "u1", Email: "ana@example.com"},
		Category: "authkit.verification",
		Title:    "Your code <b>now</b>",
		Body:     "Hello <script>alert(1)</script>\n\nSecond paragraph.",
		Fields: []message.Field{{Label: "Amount", Value: "12.50 USD"}, {Key: "code", Label: "Code", Value: "123456", Type: message.FieldCode},
			{Key: "purpose", Value: "data-not-shown", Type: message.FieldData}},
		Link:   &message.Link{Label: "Verify", URL: "https://shop.example/verify#token=abc&x=1"},
		Locale: "pt-BR",
		From:   &message.Address{Name: "Merchant", Email: "hi@merchant.example"},
	}
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got := srv.Wait(t, 1, 5*time.Second)[0]
	if got.Subject != m.Title || got.From != "hi@merchant.example" || got.To[0] != "ana@example.com" {
		t.Fatalf("envelope %+v subject %q", got, got.Subject)
	}
	for _, want := range []string{"Hello <script>alert(1)</script>", "Second paragraph.", "Amount: 12.50 USD", "Code: 123456",
		"Verify: https://shop.example/verify#token=abc&x=1", "Shop Ltd, 1 Main St"} {
		if !strings.Contains(got.Text, want) {
			t.Fatalf("text lacks %q:\n%s", want, got.Text)
		}
	}
	for _, want := range []string{`lang="pt-BR"`, "Hello &lt;script&gt;alert(1)&lt;/script&gt;", "Your code &lt;b&gt;now&lt;/b&gt;", ">123456<",
		`href="https://shop.example/verify#token=abc&amp;x=1"`, ">Verify<", "12.50 USD"} {
		if !strings.Contains(got.HTML, want) {
			t.Fatalf("html lacks %q:\n%s", want, got.HTML)
		}
	}
	if strings.Contains(got.Text+got.HTML, "data-not-shown") {
		t.Fatal("a data field was shown")
	}
	if strings.Contains(got.HTML, "<script>") {
		t.Fatal("html carries an unescaped script")
	}
}

// A mailbox the server refuses for good is a refusal; a message without an
// email address, or with a script link, is refused before any connection.
func TestRefusals(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{RefuseRecipient: func(to string) string {
		if to == "gone@example.com" {
			return "550 5.1.1 no such user"
		}
		return ""
	}})
	s := sender(t, srv)
	ctx := context.Background()
	m := message.Message{To: message.Recipient{Email: "gone@example.com"}, Category: "openrails.receipt", Title: "Receipt"}
	if err := s.Send(ctx, m); !message.IsRefused(err) {
		t.Fatalf("refused mailbox: %v", err)
	}
	m.To = message.Recipient{Phone: "+15550100"}
	if err := s.Send(ctx, m); !errors.Is(err, message.ErrNoAddress) {
		t.Fatalf("no email: %v", err)
	}
	m.To, m.Link = message.Recipient{Email: "ana@example.com"}, &message.Link{URL: "javascript:alert(1)"}
	if err := s.Send(ctx, m); err == nil {
		t.Fatal("a script link was sent")
	}
	if n := len(srv.Messages()); n != 0 {
		t.Fatalf("%d messages arrived", n)
	}
}

// An outage is an ordinary error, not a refusal, and health reports it.
func TestOutage(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	s := sender(t, srv)
	ctx := context.Background()
	if err := s.CheckHealth(ctx); err != nil {
		t.Fatal(err)
	}
	srv.Outage("421 4.3.2 service unavailable")
	m := message.Message{To: message.Recipient{Email: "ana@example.com"}, Category: "openrails.receipt", Title: "Receipt"}
	if err := s.Send(ctx, m); err == nil || message.IsRefused(err) {
		t.Fatalf("outage: %v", err)
	}
	if err := s.CheckHealth(ctx); err == nil {
		t.Fatal("healthy during an outage")
	}
}
