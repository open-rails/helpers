// Package notify is the producer side of an in-app notice inbox: the Publisher
// a producer is handed and the rules every implementation applies to a batch.
// The inbox itself (User Intelligence) implements Publisher on its own
// database; notify/webhook implements it over signed HTTP.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Publisher is the producer-facing inbox channel. A notice is current state
// under a deterministic ID the producer builds: Publish shows or replaces its
// content, Withdraw removes it. Each change carries the producer's Sequence for
// that notice, strictly increasing in the producer's commit order; the inbox
// applies a change only past the notice's stored sequence, so a delayed or
// retried older change never undoes a newer one and a replay changes nothing.
// The receiving inbox binds the producer's origin and visibility. Each batch
// accepts at most MaxMutations notices, each at most once.
//
// Omit tx to apply the batch on its own. A transport on the inbox's database
// joins one supplied non-nil transaction; one over the network refuses it
// (ErrInvalid). An error wrapping ErrInvalid or ErrConflict is the batch's own
// fault and no retry fixes it; retry any other.
type Publisher interface {
	Publish(context.Context, []Publication, ...pgx.Tx) error
	Withdraw(context.Context, []Withdrawal, ...pgx.Tx) error
}

// MaxMutations bounds one atomic publication/withdrawal batch.
const MaxMutations = 100

// Publication describes one user's current notification. ID is the exact
// deterministic producer ID, not an inbox item ID or a wildcard pattern.
// Sequence orders it among the notice's changes; it is positive.
type Publication struct {
	RecipientID     string
	ID              string
	Sequence        int64
	Kind            string
	Data            json.RawMessage
	CreatedAt       time.Time
	ActionRequested bool
	Severity        string
}

// Withdrawal hides one exact producer identity, including one never published.
// The inbox keeps it as a tombstone with its Sequence, so an older publication
// cannot revive the notice; a newer one shows it again.
type Withdrawal struct {
	RecipientID string
	ID          string
	Sequence    int64
}

// A receiving inbox answers a batch's own faults with these error codes
// ({"error":{"code":…}}): 400 CodeInvalidRequest is ErrInvalid and 409
// CodeConflict is ErrConflict. A sender gives up on them alone.
const (
	CodeInvalidRequest = "invalid_request"
	CodeConflict       = "conflict"
)

// Errors a batch can never succeed with.
var (
	ErrInvalid  = errors.New("notify: invalid input")
	ErrConflict = errors.New("notify: item changed")
)

// CanonicalID returns a recipient ID in its one stored spelling: a nonzero UUID
// in lowercase hyphenated form. Every spelling uuid.Parse accepts names the
// same recipient.
func CanonicalID(id string) (string, error) {
	u, err := uuid.Parse(id)
	if err != nil || u == uuid.Nil {
		return "", fmt.Errorf("%w: recipient ID must be a nonzero UUID", ErrInvalid)
	}
	return u.String(), nil
}

// ValidatePublication normalizes a publication before durable acceptance:
// its recipient's canonical ID (CanonicalID), Data ({} when empty) and
// CreatedAt (UTC, microseconds).
func ValidatePublication(in Publication) (Publication, error) {
	w, err := ValidateWithdrawal(Withdrawal{RecipientID: in.RecipientID, ID: in.ID, Sequence: in.Sequence})
	if err != nil {
		return in, err
	}
	if !validText(in.Kind) || len(in.Severity) > 64 || strings.ContainsRune(in.Severity, 0) || in.CreatedAt.IsZero() {
		return in, fmt.Errorf("%w: kind and created time are required", ErrInvalid)
	}
	if len(in.Data) == 0 {
		in.Data = json.RawMessage(`{}`)
	}
	var object map[string]any
	if len(in.Data) > 64<<10 || json.Unmarshal(in.Data, &object) != nil || object == nil {
		return in, fmt.Errorf("%w: data must be a JSON object up to 64 KiB", ErrInvalid)
	}
	// PostgreSQL's jsonb refuses U+0000; refuse it here, not at delivery.
	if hasNUL(object) {
		return in, fmt.Errorf("%w: data must not contain U+0000", ErrInvalid)
	}
	in.RecipientID, in.CreatedAt = w.RecipientID, in.CreatedAt.UTC().Truncate(time.Microsecond)
	return in, nil
}

// ValidateWithdrawal checks an exact producer identity and its sequence and
// returns it with the recipient's canonical ID.
func ValidateWithdrawal(in Withdrawal) (Withdrawal, error) {
	id, err := CanonicalID(in.RecipientID)
	if err != nil {
		return in, err
	}
	if !validText(in.ID) {
		return in, fmt.Errorf("%w: exact ID required", ErrInvalid)
	}
	if in.Sequence < 1 {
		return in, fmt.Errorf("%w: positive producer sequence required", ErrInvalid)
	}
	in.RecipientID = id
	return in, nil
}

// ValidatePublications is ValidatePublication for a Publish batch: at most
// MaxMutations, each notice named once, whatever spelling of its recipient.
func ValidatePublications(batch []Publication) ([]Publication, error) {
	if len(batch) > MaxMutations {
		return nil, fmt.Errorf("%w: at most %d publications", ErrInvalid, MaxMutations)
	}
	out := make([]Publication, len(batch))
	seen := make(map[[2]string]bool, len(batch))
	for i, item := range batch {
		item, err := ValidatePublication(item)
		if err != nil {
			return nil, err
		}
		if err := once(seen, item.RecipientID, item.ID); err != nil {
			return nil, err
		}
		out[i] = item
	}
	return out, nil
}

// ValidateWithdrawals is ValidatePublications for a Withdraw batch.
func ValidateWithdrawals(batch []Withdrawal) ([]Withdrawal, error) {
	if len(batch) > MaxMutations {
		return nil, fmt.Errorf("%w: at most %d withdrawals", ErrInvalid, MaxMutations)
	}
	out := make([]Withdrawal, len(batch))
	seen := make(map[[2]string]bool, len(batch))
	for i, item := range batch {
		item, err := ValidateWithdrawal(item)
		if err != nil {
			return nil, err
		}
		if err := once(seen, item.RecipientID, item.ID); err != nil {
			return nil, err
		}
		out[i] = item
	}
	return out, nil
}

// once refuses a batch that names one notice twice: each gets one change.
func once(seen map[[2]string]bool, recipient, id string) error {
	key := [2]string{recipient, id}
	if seen[key] {
		return fmt.Errorf("%w: notice %q named twice in one batch", ErrInvalid, id)
	}
	seen[key] = true
	return nil
}

func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		for _, e := range v {
			if hasNUL(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range v {
			if strings.ContainsRune(k, 0) || hasNUL(e) {
				return true
			}
		}
	}
	return false
}

func validText(v string) bool {
	return strings.TrimSpace(v) != "" && len(v) <= 512 && !strings.ContainsRune(v, 0)
}
