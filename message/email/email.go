// Package email sends a message.Message as email: one built-in layout,
// HTML with a plain-text part, through helpers/smtp.
//
//	server, err := smtp.New(smtp.Config{Host: host, Username: user, Password: pass, From: "Shop <support@shop.example>"})
//	sender, err := email.New(email.Config{Transport: server, AppName: "Shop"})
package email

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/mail"
	"net/textproto"
	"strings"

	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/smtp"
)

// Transport hands a rendered email to the mail server: *smtp.Sender.
type Transport interface {
	Send(context.Context, smtp.Message) error
	CheckHealth(context.Context) error
}

// Config is the transport and what the layout shows of the sending site.
type Config struct {
	Transport Transport
	// AppName heads every email.
	AppName string
	// LogoURL, when set, is shown above the card instead of AppName.
	LogoURL string
	// Footer is the small print under the card, such as the legal address.
	Footer string
}

// Sender is a message.Sender for email.
type Sender struct{ cfg Config }

var _ message.Sender = (*Sender)(nil)

// New checks cfg. It does not connect.
func New(cfg Config) (*Sender, error) {
	if cfg.Transport == nil {
		return nil, errors.New("email: a transport is required")
	}
	if strings.TrimSpace(cfg.AppName) == "" {
		return nil, errors.New("email: an app name is required")
	}
	return &Sender{cfg: cfg}, nil
}

// Send renders m and sends it to m.To.Email (message.ErrNoAddress without
// one). A 5xx to RCPT TO is message.Refuse("rejected").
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
	out := smtp.Message{To: m.To.Email, Subject: m.Title, Text: c.Text, HTML: c.HTML}
	if m.From != nil {
		out.From = &mail.Address{Name: m.From.Name, Address: m.From.Email}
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

// Render lays m out: the title, the body's paragraphs, the shown fields (a
// code large), the link as a button and as text, and the footer.
func Render(cfg Config, m message.Message) (Content, error) {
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
	if cfg.Footer != "" {
		text = append(text, "-- \n"+cfg.Footer)
	}
	lang := m.Locale
	if lang == "" {
		lang = "en"
	}
	var html bytes.Buffer
	err := layout.Execute(&html, view{Lang: lang, App: cfg.AppName, Logo: cfg.LogoURL, Footer: cfg.Footer,
		Title: m.Title, Paragraphs: paragraphs, Fields: fields, Link: m.Link, LinkLabel: label(m.Link)})
	if err != nil {
		return Content{}, fmt.Errorf("email: render: %w", err)
	}
	return Content{Text: strings.Join(text, "\n\n") + "\n", HTML: html.String()}, nil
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
	Lang, App, Logo, Footer, Title string
	Paragraphs                     []string
	Fields                         []message.Field
	Link                           *message.Link
	LinkLabel                      string
}

const font = `-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif`
const mono = `ui-monospace,SFMono-Regular,Menlo,Consolas,monospace`

var layout = template.Must(template.New("email").Funcs(template.FuncMap{"code": func(t message.FieldType) bool { return t == message.FieldCode }}).Parse(`<!doctype html>
<html lang="{{.Lang}}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="light dark">
<meta name="supported-color-schemes" content="light dark">
<title>{{.Title}}</title>
</head>
<body style="margin:0;padding:0;-webkit-text-size-adjust:100%">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0">
<tr><td align="center" style="padding:32px 16px">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:480px">
<tr><td align="center" style="padding:0 0 20px;font-family:` + font + `;font-size:20px;line-height:28px;font-weight:700">{{if .Logo}}<img src="{{.Logo}}" alt="{{.App}}" height="40" style="display:block;height:40px;border:0">{{else}}{{.App}}{{end}}</td></tr>
<tr><td style="padding:32px 24px 8px;border:1px solid #d9d9d9;border-color:rgba(128,128,128,.35);border-radius:12px">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0">
<tr><td style="padding:0 0 16px;font-family:` + font + `"><h1 style="margin:0;font-size:24px;line-height:32px;font-weight:700">{{.Title}}</h1></td></tr>
{{range .Paragraphs}}<tr><td style="padding:0 0 16px;font-family:` + font + `;font-size:16px;line-height:24px;white-space:pre-line">{{.}}</td></tr>
{{end}}{{range .Fields}}{{if code .Type}}<tr><td style="padding:8px 0 24px;font-family:` + font + `;font-size:14px;line-height:20px">{{.Label}}<div style="margin-top:8px;padding:16px;border-radius:8px;background-color:#efefef;background-color:rgba(128,128,128,.14);text-align:center;font-family:` + mono + `;font-size:32px;line-height:40px;font-weight:700;letter-spacing:8px;word-break:break-all">{{.Value}}</div></td></tr>
{{else}}<tr><td style="padding:0 0 8px;font-family:` + font + `;font-size:16px;line-height:24px"><span style="opacity:.7">{{.Label}}</span><br>{{.Value}}</td></tr>
{{end}}{{end}}{{with .Link}}<tr><td style="padding:16px 0 12px"><a href="{{.URL}}" style="display:inline-block;padding:12px 24px;border-radius:8px;background-color:#2563eb;font-family:` + font + `;font-size:16px;line-height:20px;font-weight:600;color:#ffffff;text-decoration:none">{{$.LinkLabel}}</a></td></tr>
<tr><td style="padding:0 0 24px;font-family:` + font + `;font-size:13px;line-height:20px;word-break:break-all"><a href="{{.URL}}" style="color:#2563eb">{{.URL}}</a></td></tr>
{{end}}</table>
</td></tr>
{{if .Footer}}<tr><td align="center" style="padding:20px 0 0;font-family:` + font + `;font-size:12px;line-height:18px;opacity:.7;white-space:pre-line">{{.Footer}}</td></tr>
{{end}}</table>
</td></tr>
</table>
</body>
</html>
`))
