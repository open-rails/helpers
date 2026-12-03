package twilio_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/twilio"
)

// fakeTwilio answers the Messaging API calls the sender makes; every Twilio
// host is routed to it.
type fakeTwilio struct {
	mu     sync.Mutex
	bodies map[string]string // To -> Body
	health bool
}

func (f *fakeTwilio) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if user, pass, ok := r.BasicAuth(); !ok || user != "AC1" || pass != "token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/2010-04-01/Accounts/AC1/Messages.json":
		_ = r.ParseForm()
		to := r.PostForm.Get("To")
		f.mu.Lock()
		f.bodies[to] = r.PostForm.Get("Body")
		f.mu.Unlock()
		switch to {
		case "+15550002":
			reply(400, map[string]any{"code": 21610, "message": "unsubscribed"})
		case "+15550003":
			reply(201, map[string]any{"sid": "SM3", "status": "queued"})
		default:
			reply(201, map[string]any{"sid": "SM1", "status": "queued"})
		}
	case r.URL.Path == "/2010-04-01/Accounts/AC1/Messages/SM1.json":
		reply(200, map[string]any{"sid": "SM1", "status": "delivered"})
	case r.URL.Path == "/2010-04-01/Accounts/AC1/Messages/SM3.json":
		reply(200, map[string]any{"sid": "SM3", "status": "undelivered", "error_code": 30006})
	case r.URL.Path == "/2010-04-01/Accounts/AC1.json":
		reply(200, map[string]any{"status": "active"})
	case r.URL.Path == "/v1/Services/MG1":
		reply(200, map[string]any{})
	case r.URL.Path == "/v1/Services/MG1/PhoneNumbers":
		f.mu.Lock()
		healthy := f.health
		f.mu.Unlock()
		numbers := []any{}
		if healthy {
			numbers = append(numbers, map[string]any{"sid": "PN1", "phone_number": "+12125550100"})
		}
		reply(200, map[string]any{"phone_numbers": numbers, "meta": map[string]any{}})
	case strings.HasPrefix(r.URL.Path, "/v1/Services/MG1/"):
		reply(200, map[string]any{"meta": map[string]any{}})
	default:
		reply(404, map[string]any{"code": 20404, "message": "not found"})
	}
}

// to sends every request to the test server.
type to struct{ target *url.URL }

func (t to) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = t.target.Scheme, t.target.Host
	return http.DefaultTransport.RoundTrip(r)
}

func setup(t *testing.T) (*twilio.Sender, *fakeTwilio) {
	t.Helper()
	fake := &fakeTwilio{bodies: map[string]string{}, health: true}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	s, err := twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "token", MessagingServiceSID: "MG1", Domain: "shop.example",
		Client: &http.Client{Transport: to{target}, Timeout: 5 * time.Second}, DeliveryPollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

func code(phone string) message.Message {
	return message.Message{To: message.Recipient{Phone: phone}, Category: "authkit.login_code", Title: "Sign-in code",
		Body: "Your Shop code is 123456.", Fields: []message.Field{{Label: "Code", Value: "123456", Type: message.FieldCode}}, Sensitive: true}
}

// A code is texted once, bound to the site's origin, and Send waits for
// Twilio's delivery verdict. Reply-To and brand are email's: a text ignores
// them.
func TestSendsAndConfirms(t *testing.T) {
	s, fake := setup(t)
	m := code("+15550001")
	m.ReplyTo, m.Brand = &message.Address{Email: "ana@example.com"}, "sister"
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if got, want := fake.bodies["+15550001"], "Your Shop code is 123456.\n\n@shop.example #123456"; got != want {
		t.Fatalf("body %q, want %q", got, want)
	}
}

// Twilio's refusals of the number, at create or on delivery, are message
// refusals with their reason; a message without a phone is ErrNoAddress.
func TestRefusals(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	var r *message.Refused
	if err := s.Send(ctx, code("+15550002")); !errors.As(err, &r) || r.Reason != "opted_out" {
		t.Fatalf("STOP: %v", err)
	}
	if err := s.Send(ctx, code("+15550003")); !errors.As(err, &r) || r.Reason != "unreachable" {
		t.Fatalf("undelivered: %v", err)
	}
	m := code("")
	m.To.Email = "ana@example.com"
	if err := s.Send(ctx, m); !errors.Is(err, message.ErrNoAddress) {
		t.Fatalf("no phone: %v", err)
	}
}

// Health checks the account and the service's senders without sending.
func TestHealth(t *testing.T) {
	s, fake := setup(t)
	ctx := context.Background()
	if err := s.CheckHealth(ctx); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.health = false
	fake.mu.Unlock()
	if err := s.CheckHealth(ctx); err == nil || !strings.Contains(err.Error(), "no sender") {
		t.Fatalf("a service without senders: %v", err)
	}
	if len(fake.bodies) != 0 {
		t.Fatal("health sent a message")
	}
}

func TestText(t *testing.T) {
	m := message.Message{Title: "Receipt", Fields: []message.Field{{Label: "Amount", Value: "12.50 USD"}, {Key: "order", Value: "o_1", Type: message.FieldData}},
		Link: &message.Link{URL: "https://shop.example/r/1"}}
	if got, want := twilio.Text(m, "shop.example"), "Receipt\nAmount: 12.50 USD\nhttps://shop.example/r/1"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}
