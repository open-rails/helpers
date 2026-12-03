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
	s, err := email.New(email.Config{Transport: server, Brand: email.Brand{Name: "Shop", Footer: "Shop Ltd, 1 Main St"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A message arrives through a real SMTP exchange as HTML and text, every
// value escaped, the code shown, the link a button, the From replaced and
// replies addressed to its Reply-To.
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
		Link:    &message.Link{Label: "Verify", URL: "https://shop.example/verify#token=abc&x=1"},
		Locale:  "pt-BR",
		From:    &message.Address{Name: "Merchant", Email: "hi@merchant.example"},
		ReplyTo: &message.Address{Name: "Ana Lima", Email: "ana.lima@example.com"},
	}
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got := srv.Wait(t, 1, 5*time.Second)[0]
	if got.Subject != m.Title || got.From != "hi@merchant.example" || got.To[0] != "ana@example.com" {
		t.Fatalf("envelope %+v subject %q", got, got.Subject)
	}
	if reply, err := got.Header.AddressList("Reply-To"); err != nil || len(reply) != 1 || reply[0].String() != `"Ana Lima" <ana.lima@example.com>` {
		t.Fatalf("Reply-To %q: %v", got.Header.Get("Reply-To"), err)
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

// A marketing message carries its one-click unsubscribe as the RFC 8058
// headers and as a link in the footer, in HTML and text.
func TestUnsubscribe(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	s := sender(t, srv)
	url := "https://shop.example/api/inbox/unsubscribe/t0k.en?x=1&y=2"
	m := message.Message{To: message.Recipient{Email: "ana@example.com"}, Category: "shop.offers", Title: "Spring sale",
		Body: "Everything is half price.", Unsubscribe: url}
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got := srv.Wait(t, 1, 5*time.Second)[0]
	if got.Header.Get("List-Unsubscribe") != "<"+url+">" || got.Header.Get("List-Unsubscribe-Post") != "List-Unsubscribe=One-Click" {
		t.Fatalf("headers %+v", got.Header)
	}
	if !strings.Contains(got.Text, "Unsubscribe: "+url) {
		t.Fatalf("text lacks the unsubscribe link:\n%s", got.Text)
	}
	if !strings.Contains(got.HTML, `href="https://shop.example/api/inbox/unsubscribe/t0k.en?x=1&amp;y=2"`) || !strings.Contains(got.HTML, ">Unsubscribe<") {
		t.Fatalf("html lacks the unsubscribe link:\n%s", got.HTML)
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

// The site's palette: a red accent on the stock greys.
var red = email.Colors{Accent: "#d02b2a"}

// One site's look is configuration: its wordmark at its size, its accent on
// the name and button, the palette's greys and its footer.
func TestOneSiteBrand(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	server, err := smtp.New(smtp.Config{Host: srv.Host, Port: srv.Port, From: "Paper <support@paper.example>"})
	if err != nil {
		t.Fatal(err)
	}
	brand := email.Brand{Name: "Paper", Logo: email.Logo{URL: "https://paper.example/images/wordmark.png", Height: 43},
		Footer: "Questions? Write to support@paper.example.", Colors: red}
	s, err := email.New(email.Config{Transport: server, Brand: brand})
	if err != nil {
		t.Fatal(err)
	}
	m := message.Message{Category: "authkit.verification", Title: "Verify your Paper account", Body: "Use this code to confirm your email address.",
		To:     message.Recipient{Email: "reader@paper.example"},
		Fields: []message.Field{{Key: "code", Label: "Code", Value: "123456", Type: message.FieldCode}, {Label: "Requested from", Value: "Lisbon"}},
		Link:   &message.Link{Label: "Verify email", URL: "https://paper.example/verify"}}
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	got := srv.Wait(t, 1, 5*time.Second)[0]
	for _, want := range []string{
		`<img src="https://paper.example/images/wordmark.png" alt="Paper" width="160" height="43" style="display:block;max-width:100%;border:0;color:#d02b2a;`,
		`background:#ffffff;color:#11161d;`, `border-bottom:1px solid #dcdfe3`, `color:#636972">Requested from<`,
		`>123456</p>`, `background:#d02b2a;color:#ffffff;font-weight:600;text-align:center;text-decoration:none">Verify email</a>`,
		`white-space:pre-line">Questions? Write to support@paper.example.</p>`, `<a href="https://paper.example/verify" style="color:#636972;`,
	} {
		if !strings.Contains(got.HTML, want) {
			t.Errorf("html lacks %q", want)
		}
	}
	if strings.Contains(got.HTML, "#2563eb") {
		t.Error("the stock accent survived the brand's")
	}
	for _, want := range []string{"Code: 123456", "Verify email: https://paper.example/verify", "Questions? Write to support@paper.example."} {
		if !strings.Contains(got.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, got.Text)
		}
	}
}

// Several sites' looks are a table keyed by the message's brand: a message
// mails in its site's look, and one naming no site, or a site the table
// lacks, in the default.
func TestBrandPerSite(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	server, err := smtp.New(smtp.Config{Host: srv.Host, Port: srv.Port, From: "Main <support@main.example>"})
	if err != nil {
		t.Fatal(err)
	}
	logo := func(url string) email.Logo { return email.Logo{URL: url, Height: 35} }
	cfg := email.Config{Transport: server,
		Brand: email.Brand{Name: "Main", Footer: "Questions? Write to support@main.example.", Colors: red},
		Brands: map[string]email.Brand{
			"main":   {Name: "Main", Logo: logo("https://main.example/images/main-wordmark.png"), Footer: "Questions? Write to support@main.example.", Colors: red},
			"sister": {Name: "Sister", Logo: logo("https://sister.example/images/sister.png"), Footer: "Questions? Write to help@sister.example.", Colors: red},
		}}
	s, err := email.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, brand := range []string{"sister", "main", "", "retired"} {
		m := message.Message{To: message.Recipient{Email: "reader@example.com"}, Category: "openrails.receipt", Title: "Receipt " + brand, Brand: brand}
		if err := s.Send(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	got := srv.Wait(t, 4, 5*time.Second)
	html := map[string]string{}
	for _, g := range got {
		html[strings.TrimSpace(strings.TrimPrefix(g.Subject, "Receipt"))] = g.HTML
	}
	sister := html["sister"]
	for _, want := range []string{`src="https://sister.example/images/sister.png" alt="Sister" width="160" height="35"`, "Questions? Write to help@sister.example."} {
		if !strings.Contains(sister, want) {
			t.Errorf("sister lacks %q", want)
		}
	}
	if strings.Contains(sister, "main.example") {
		t.Error("the sister site mailed in the main site's look")
	}
	if !strings.Contains(html["main"], `src="https://main.example/images/main-wordmark.png" alt="Main" width="160" height="35"`) {
		t.Error("main lacks its logo")
	}
	for _, key := range []string{"", "retired"} {
		h := html[key]
		if strings.Contains(h, "<img") || !strings.Contains(h, `color:#d02b2a">Main</p>`) || !strings.Contains(h, "Questions? Write to support@main.example.") {
			t.Errorf("brand %q is not the default look:\n%s", key, h)
		}
	}
}

// A brand is checked when the sender is made: a name, an http(s) logo, a
// size that is not negative and hex colours.
func TestNewValidates(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{})
	server, err := smtp.New(smtp.Config{Host: srv.Host, Port: srv.Port, From: "Shop <support@shop.example>"})
	if err != nil {
		t.Fatal(err)
	}
	ok := email.Brand{Name: "Shop", Logo: email.Logo{URL: "https://shop.example/logo.png"}, Colors: email.Colors{Background: "#fff", Accent: "#D02B2A"}}
	if _, err := email.New(email.Config{Transport: server, Brand: ok, Brands: map[string]email.Brand{"shop": ok}}); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*email.Brand){
		"no name":       func(b *email.Brand) { b.Name = " " },
		"relative logo": func(b *email.Brand) { b.Logo.URL = "/logo.png" },
		"script logo":   func(b *email.Brand) { b.Logo.URL = "javascript:alert(1)" },
		"negative size": func(b *email.Brand) { b.Logo.Height = -1 },
		"named colour":  func(b *email.Brand) { b.Colors.Text = "red" },
		"short colour":  func(b *email.Brand) { b.Colors.Rule = "#12" },
		"css injection": func(b *email.Brand) { b.Colors.Accent = "#fff;background:url(https://x.example)" },
	}
	for name, change := range bad {
		b := ok
		change(&b)
		if _, err := email.New(email.Config{Transport: server, Brand: b}); err == nil {
			t.Errorf("%s: accepted as the brand", name)
		}
		if _, err := email.New(email.Config{Transport: server, Brand: ok, Brands: map[string]email.Brand{"site": b}}); err == nil {
			t.Errorf("%s: accepted in the table", name)
		}
	}
	if _, err := email.New(email.Config{Brand: ok}); err == nil {
		t.Error("no transport: accepted")
	}
}
