// Package twilio sends a message.Message as an SMS through Twilio's
// Messaging API and confirms delivery before Send returns.
//
//	sms, err := twilio.New(twilio.Config{AccountSID: sid, AuthToken: token, MessagingServiceSID: service, Domain: "shop.example"})
package twilio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/open-rails/helpers/message"
)

const (
	messagesURLFormat = twilioAPI + "/Accounts/%s/Messages.json"
	messageURLFormat  = twilioAPI + "/Accounts/%s/Messages/%s.json"

	// deliveryConfirmTimeout is how long Send polls an accepted message for a
	// verdict, so a refused delivery (such as 30032, an unverified toll-free
	// sender) is an error instead of a silent enqueue.
	deliveryConfirmTimeout = 12 * time.Second
	defaultPollInterval    = 750 * time.Millisecond
	// maxBody is Twilio's limit on one message's body, in characters.
	maxBody = 1600
)

// Config is a Twilio account and Messaging Service. AccountSID, AuthToken
// and MessagingServiceSID are required.
type Config struct {
	AccountSID          string
	AuthToken           string
	MessagingServiceSID string
	// Domain is the site's host. A message with a code ends with
	// "@Domain #code", so the browser offers the code only on that origin
	// (WebOTP).
	Domain string
	// Client sends the API requests (default: a 10-second timeout).
	Client *http.Client
	// DeliveryPollInterval is the gap between delivery polls (default 750ms).
	DeliveryPollInterval time.Duration
	// Logger receives CheckHealth's warnings (default slog.Default()).
	Logger *slog.Logger
}

// Sender is a message.Sender for SMS.
type Sender struct {
	accountSID          string
	authToken           string
	messagingServiceSID string
	domain              string
	client              *http.Client
	pollInterval        time.Duration
	log                 *slog.Logger

	refusedWarning, unknownWarning changeWarner
}

var _ message.Sender = (*Sender)(nil)

// New checks cfg. It does not connect.
func New(cfg Config) (*Sender, error) {
	s := &Sender{
		accountSID:          strings.TrimSpace(cfg.AccountSID),
		authToken:           strings.TrimSpace(cfg.AuthToken),
		messagingServiceSID: strings.TrimSpace(cfg.MessagingServiceSID),
		domain:              strings.TrimSpace(cfg.Domain),
		client:              cfg.Client,
		pollInterval:        cfg.DeliveryPollInterval,
		log:                 cfg.Logger,
	}
	switch {
	case s.accountSID == "":
		return nil, errors.New("twilio: account SID is required")
	case s.authToken == "":
		return nil, errors.New("twilio: auth token is required")
	case s.messagingServiceSID == "":
		return nil, errors.New("twilio: messaging service SID is required")
	}
	if s.client == nil {
		s.client = &http.Client{Timeout: 10 * time.Second}
	}
	if s.pollInterval <= 0 {
		s.pollInterval = defaultPollInterval
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s, nil
}

// Send texts m to m.To.Phone (message.ErrNoAddress without one) and waits
// up to 12 seconds for a verdict: a definite failure is an error, a message
// still in flight is not. Twilio's refusals of the number itself are
// message.Refuse.
func (s *Sender) Send(ctx context.Context, m message.Message) error {
	to := strings.TrimSpace(m.To.Phone)
	if to == "" {
		return message.ErrNoAddress
	}
	if err := m.Validate(); err != nil {
		return err
	}
	body := Text(m, s.domain)
	if n := utf8.RuneCountInString(body); n > maxBody {
		return fmt.Errorf("twilio: the text is %d characters; Twilio takes %d", n, maxBody)
	}
	form := url.Values{}
	form.Set("To", to)
	form.Set("Body", body)
	form.Set("MessagingServiceSid", s.messagingServiceSID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf(messagesURLFormat, s.accountSID), strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.accountSID, s.authToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("twilio: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var created messageResource
		_ = json.NewDecoder(resp.Body).Decode(&created)
		return s.confirmDelivery(ctx, created)
	}
	var e struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.NewDecoder(resp.Body).Decode(&e) == nil {
		if refusal := destinationRefusal(e.Code); refusal != nil {
			return refusal
		}
		if e.Code != 0 || strings.TrimSpace(e.Message) != "" {
			return fmt.Errorf("twilio: messaging error %d: %s", e.Code, e.Message)
		}
	}
	return fmt.Errorf("twilio: messaging error: status %d", resp.StatusCode)
}

// Text is m as an SMS: the body (else the title), the shown fields, the
// link, and "@domain #code" when m has a code and domain is set.
func Text(m message.Message, domain string) string {
	lines := []string{strings.TrimSpace(m.Body)}
	if lines[0] == "" {
		lines[0] = strings.TrimSpace(m.Title)
	}
	for _, f := range m.Shown() {
		if f.Type == message.FieldCode && strings.Contains(lines[0], f.Value) {
			continue
		}
		lines = append(lines, f.Label+": "+f.Value)
	}
	if m.Link != nil {
		lines = append(lines, m.Link.URL)
	}
	if code := m.Code(); code != "" && domain != "" {
		lines = append(lines, "", "@"+domain+" #"+code)
	}
	return strings.Join(lines, "\n")
}

// destinationRefusal is Twilio's refusal of the number itself, at create or
// as the delivery error; nil for any other code. The account's Geo
// Permissions and SMS Pumping Protection are set in the Twilio console.
func destinationRefusal(code int) error {
	reason := ""
	switch code {
	case 30450, 30453: // SMS Pumping Protection (Advanced, Basic)
		reason = "provider_blocked"
	case 21408: // Geo Permissions: the region is not enabled
		reason = "region_not_enabled"
	case 21610: // the recipient replied STOP
		reason = "opted_out"
	case 21614: // not a mobile number
		reason = "not_mobile"
	case 21211: // not a valid number
		reason = "invalid_number"
	case 21612, 30005, 30006: // no route, unknown handset, landline or unreachable carrier
		reason = "unreachable"
	default:
		return nil
	}
	return message.Refuse(reason)
}

// messageResource is what Send reads of a Twilio Message.
type messageResource struct {
	SID          string `json:"sid"`
	Status       string `json:"status"`
	ErrorCode    *int   `json:"error_code"`
	ErrorMessage string `json:"error_message"`
}

func delivered(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "delivered", "sent", "received":
		return true
	}
	return false
}

func undelivered(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "undelivered", "failed", "canceled":
		return true
	}
	return false
}

func deliveryFailure(m messageResource) error {
	code := 0
	if m.ErrorCode != nil {
		code = *m.ErrorCode
	}
	if refusal := destinationRefusal(code); refusal != nil {
		return refusal
	}
	detail := strings.TrimSpace(m.ErrorMessage)
	if detail == "" {
		detail = errorHint(code)
	}
	return fmt.Errorf("twilio: SMS not delivered (status=%s, error_code=%d): %s", m.Status, code, detail)
}

// errorHint explains the commonest silent-undelivered codes.
func errorHint(code int) string {
	switch code {
	case 30032:
		return "toll-free number is not verified (complete Twilio toll-free verification)"
	case 30034:
		return "A2P 10DLC campaign is not registered or approved for this number"
	case 30007:
		return "message filtered or blocked by the carrier"
	default:
		return "see Twilio message error code"
	}
}

// confirmDelivery polls until a verdict or deliveryConfirmTimeout. Only a
// definite failure is an error: a message in flight at the deadline, a
// cancelled ctx or a missing SID never fail a working send.
func (s *Sender) confirmDelivery(ctx context.Context, created messageResource) error {
	if undelivered(created.Status) {
		return deliveryFailure(created)
	}
	if delivered(created.Status) || strings.TrimSpace(created.SID) == "" {
		return nil
	}
	deadline := time.Now().Add(deliveryConfirmTimeout)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.pollInterval):
		}
		var m messageResource
		err := s.apiGet(ctx, fmt.Sprintf(messageURLFormat, s.accountSID, url.PathEscape(created.SID)), &m)
		if err == nil && undelivered(m.Status) {
			return deliveryFailure(m)
		}
		if err == nil && delivered(m.Status) || time.Now().After(deadline) {
			return nil
		}
	}
}

// changeWarner logs a health warning once per change of its state.
type changeWarner struct {
	mu   sync.Mutex
	last string
}

// warn records state and logs msg when state is new and not "".
func (w *changeWarner) warn(ctx context.Context, log *slog.Logger, state, msg string, args ...any) {
	w.mu.Lock()
	changed := state != w.last
	w.last = state
	w.mu.Unlock()
	if changed && state != "" {
		log.WarnContext(ctx, msg, args...)
	}
}

// reset forgets the state, so its next warning logs again.
func (w *changeWarner) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = ""
}
