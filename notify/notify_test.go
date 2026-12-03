package notify

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const alice = "e75c6e8f-7ef2-4489-a2d1-a798eecc8aba"

func TestOneRecipientIDRuleForPublicationsAndWithdrawals(t *testing.T) {
	for _, test := range []struct {
		name, id, want string
	}{
		{"canonical", alice, alice},
		{"uppercase", "E75C6E8F-7EF2-4489-A2D1-A798EECC8ABA", alice},
		{"hyphenless", "e75c6e8f7ef24489a2d1a798eecc8aba", alice},
		{"braces", "{e75c6e8f-7ef2-4489-a2d1-a798eecc8aba}", alice},
		{"zero UUID", "00000000-0000-0000-0000-000000000000", ""},
		{"opaque", "site:customer-42", ""},
		{"padded", " " + alice, ""},
		{"empty", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			created := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
			pub, pubErr := ValidatePublication(Publication{RecipientID: test.id, ID: "issue", Sequence: 1, Kind: "receipt", CreatedAt: created})
			w, wErr := ValidateWithdrawal(Withdrawal{RecipientID: test.id, ID: "issue", Sequence: 1})
			id, idErr := CanonicalID(test.id)
			if test.want == "" {
				if !errors.Is(pubErr, ErrInvalid) || !errors.Is(wErr, ErrInvalid) || !errors.Is(idErr, ErrInvalid) {
					t.Fatalf("accepted %q: %v %v %v", test.id, pubErr, wErr, idErr)
				}
				return
			}
			if pubErr != nil || wErr != nil || idErr != nil || pub.RecipientID != test.want || w.RecipientID != test.want || id != test.want {
				t.Fatalf("%q: publication %q %v, withdrawal %q %v, canonical %q %v", test.id, pub.RecipientID, pubErr, w.RecipientID, wErr, id, idErr)
			}
		})
	}
}

func TestPublicationAllowsFutureKindsAndRejectsUnsafeShapes(t *testing.T) {
	base := Publication{RecipientID: alice, ID: "event", Sequence: 1, Kind: "future.kind",
		CreatedAt: time.Date(2026, 12, 3, 1, 2, 3, 4567, time.FixedZone("x", 3600))}
	valid, err := ValidatePublication(base)
	if err != nil || string(valid.Data) != "{}" || valid.CreatedAt != time.Date(2026, 12, 3, 0, 2, 3, 4000, time.UTC) {
		t.Fatalf("extensible kind: %+v %v", valid, err)
	}
	for name, change := range map[string]func(*Publication){
		"no kind":           func(p *Publication) { p.Kind = " " },
		"no created time":   func(p *Publication) { p.CreatedAt = time.Time{} },
		"long severity":     func(p *Publication) { p.Severity = strings.Repeat("s", 65) },
		"NUL in ID":         func(p *Publication) { p.ID = "a\x00b" },
		"long ID":           func(p *Publication) { p.ID = strings.Repeat("i", 513) },
		"array":             func(p *Publication) { p.Data = []byte(`[]`) },
		"null":              func(p *Publication) { p.Data = []byte(`null`) },
		"not JSON":          func(p *Publication) { p.Data = []byte(`{`) },
		"over 64 KiB":       func(p *Publication) { p.Data = []byte(`{"a":"` + strings.Repeat("x", 64<<10) + `"}`) },
		"NUL in data":       func(p *Publication) { p.Data = []byte(`{"a":["ok",{"b":"x\u0000y"}]}`) },
		"NUL in a key":      func(p *Publication) { p.Data = []byte(`{"a\u0000":1}`) },
		"zero sequence":     func(p *Publication) { p.Sequence = 0 },
		"no recipient":      func(p *Publication) { p.RecipientID = "" },
		"negative sequence": func(p *Publication) { p.Sequence = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			p := base
			change(&p)
			if _, err := ValidatePublication(p); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid publication accepted: %v", err)
			}
		})
	}
	data := json.RawMessage(`{"retries_left":2}`)
	if got, err := ValidatePublication(Publication{RecipientID: alice, ID: "event", Sequence: 1, Kind: "k", CreatedAt: time.Now(), Data: data}); err != nil || string(got.Data) != string(data) {
		t.Fatalf("data changed: %s %v", got.Data, err)
	}
}

// Every change carries its producer's sequence; one batch names each notice
// once, whatever spelling of its recipient it uses.
func TestABatchNamesEachNoticeOnceWithItsSequence(t *testing.T) {
	created := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	upper := "E75C6E8F-7EF2-4489-A2D1-A798EECC8ABA"
	pubs, err := ValidatePublications([]Publication{{RecipientID: upper, ID: "renewal:1", Sequence: 7, Kind: "payment_failed", CreatedAt: created},
		{RecipientID: alice, ID: "renewal:2", Sequence: 8, Kind: "payment_failed", CreatedAt: created}})
	if err != nil || len(pubs) != 2 || pubs[0].Sequence != 7 || pubs[1].Sequence != 8 || pubs[0].RecipientID != alice {
		t.Fatalf("publications: %+v %v", pubs, err)
	}
	if _, err := ValidatePublications([]Publication{{RecipientID: alice, ID: "renewal:1", Sequence: 1, Kind: "payment_failed", CreatedAt: created},
		{RecipientID: upper, ID: "renewal:1", Sequence: 2, Kind: "payment_failed", CreatedAt: created}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a notice published twice in one batch: %v", err)
	}
	ws, err := ValidateWithdrawals([]Withdrawal{{RecipientID: upper, ID: "renewal:1", Sequence: 9}})
	if err != nil || len(ws) != 1 || ws[0].Sequence != 9 || ws[0].RecipientID != alice {
		t.Fatalf("withdrawals: %+v %v", ws, err)
	}
	if _, err := ValidateWithdrawals([]Withdrawal{{RecipientID: upper, ID: "renewal:1", Sequence: 1}, {RecipientID: alice, ID: "renewal:1", Sequence: 2}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a notice withdrawn twice in one batch: %v", err)
	}
	if _, err := ValidatePublications([]Publication{{RecipientID: alice, ID: "renewal:1", Kind: "payment_failed", CreatedAt: created}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a publication without a sequence: %v", err)
	}
	if _, err := ValidateWithdrawals([]Withdrawal{{RecipientID: alice, ID: "renewal:1"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a withdrawal without a sequence: %v", err)
	}
	many := make([]Withdrawal, MaxMutations+1)
	for i := range many {
		many[i] = Withdrawal{RecipientID: alice, ID: "n:" + string(rune('a'+i%26)) + strings.Repeat("x", i/26), Sequence: 1}
	}
	if ws, err := ValidateWithdrawals(many[:MaxMutations]); err != nil || len(ws) != MaxMutations {
		t.Fatalf("a full batch: %d %v", len(ws), err)
	}
	if _, err := ValidateWithdrawals(many); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an oversized batch: %v", err)
	}
}
