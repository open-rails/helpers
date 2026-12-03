// Package email sends a message.Message as email: one built-in layout in the
// sending site's brand, HTML with a plain-text part, through helpers/smtp.
//
//	server, err := smtp.New(smtp.Config{Host: host, Username: user, Password: pass, From: "Shop <support@shop.example>"})
//	sender, err := email.New(email.Config{Transport: server, Brand: email.Brand{Name: "Shop"}})
package email

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/mail"
	"net/textproto"
	"net/url"
	"regexp"
	"strings"

	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/smtp"
)

// Transport hands a rendered email to the mail server: *smtp.Sender.
type Transport interface {
	Send(context.Context, smtp.Message) error
	CheckHealth(context.Context) error
}

// Config is the transport and the look of each site that sends.
type Config struct {
	Transport Transport
	// Brand is the look of a message that names no brand, or one Brands
	// lacks.
	Brand Brand
	// Brands is the look of each brand a message names
	// (message.Message.Brand), such as one per site a host serves.
	Brands map[string]Brand
}

// Brand is what an email shows of the site that sends it.
type Brand struct {
	// Name heads the email when there is no logo, and is the logo's text.
	Name string
	Logo Logo
	// Footer is the small print, such as a support or legal address.
	Footer string
	Colors Colors
}

// Logo is an image heading the email in place of the name.
type Logo struct {
	// URL is an absolute http(s) URL; empty shows the name.
	URL string
	// Width and Height are in pixels; 0 is 160 by 40.
	Width, Height int
}

// Colors is the email's palette, each a hex colour such as "#d02b2a"; empty
// is the default named.
type Colors struct {
	// Background is #ffffff.
	Background string
	// Text is #11161d.
	Text string
	// Muted, field labels and the footer, is #636972.
	Muted string
	// Rule, the lines between parts, is #dcdfe3.
	Rule string
	// Accent, the name and the button, is #2563eb.
	Accent string
}

// Sender is a message.Sender for email.
type Sender struct{ cfg Config }

var _ message.Sender = (*Sender)(nil)

// New checks cfg. It does not connect.
func New(cfg Config) (*Sender, error) {
	if cfg.Transport == nil {
		return nil, errors.New("email: a transport is required")
	}
	if err := cfg.Brand.check(); err != nil {
		return nil, err
	}
	for key, b := range cfg.Brands {
		if err := b.check(); err != nil {
			return nil, fmt.Errorf("%w (brand %q)", err, key)
		}
	}
	cfg.Brands = maps.Clone(cfg.Brands)
	return &Sender{cfg: cfg}, nil
}

var hex = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

func (b Brand) check() error {
	if strings.TrimSpace(b.Name) == "" {
		return errors.New("email: a brand name is required")
	}
	if b.Logo.URL != "" {
		u, err := url.Parse(b.Logo.URL)
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
			return fmt.Errorf("email: logo %q must be an absolute http(s) URL", b.Logo.URL)
		}
	}
	if b.Logo.Width < 0 || b.Logo.Height < 0 {
		return errors.New("email: a logo size is not negative")
	}
	for _, c := range []string{b.Colors.Background, b.Colors.Text, b.Colors.Muted, b.Colors.Rule, b.Colors.Accent} {
		if c != "" && !hex.MatchString(c) {
			return fmt.Errorf("email: colour %q must be #rgb or #rrggbb", c)
		}
	}
	return nil
}

// Send renders m in its brand and sends it to m.To.Email
// (message.ErrNoAddress without one). A 5xx to RCPT TO is
// message.Refuse("rejected").
func (s *Sender) Send(ctx context.Context, m message.Message) error {
	if strings.TrimSpace(m.To.Email) == "" {
		return message.ErrNoAddress
	}
	if err := m.Validate(); err != nil {
		return err
	}
	c, err := Render(s.cfg, m)
	if err != nil {
		return err
	}
	out := smtp.Message{To: m.To.Email, Subject: m.Title, Text: c.Text, HTML: c.HTML, Unsubscribe: m.Unsubscribe}
	if m.From != nil {
		out.From = &mail.Address{Name: m.From.Name, Address: m.From.Email}
	}
	if m.ReplyTo != nil {
		out.ReplyTo = &mail.Address{Name: m.ReplyTo.Name, Address: m.ReplyTo.Email}
	}
	err = s.cfg.Transport.Send(ctx, out)
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 && strings.Contains(err.Error(), "RCPT TO") {
		return fmt.Errorf("%w: %w", message.Refuse("rejected"), err)
	}
	return err
}

// CheckHealth is the transport's.
func (s *Sender) CheckHealth(ctx context.Context) error { return s.cfg.Transport.CheckHealth(ctx) }

// Content is a rendered email.
type Content struct {
	Text string
	HTML string
}

// Render lays m out in its brand: the logo or name, the title, the body's
// paragraphs, the shown fields (a code large), the link as a button and as
// text, the footer and a marketing message's unsubscribe link.
func Render(cfg Config, m message.Message) (Content, error) {
	b, ok := cfg.Brands[m.Brand]
	if !ok {
		b = cfg.Brand
	}
	if err := b.check(); err != nil {
		return Content{}, err
	}
	var text []string
	text = append(text, m.Title)
	paragraphs := paragraphsOf(m.Body)
	text = append(text, paragraphs...)
	fields := m.Shown()
	for _, f := range fields {
		text = append(text, f.Label+": "+f.Value)
	}
	if m.Link != nil {
		text = append(text, label(m.Link)+": "+m.Link.URL)
	}
	if b.Footer != "" {
		text = append(text, "-- \n"+b.Footer)
	}
	if m.Unsubscribe != "" {
		text = append(text, "Unsubscribe: "+m.Unsubscribe)
	}
	lang := m.Locale
	if lang == "" {
		lang = "en"
	}
	var html bytes.Buffer
	err := layout.Execute(&html, view{Lang: lang, Brand: b.withDefaults(), Title: m.Title, Paragraphs: paragraphs,
		Fields: fields, Link: m.Link, LinkLabel: label(m.Link), Unsubscribe: m.Unsubscribe})
	if err != nil {
		return Content{}, fmt.Errorf("email: render: %w", err)
	}
	return Content{Text: strings.Join(text, "\n\n") + "\n", HTML: html.String()}, nil
}

func (b Brand) withDefaults() Brand {
	or := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	or(&b.Colors.Background, "#ffffff")
	or(&b.Colors.Text, "#11161d")
	or(&b.Colors.Muted, "#636972")
	or(&b.Colors.Rule, "#dcdfe3")
	or(&b.Colors.Accent, "#2563eb")
	if b.Logo.Width == 0 {
		b.Logo.Width = 160
	}
	if b.Logo.Height == 0 {
		b.Logo.Height = 40
	}
	return b
}

func label(l *message.Link) string {
	if l == nil {
		return ""
	}
	if strings.TrimSpace(l.Label) != "" {
		return l.Label
	}
	return "Open"
}

func paragraphsOf(body string) []string {
	var out []string
	for _, p := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n\n") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type view struct {
	Lang        string
	Brand       Brand
	Title       string
	Paragraphs  []string
	Fields      []message.Field
	Link        *message.Link
	LinkLabel   string
	Unsubscribe string
}

var layout = template.Must(template.New("email").Funcs(template.FuncMap{"code": func(t message.FieldType) bool { return t == message.FieldCode }}).Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}}</title></head>
{{with .Brand}}{{$c := .Colors}}<body style="margin:0;padding:0;background:{{$c.Background}};color:{{$c.Text}};-webkit-text-size-adjust:100%;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:{{$c.Background}}"><tr><td align="center" style="padding:32px 20px">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;table-layout:fixed">
<tr><td style="padding:0 0 28px;border-bottom:1px solid {{$c.Rule}}">{{if .Logo.URL}}<img src="{{.Logo.URL}}" alt="{{.Name}}" width="{{.Logo.Width}}" height="{{.Logo.Height}}" style="display:block;max-width:100%;border:0;color:{{$c.Accent}};font-size:22px;font-weight:700">{{else}}<p style="margin:0;font-size:22px;line-height:30px;font-weight:700;color:{{$c.Accent}}">{{.Name}}</p>{{end}}</td></tr>
<tr><td style="padding:28px 0 0;font-size:16px;line-height:26px;overflow-wrap:anywhere;word-wrap:break-word">
<h1 style="margin:0 0 24px;font-size:28px;line-height:38px;font-weight:600;letter-spacing:-0.5px">{{$.Title}}</h1>
{{range $.Paragraphs}}<p style="margin:0 0 16px;white-space:pre-line">{{.}}</p>{{end}}
{{range $.Fields}}{{if code .Type}}<p dir="ltr" style="margin:28px 0;font-family:Consolas,Monaco,monospace;font-size:40px;line-height:52px;font-weight:600;letter-spacing:8px;word-break:break-all">{{.Value}}</p>{{else}}<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="table-layout:fixed"><tr><td style="width:38%;padding:12px 16px 12px 0;border-bottom:1px solid {{$c.Rule}};vertical-align:top;font-size:14px;line-height:24px;color:{{$c.Muted}}">{{.Label}}</td><td style="padding:12px 0;border-bottom:1px solid {{$c.Rule}};vertical-align:top;word-break:break-word">{{.Value}}</td></tr></table>{{end}}{{end}}
{{with $.Link}}<p style="margin:28px 0 24px"><a href="{{.URL}}" style="display:inline-block;max-width:100%;padding:12px 22px;border-radius:4px;background:{{$c.Accent}};color:#ffffff;font-weight:600;text-align:center;text-decoration:none">{{$.LinkLabel}}</a></p>{{end}}
</td></tr>
<tr><td style="padding:20px 0 0;border-top:1px solid {{$c.Rule}};color:{{$c.Muted}};font-size:13px;line-height:22px">{{if .Footer}}<p style="margin:0 0 12px;white-space:pre-line">{{.Footer}}</p>{{end}}{{with $.Link}}<p style="margin:0;word-break:break-all"><a href="{{.URL}}" style="color:{{$c.Muted}};text-decoration:underline">{{.URL}}</a></p>{{end}}{{with $.Unsubscribe}}<p style="margin:12px 0 0"><a href="{{.}}" style="color:{{$c.Muted}};text-decoration:underline">Unsubscribe</a></p>{{end}}</td></tr>
</table></td></tr></table></body>{{end}}</html>
`))
