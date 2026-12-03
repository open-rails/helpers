package webhook

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"
)

const alice = "e75c6e8f-7ef2-4489-a2d1-a798eecc8aba"

// receiver is a producer route: it verifies each delivery with Verify and
// answers what the test sets.
type receiver struct {
	t      *testing.T
	secret Secret
	mu     sync.Mutex
	status int
	code   string
	got    []delivery
}

type delivery struct {
	path, id, body string
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxBatchBytes))
	if err != nil {
		r.t.Errorf("read: %v", err)
	}
	id, err := Verify(req.Header, raw, time.Now(), r.secret)
	if err != nil {
		r.t.Errorf("verify: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, delivery{req.URL.Path, id, string(raw)})
	if r.status == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.status)
	_, _ = io.WriteString(w, `{"error":{"code":"`+r.code+`","message":"refused"}}`)
}

func (r *receiver) answer(status int, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.code = status, code
}

func (r *receiver) deliveries() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]delivery(nil), r.got...)
}

func TestSignedPublisherPostsTheBatchTheInboxDecodes(t *testing.T) {
	raw := NewSecret()
	secret, err := ParseSecret(raw)
	if err != nil {
		t.Fatal(err)
	}
	rcv := &receiver{t: t, secret: secret}
	srv := httptest.NewServer(rcv)
	defer srv.Close()
	p, err := NewPublisher(Config{BaseURL: srv.URL + "/inbox/", Producer: "billing", Secret: raw})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	created := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	pub := notify.Publication{RecipientID: strings.ToUpper(alice), ID: "renewal:1", Sequence: 7, Kind: "payment_failed",
		Data: json.RawMessage(`{"note":"<b>&"}`), CreatedAt: created, ActionRequested: true, Severity: "warning"}

	if err := p.Publish(ctx, []notify.Publication{pub}); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx, []notify.Publication{pub}); err != nil {
		t.Fatal(err)
	}
	if err := p.Withdraw(ctx, []notify.Withdrawal{{RecipientID: alice, ID: "renewal:1", Sequence: 8}}); err != nil {
		t.Fatal(err)
	}
	got := rcv.deliveries()
	if len(got) != 3 || got[0].path != "/inbox/notifications/billing" {
		t.Fatalf("deliveries: %+v", got)
	}
	if got[0].id != got[1].id || got[0].id == got[2].id || !strings.HasPrefix(got[0].id, "msg_") {
		t.Fatalf("a retry must keep its message id, another batch must not: %q %q %q", got[0].id, got[1].id, got[2].id)
	}
	// Unescaped HTML keeps a valid batch within the receiver's bound.
	want := `{"mutations":[{"recipient":{"audience":"user","id":"` + alice + `"},"origin":{"id":"renewal:1"},"kind":"payment_failed",` +
		`"data":{"note":"<b>&"},"created_at":"2026-12-03T00:00:00Z","action_requested":true,"severity":"warning","sequence":7}]}` + "\n"
	if got[0].body != want {
		t.Fatalf("publication\n got %s\nwant %s", got[0].body, want)
	}
	if want := `{"mutations":[{"recipient":{"audience":"user","id":"` + alice + `"},"origin":{"id":"renewal:1"},"sequence":8,"withdrawn":true}]}` + "\n"; got[2].body != want {
		t.Fatalf("withdrawal\n got %s\nwant %s", got[2].body, want)
	}

	t.Run("the inbox's refusals are final, anything else is retried", func(t *testing.T) {
		for _, c := range []struct {
			status int
			code   string
			final  error
		}{
			{http.StatusBadRequest, notify.CodeInvalidRequest, notify.ErrInvalid},
			{http.StatusConflict, notify.CodeConflict, notify.ErrConflict},
			{http.StatusBadRequest, "malformed_batch", nil},
			{http.StatusUnauthorized, "invalid_signature", nil},
			{http.StatusConflict, "", nil},
			{http.StatusBadGateway, "", nil},
			{http.StatusFound, "", nil},
		} {
			rcv.answer(c.status, c.code)
			err := p.Publish(ctx, []notify.Publication{pub})
			final := errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict)
			if err == nil || c.final != nil && !errors.Is(err, c.final) || c.final == nil && final {
				t.Errorf("HTTP %d %q: %v", c.status, c.code, err)
			}
		}
		rcv.answer(0, "")
	})

	t.Run("a batch the inbox would refuse never leaves", func(t *testing.T) {
		before := len(rcv.deliveries())
		var tx pgx.Tx
		if err := p.Publish(ctx, []notify.Publication{pub}, tx); !errors.Is(err, notify.ErrInvalid) {
			t.Errorf("a transaction: %v", err)
		}
		if err := p.Publish(ctx, []notify.Publication{pub, pub}); !errors.Is(err, notify.ErrInvalid) {
			t.Errorf("a notice twice: %v", err)
		}
		oversized := pub
		oversized.Data = json.RawMessage(`{"pad":"` + strings.Repeat("x", 64<<10) + `"}`)
		if err := p.Publish(ctx, []notify.Publication{oversized}); !errors.Is(err, notify.ErrInvalid) {
			t.Errorf("data over 64 KiB: %v", err)
		}
		many := make([]notify.Publication, notify.MaxMutations+1)
		for i := range many {
			many[i] = pub
			many[i].ID = "many:" + strings.Repeat("i", i+1)
		}
		if err := p.Publish(ctx, many); !errors.Is(err, notify.ErrInvalid) {
			t.Errorf("a batch over MaxMutations: %v", err)
		}
		if err := p.Publish(ctx, nil); err != nil {
			t.Errorf("an empty batch: %v", err)
		}
		if after := len(rcv.deliveries()); after != before {
			t.Errorf("%d refused batches were sent", after-before)
		}
	})
}

func TestPublisherConfig(t *testing.T) {
	secret := NewSecret()
	for name, cfg := range map[string]Config{
		"no scheme":      {BaseURL: "inbox.example", Producer: "billing", Secret: secret},
		"credentials":    {BaseURL: "https://u:p@inbox.example", Producer: "billing", Secret: secret},
		"query":          {BaseURL: "https://inbox.example?x=1", Producer: "billing", Secret: secret},
		"other scheme":   {BaseURL: "ftp://inbox.example", Producer: "billing", Secret: secret},
		"producer case":  {BaseURL: "https://inbox.example", Producer: "Billing", Secret: secret},
		"producer slash": {BaseURL: "https://inbox.example", Producer: "a/b", Secret: secret},
		"short secret":   {BaseURL: "https://inbox.example", Producer: "billing", Secret: "whsec_AAAA"},
	} {
		if _, err := NewPublisher(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, name := range []string{"a", "billing", "open-rails_2", "a" + strings.Repeat("b", 63)} {
		if !ValidProducerName(name) {
			t.Errorf("refused %q", name)
		}
	}
	for _, name := range []string{"", "2fa", "-a", "a b", "a.b", "a" + strings.Repeat("b", 64)} {
		if ValidProducerName(name) {
			t.Errorf("accepted %q", name)
		}
	}
}
