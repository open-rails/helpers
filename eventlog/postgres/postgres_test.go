package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/helpers/eventlog"
)

func database(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("EVENTLOG_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set EVENTLOG_TEST_DATABASE_URL for PostgreSQL tests")
	}
	p, err := pgxpool.New(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	schema := "eventlog_test_" + strings.ToLower(rand.Text())
	_, err = p.Exec(t.Context(), `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := p.Exec(ctx, `DROP SCHEMA `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
		p.Close()
		if err != nil {
			t.Error(err)
		}
	})
	if err = Migrate(t.Context(), p, schema); err != nil {
		t.Fatal(err)
	}
	if err = Migrate(t.Context(), p, schema); err != nil {
		t.Fatal(err)
	}
	s, err := New(p, Config{Schema: schema, Source: "product", Scope: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.EnsureScope(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, p
}
func fact(id, kind string) eventlog.Event {
	return eventlog.Event{ID: id, Type: kind, Version: 1, OccurredAt: time.Now().Add(-time.Hour), Data: []byte(`{"ok":true}`)}
}
func appendCommit(t *testing.T, s *Store, p *pgxpool.Pool, events ...eventlog.Event) {
	t.Helper()
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	for _, e := range events {
		if err = s.AppendTx(t.Context(), tx, e); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func page(t *testing.T, s *Store, q eventlog.Query) eventlog.Page {
	t.Helper()
	p, err := s.ListEvents(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func TestCommitOrderRollbackAndEmptyAdvancement(t *testing.T) {
	s, p := database(t)
	empty := page(t, s, eventlog.Query{})
	tx1, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback(t.Context())
	if err = s.AppendTx(t.Context(), tx1, fact("started-first", "a")); err != nil {
		t.Fatal(err)
	}
	appendCommit(t, s, p, fact("committed-first", "b"))
	first := page(t, s, eventlog.Query{After: empty.NextCursor})
	if len(first.Events) != 1 || first.Events[0].ID != "committed-first" {
		t.Fatalf("%#v", first)
	}
	if err = tx1.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := page(t, s, eventlog.Query{After: first.NextCursor})
	if len(second.Events) != 1 || second.Events[0].ID != "started-first" {
		t.Fatalf("late commit skipped %#v", second)
	}
	if !second.Events[0].RecordedAt.After(second.Events[0].OccurredAt) {
		t.Fatal("occurred and recorded not distinct")
	}
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AppendTx(t.Context(), tx, fact("rolled-back", "a")); err != nil {
		t.Fatal(err)
	}
	tx.Rollback(t.Context())
	last := page(t, s, eventlog.Query{After: second.NextCursor})
	if len(last.Events) != 0 {
		t.Fatal("rollback visible")
	}
	filtered := page(t, s, eventlog.Query{Types: []string{"future"}})
	if len(filtered.Events) != 0 || filtered.NextCursor == "" {
		t.Fatal("empty filter lacks cursor")
	}
	appendCommit(t, s, p, fact("third", "b"))
	next := page(t, s, eventlog.Query{Types: []string{"future"}, After: filtered.NextCursor})
	if next.NextCursor == filtered.NextCursor {
		t.Fatal("empty filtered cursor did not advance")
	}
}
func TestPaginationRetentionPruneAndScope(t *testing.T) {
	s, p := database(t)
	appendCommit(t, s, p, fact("one", "a"), fact("two", "b"), fact("three", "a"))
	first := page(t, s, eventlog.Query{Limit: 1, Types: []string{"a", "a"}})
	if len(first.Events) != 1 || !first.HasMore {
		t.Fatal(first)
	}
	second := page(t, s, eventlog.Query{Limit: 1, Types: []string{"a"}, After: first.NextCursor})
	if len(second.Events) != 1 || second.HasMore || second.Events[0].ID != "three" {
		t.Fatal(second)
	}
	_, err := s.ListEvents(t.Context(), eventlog.Query{After: first.NextCursor, Types: []string{"b"}})
	if !errors.Is(err, eventlog.ErrInvalidCursor) {
		t.Fatalf("wrong filter %v", err)
	}
	other, err := New(p, Config{Schema: s.config.Schema, Source: "product", Scope: "other"})
	if err != nil {
		t.Fatal(err)
	}
	other.EnsureScope(t.Context())
	_, err = other.ListEvents(t.Context(), eventlog.Query{After: first.NextCursor, Types: []string{"a"}})
	if !errors.Is(err, eventlog.ErrInvalidCursor) {
		t.Fatalf("wrong scope %v", err)
	}
	old := page(t, s, eventlog.Query{Limit: 1})
	s.config.Now = func() time.Time { return time.Now().Add(91 * 24 * time.Hour) }
	retained := page(t, s, eventlog.Query{})
	if len(retained.Events) != 0 {
		t.Fatal("retention depended on pruning")
	}
	_, err = s.ListEvents(t.Context(), eventlog.Query{After: old.NextCursor})
	if !errors.Is(err, eventlog.ErrExpiredCursor) {
		t.Fatalf("old cursor %v", err)
	}
	n, err := s.Prune(t.Context(), 1)
	if err != nil || n != 1 {
		t.Fatalf("bounded prune %d %v", n, err)
	}
	after := page(t, s, eventlog.Query{After: retained.NextCursor})
	if len(after.Events) != 0 {
		t.Fatal(after)
	}
	n, err = s.Prune(t.Context(), 10)
	if err != nil || n != 2 {
		t.Fatalf("prune rest %d %v", n, err)
	}
	page(t, s, eventlog.Query{After: retained.NextCursor})
}
func TestOppositeScopeOrderCommitsWithoutDeadlock(t *testing.T) {
	s, p := database(t)
	b, err := New(p, Config{Schema: s.config.Schema, Source: "product", Scope: "b"})
	if err != nil {
		t.Fatal(err)
	}
	tx1, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback(t.Context())
	tx2, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(t.Context())
	for _, x := range []struct {
		s  *Store
		tx pgx.Tx
		id string
	}{{s, tx1, "a1"}, {b, tx2, "b2"}, {b, tx1, "b1"}, {s, tx2, "a2"}} {
		if err = x.s.AppendTx(t.Context(), x.tx, fact(x.id, "x")); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 2)
	go func() { done <- tx1.Commit(ctx) }()
	go func() { done <- tx2.Commit(ctx) }()
	for range 2 {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	aPage, bPage := page(t, s, eventlog.Query{}), page(t, b, eventlog.Query{})
	if len(aPage.Events) != 2 || len(bPage.Events) != 2 {
		t.Fatal("missing events")
	}
	if aPage.Events[0].ID[1:] != bPage.Events[0].ID[1:] {
		t.Fatal("scopes interleaved")
	}
}

func TestFactsImmutableAndDuplicateRollsBack(t *testing.T) {
	s, p := database(t)
	appendCommit(t, s, p, fact("id", "a"))
	_, err := p.Exec(t.Context(), `UPDATE `+s.schema+`.eventlog_events SET data='{}'`)
	if err == nil {
		t.Fatal("event update accepted")
	}
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if err = s.AppendTx(t.Context(), tx, fact("new", "a")); err != nil {
		t.Fatal(err)
	}
	if err = s.AppendTx(t.Context(), tx, fact("id", "a")); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(t.Context()); err == nil {
		t.Fatal("duplicate committed")
	}
	result := page(t, s, eventlog.Query{})
	if len(result.Events) != 1 || result.Events[0].ID != "id" {
		t.Fatal("partial transaction survived")
	}
	cursor, _ := (eventlog.JSONCursor{}).Decode(result.NextCursor)
	cursor.Boundary = "wrong"
	_, err = s.ListEvents(t.Context(), eventlog.Query{After: (eventlog.JSONCursor{}).Encode(cursor)})
	if !errors.Is(err, eventlog.ErrExpiredCursor) {
		t.Fatalf("boundary mismatch %v", err)
	}
	cursor.Epoch = "restored"
	_, err = s.ListEvents(t.Context(), eventlog.Query{After: (eventlog.JSONCursor{}).Encode(cursor)})
	if !errors.Is(err, eventlog.ErrExpiredCursor) {
		t.Fatalf("epoch mismatch %v", err)
	}
}

func TestSQLCaptureSharesDeferredQueue(t *testing.T) {
	s, p := database(t)
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	// This is the insert a product-owned source-journal trigger performs. It uses
	// no Go AppendTx call, and cannot become visible before the domain commit.
	_, err = tx.Exec(t.Context(), `INSERT INTO `+s.schema+`.eventlog_pending(source,scope,id,event_source,event_type,version,occurred_at,data) VALUES($1,$2,'sql-fact','journal','created',1,now(),'{"from":"sql"}')`, s.config.Source, s.config.Scope)
	if err != nil {
		t.Fatal(err)
	}
	before := page(t, s, eventlog.Query{})
	if len(before.Events) != 0 {
		t.Fatal("uncommitted SQL capture visible")
	}
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := page(t, s, eventlog.Query{After: before.NextCursor})
	if len(after.Events) != 1 || after.Events[0].ID != "sql-fact" || after.Events[0].Source != "journal" {
		t.Fatalf("%#v", after)
	}
	var pending int
	if err = p.QueryRow(t.Context(), `SELECT count(*) FROM `+s.schema+`.eventlog_pending`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending survived commit: %d %v", pending, err)
	}
}

func TestImportedNonmonotonicHistoryKeepsRetainedPrefix(t *testing.T) {
	s, p := database(t)
	now := time.Now().UTC()
	s.config.Now = func() time.Time { return now }
	for i, recorded := range []time.Time{now.Add(-time.Hour), now.Add(-91 * 24 * time.Hour), now.Add(-time.Minute)} {
		_, err := p.Exec(t.Context(), `INSERT INTO `+s.schema+`.eventlog_events(source,scope,position,id,boundary,event_source,event_type,version,occurred_at,recorded_at,subject_type,subject_id,data) VALUES($1,$2,$3,$4,$4,'legacy','a',1,$5,$5,'','','{}')`, s.config.Source, s.config.Scope, i+1, []string{"young-first", "expired-later", "young-last"}[i], recorded)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := p.Exec(t.Context(), `UPDATE `+s.schema+`.eventlog_streams SET position=3,head_id='young-last' WHERE source=$1 AND scope=$2`, s.config.Source, s.config.Scope)
	if err != nil {
		t.Fatal(err)
	}
	first := page(t, s, eventlog.Query{Limit: 1})
	if len(first.Events) != 1 || first.Events[0].ID != "young-first" || !first.HasMore {
		t.Fatalf("retained earlier fact skipped: %#v", first)
	}
	second := page(t, s, eventlog.Query{After: first.NextCursor, Limit: 1})
	if len(second.Events) != 1 || second.Events[0].ID != "young-last" {
		t.Fatal(second)
	}
	n, err := s.Prune(t.Context(), 100)
	if err != nil || n != 0 {
		t.Fatalf("pruned beyond retained prefix: %d %v", n, err)
	}
	s.config.Now = func() time.Time { return now.Add(91 * 24 * time.Hour) }
	n, err = s.Prune(t.Context(), 1)
	if err != nil || n != 1 {
		t.Fatalf("prune floor: %d %v", n, err)
	}
	_, err = s.ListEvents(t.Context(), eventlog.Query{After: first.NextCursor})
	if !errors.Is(err, eventlog.ErrExpiredCursor) {
		t.Fatalf("expired prefix cursor: %v", err)
	}
}

func TestIdenticalReplayDoesNotAllocateAnotherPosition(t *testing.T) {
	s, p := database(t)
	e := fact("same", "a")
	appendCommit(t, s, p, e, e)
	before := page(t, s, eventlog.Query{})
	appendCommit(t, s, p, e)
	after := page(t, s, eventlog.Query{After: before.NextCursor})
	if len(after.Events) != 0 || after.NextCursor != before.NextCursor {
		t.Fatal("replay allocated position", after)
	}
}

func TestIndependentStorageBoundarySurvivesPageAndPrune(t *testing.T) {
	s, p := database(t)
	_, err := p.Exec(t.Context(), `INSERT INTO `+s.schema+`.eventlog_pending(source,scope,id,boundary,event_source,event_type,version,occurred_at,data) VALUES($1,$2,'1','boundary-one','catalog','created',1,now(),'{}'),($1,$2,'2','boundary-two','catalog','created',1,now(),'{}')`, s.config.Source, s.config.Scope)
	if err != nil {
		t.Fatal(err)
	}
	first := page(t, s, eventlog.Query{Limit: 1})
	if len(first.Events) != 1 || first.Events[0].ID != "1" {
		t.Fatal(first)
	}
	c, err := (eventlog.JSONCursor{}).Decode(first.NextCursor)
	if err != nil || c.Boundary != "boundary-one" {
		t.Fatalf("%#v %v", c, err)
	}
	last := page(t, s, eventlog.Query{After: first.NextCursor})
	if len(last.Events) != 1 || last.Events[0].ID != "2" {
		t.Fatal(last)
	}
	s.config.Now = func() time.Time { return time.Now().Add(91 * 24 * time.Hour) }
	n, err := s.Prune(t.Context(), 10)
	if err != nil || n != 2 {
		t.Fatalf("prune %d %v", n, err)
	}
	page(t, s, eventlog.Query{After: last.NextCursor})
}

// bulkFlush queues n facts alternating between scopes a and b in one transaction and
// returns the pending rows the flush read: rows returned by its sequential scans plus
// entries returned by its index scans, dead or alive, from the transaction's own statistics. It is deterministic, unlike wall time.
func bulkFlush(t *testing.T, s *Store, p *pgxpool.Pool, prefix string, n int) int64 {
	t.Helper()
	tx, err := p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	_, err = tx.Exec(t.Context(), `INSERT INTO `+s.schema+`.eventlog_pending(source,scope,id,event_source,event_type,version,occurred_at,data) SELECT $1,CASE WHEN i%2=0 THEN 'a' ELSE 'b' END,$2||lpad(i::text,8,'0'),'bulk','x',1,now(),'{}' FROM generate_series(1,$3::int) i`, s.config.Source, prefix, n)
	if err != nil {
		t.Fatal(err)
	}
	read := func() int64 {
		var rows int64
		if err := tx.QueryRow(t.Context(), `SELECT sum(pg_stat_get_xact_tuples_returned(r))::bigint FROM (SELECT ($1||'.eventlog_pending')::regclass::oid AS r UNION ALL SELECT indexrelid FROM pg_index WHERE indrelid=($1||'.eventlog_pending')::regclass) rels`, s.schema).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := read()
	// Fires the deferred flush now, inside the transaction, so its statistics are readable.
	if _, err = tx.Exec(t.Context(), `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	visited := read() - before
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return visited
}

func TestLargeTransactionFlushesInLinearWork(t *testing.T) {
	s, p := database(t)
	small := bulkFlush(t, s, p, "t1-", 1000)
	large := bulkFlush(t, s, p, "t2-", 4000)
	// Four times the events: linear work reads about four times the rows, quadratic sixteen.
	if large > 8*small {
		t.Fatalf("flush read %d pending rows for 1000 events and %d for 4000", small, large)
	}
	t.Logf("flush read %d pending rows for 1000 events and %d for 4000", small, large)
	bulkFlush(t, s, p, "t3-", 5000)
	// Each stream's positions run 1..count in queue order, its head is the last fact,
	// its recorded_at the last fact's, and recorded_at never goes back.
	var streams int
	var ok bool
	err := p.QueryRow(t.Context(), `WITH e AS (SELECT scope,position,id,recorded_at,
	  row_number() OVER (PARTITION BY scope ORDER BY position) AS n,
	  row_number() OVER (PARTITION BY scope ORDER BY id) AS queued,
	  lag(recorded_at) OVER (PARTITION BY scope ORDER BY position) AS prev
	  FROM `+s.schema+`.eventlog_events WHERE source=$1)
	 SELECT count(*),bool_and(st.position=c.n AND st.head_id=c.head AND st.recorded_at=c.last AND c.ok)
	 FROM `+s.schema+`.eventlog_streams st JOIN (
	  SELECT scope,count(*) AS n,(array_agg(id ORDER BY position DESC))[1] AS head,max(recorded_at) AS last,
	   bool_and(position=n AND n=queued AND (prev IS NULL OR recorded_at>=prev)) AS ok FROM e GROUP BY scope
	 ) c USING(scope) WHERE st.source=$1`, s.config.Source).Scan(&streams, &ok)
	if err != nil || streams != 2 || !ok {
		t.Fatalf("streams %d consistent %v: %v", streams, ok, err)
	}
	var events, pending int
	err = p.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM `+s.schema+`.eventlog_events),(SELECT count(*) FROM `+s.schema+`.eventlog_pending)`).Scan(&events, &pending)
	if err != nil || events != 10000 || pending != 0 {
		t.Fatalf("events %d pending %d: %v", events, pending, err)
	}
}

func TestDifferentFactUnderExistingIDIsUniqueViolation(t *testing.T) {
	s, p := database(t)
	appendCommit(t, s, p, fact("retained", "a"))
	for name, events := range map[string][]eventlog.Event{
		"retained":         {fact("new", "a"), fact("retained", "b")},
		"same transaction": {fact("twice", "a"), fact("new", "a"), fact("twice", "b")},
	} {
		tx, err := p.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if err = s.AppendTx(t.Context(), tx, e); err != nil {
				t.Fatal(err)
			}
		}
		err = tx.Commit(t.Context())
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.Message != "event ID already records a different fact" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if result := page(t, s, eventlog.Query{}); len(result.Events) != 1 {
		t.Fatalf("a failed transaction appended: %#v", result.Events)
	}
}
