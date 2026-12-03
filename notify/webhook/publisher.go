package webhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"
)

// Config is a receiving inbox's producer route and the secret this producer
// signs with there.
type Config struct {
	// BaseURL is where the receiving host mounts the inbox handler.
	BaseURL string
	// Producer is this producer's name in the receiving inbox.
	Producer string
	// Secret is the producer's signing secret (ParseSecret).
	Secret string
	// HTTPClient defaults to a 15-second timeout. Redirects are never followed.
	HTTPClient *http.Client
}

// NewPublisher is a notify.Publisher that posts each batch to the receiving
// inbox's producer route, signed. A call is one attempt: the caller retries
// any error but the inbox's own refusals, 400 with notify.CodeInvalidRequest
// (notify.ErrInvalid) and 409 with notify.CodeConflict (notify.ErrConflict).
// A refused signature, a stale timestamp, a proxy's 4xx and a 5xx are other
// errors, retried until the cause is fixed. It joins no transaction.
func NewPublisher(cfg Config) (notify.Publisher, error) {
	u, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("webhook: base URL %q", cfg.BaseURL)
	}
	if !ValidProducerName(cfg.Producer) {
		return nil, fmt.Errorf("webhook: producer name %q", cfg.Producer)
	}
	secret, err := ParseSecret(cfg.Secret)
	if err != nil {
		return nil, err
	}
	h := http.Client{Timeout: 15 * time.Second}
	if cfg.HTTPClient != nil {
		h = *cfg.HTTPClient
	}
	if h.Timeout <= 0 {
		h.Timeout = 15 * time.Second
	}
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &publisher{endpoint: u.String() + "/notifications/" + cfg.Producer, secret: secret, client: &h}, nil
}

type publisher struct {
	endpoint string
	secret   Secret
	client   *http.Client
}

// change is one mutation as the producer route decodes it; the receiver
// stamps the producer's origin and visibility.
type change struct {
	Recipient       recipient       `json:"recipient"`
	Origin          origin          `json:"origin"`
	Kind            string          `json:"kind,omitempty"`
	Data            json.RawMessage `json:"data,omitempty"`
	CreatedAt       time.Time       `json:"created_at,omitzero"`
	ActionRequested bool            `json:"action_requested,omitempty"`
	Severity        string          `json:"severity,omitempty"`
	Sequence        int64           `json:"sequence"`
	Withdrawn       bool            `json:"withdrawn,omitempty"`
}

type recipient struct {
	Audience string `json:"audience"`
	ID       string `json:"id"`
}

type origin struct {
	ID string `json:"id"`
}

func (p *publisher) Publish(ctx context.Context, batch []notify.Publication, tx ...pgx.Tx) error {
	batch, err := notify.ValidatePublications(batch)
	if err != nil {
		return err
	}
	changes := make([]change, len(batch))
	for i, n := range batch {
		changes[i] = change{Recipient: recipient{"user", n.RecipientID}, Origin: origin{n.ID}, Kind: n.Kind, Data: n.Data,
			CreatedAt: n.CreatedAt, ActionRequested: n.ActionRequested, Severity: n.Severity, Sequence: n.Sequence}
	}
	return p.send(ctx, changes, tx)
}

func (p *publisher) Withdraw(ctx context.Context, batch []notify.Withdrawal, tx ...pgx.Tx) error {
	batch, err := notify.ValidateWithdrawals(batch)
	if err != nil {
		return err
	}
	changes := make([]change, len(batch))
	for i, w := range batch {
		changes[i] = change{Recipient: recipient{"user", w.RecipientID}, Origin: origin{w.ID}, Sequence: w.Sequence, Withdrawn: true}
	}
	return p.send(ctx, changes, tx)
}

func (p *publisher) send(ctx context.Context, changes []change, tx []pgx.Tx) error {
	if len(tx) > 0 {
		return fmt.Errorf("%w: an HTTP publisher joins no transaction", notify.ErrInvalid)
	}
	if len(changes) == 0 {
		return nil
	}
	body, err := encode(changes)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The same batch is the same message: a retry keeps its id.
	digest := sha256.Sum256(body)
	Sign(req.Header, p.secret, "msg_"+hex.EncodeToString(digest[:16]), time.Now(), body)
	res, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var answer struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &answer)
	switch {
	case res.StatusCode == http.StatusBadRequest && answer.Error.Code == notify.CodeInvalidRequest:
		return fmt.Errorf("%w: the inbox refused the batch: %s", notify.ErrInvalid, answer.Error.Message)
	case res.StatusCode == http.StatusConflict && answer.Error.Code == notify.CodeConflict:
		return fmt.Errorf("%w: the inbox: %s", notify.ErrConflict, answer.Error.Message)
	}
	return fmt.Errorf("webhook: the inbox answered HTTP %d %q", res.StatusCode, answer.Error.Code)
}

// encode is a batch's body, {"mutations": [...]}, within MaxBatchBytes.
func encode(changes []change) ([]byte, error) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	// HTML escaping would inflate a valid batch past the receiver's bound.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Mutations []change `json:"mutations"`
	}{changes}); err != nil {
		return nil, err
	}
	if body.Len() > MaxBatchBytes {
		return nil, fmt.Errorf("%w: batch exceeds %d bytes", notify.ErrInvalid, MaxBatchBytes)
	}
	return body.Bytes(), nil
}
