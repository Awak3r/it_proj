package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestRevisionMigrationSingleton(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETACount(t, s, ctx, `SELECT count(*) FROM schema_migrations`, 5)
	for _, sql := range []string{`INSERT INTO state_revision(singleton,version) VALUES(false,0)`, `INSERT INTO state_revision(singleton,version) VALUES(true,0)`, `UPDATE state_revision SET version=-1`} {
		if _, err := s.db.Exec(ctx, sql); err == nil {
			t.Fatalf("accepted invalid counter mutation: %s", sql)
		}
	}
	notificationETAExec(t, s, ctx, `UPDATE state_revision SET version=37; DELETE FROM schema_migrations WHERE version='0005_state_revision.sql'`)
	if err := migrate(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	if revision, err := readRevision(ctx, s.db); err != nil || revision != "37" {
		t.Fatalf("migration reset revision: %s %v", revision, err)
	}
}

func TestRevisionNotificationAndCoalescing(t *testing.T) {
	tests := []struct {
		payload, schema, revision string
		force, ok                 bool
	}{
		{"public", "public", "", true, true},
		{`{"schema":"public","revision":"9007199254740993"}`, "public", "9007199254740993", false, true},
		{`{"schema":"other","revision":"2"}`, "public", "", false, false},
		{`{"schema":"public"}`, "public", "", true, true},
		{`{"schema":"public","revision":"-1"}`, "public", "", true, true},
		{`{"schema":"public","revision":"no"}`, "public", "", true, true},
		{"invalid", "public", "", false, false},
	}
	for _, tt := range tests {
		signal, ok := parseUpdateNotification(tt.payload, tt.schema)
		if ok != tt.ok || signal.Revision != tt.revision || signal.Force != tt.force {
			t.Fatalf("%s => %+v %v", tt.payload, signal, ok)
		}
	}
	h := newUpdateHub()
	legacy, unsub := h.subscribe()
	defer unsub()
	signals, unsubRevision := h.subscribeRevision()
	defer unsubRevision()
	h.publishRevision("12")
	h.publish(false)
	h.publishRevision("11")
	h.publishRevision("13")
	signal := <-signals
	if !signal.online || !signal.Force || signal.Revision != "13" {
		t.Fatalf("lost coalesced force/revision: %+v", signal)
	}
	select {
	case <-legacy:
	default:
		t.Fatal("legacy subscriber not notified")
	}
	h.publishSignal(updateSignal{Revision: "13", Domain: "grades", online: true})
	h.publishSignal(updateSignal{Revision: "14", Domain: "grades", online: true})
	if signal = <-signals; signal.Domain != "grades" || signal.Revision != "14" {
		t.Fatalf("lost grade-only classification: %+v", signal)
	}
	h.publishSignal(updateSignal{Revision: "14", Domain: "queue", online: true})
	h.publishSignal(updateSignal{Revision: "15", Domain: "grades", online: true})
	if signal = <-signals; signal.Force || signal.Domain != "" || signal.Revision != "15" {
		t.Fatalf("force leaked into next message: %+v", signal)
	}
	h.publish(true)
	if signal = <-signals; !signal.Force {
		t.Fatal("legacy publish was deduplicable")
	}
}

func TestRevisionCommandReplayAndNewerRead(t *testing.T) {
	s, ctx := acceptanceServer(t)
	execute := func(body, key string, status int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/command", strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.command(w, r, 1001)
		if w.Code != status {
			t.Fatalf("command: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	body := `{"kind":"profile","name":"Revision profile"}`
	first := execute(body, "revision-replay-key", 200)
	var response struct {
		OK       bool   `json:"ok"`
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal([]byte(first), &response); err != nil || !response.OK || response.Revision != "1" {
		t.Fatalf("response: %s (%v)", first, err)
	}
	execute(`{"kind":"profile","name":"Later profile"}`, "revision-later-key", 200)
	if replay := execute(body, "revision-replay-key", 200); replay != first {
		t.Fatalf("replay changed: %s %s", first, replay)
	}
	state := revisionState(t, s, 1001, "?view=events", 200)
	if string(state["revision"]) != `"2"` {
		t.Fatalf("newer snapshot revision %s", state["revision"])
	}
	execute(`{"kind":"profile","name":"Conflict"}`, "revision-replay-key", 409)
	execute(`{"kind":"unknown"}`, "revision-rejected-key", 400)
	revision, err := readRevision(ctx, s.db)
	if err != nil || revision != "2" {
		t.Fatalf("rejected/replay advanced revision: %s %v", revision, err)
	}
	if err = ensureStateUser(ctx, s.db, 90001); err != nil {
		t.Fatal(err)
	}
	if err = ensureStateUser(ctx, s.db, 90001); err != pgx.ErrNoRows {
		t.Fatalf("existing user insert: %v", err)
	}
	revision, err = readRevision(ctx, s.db)
	if err != nil || revision != "3" {
		t.Fatalf("first login revision: %s %v", revision, err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE state_revision SET version=9007199254740992`); err != nil {
		t.Fatal(err)
	}
	large := execute(`{"kind":"profile","name":"Beyond JS integer precision"}`, "revision-large-key", 200)
	if err = json.Unmarshal([]byte(large), &response); err != nil || response.Revision != "9007199254740993" {
		t.Fatalf("revision lost integer precision: %s %v", large, err)
	}
	state = revisionState(t, s, 1001, "?view=events", 200)
	if string(state["revision"]) != `"9007199254740993"` {
		t.Fatalf("state lost integer precision: %s", state["revision"])
	}
}

func TestRevisionCommitOrderingAndSnapshot(t *testing.T) {
	s, ctx := acceptanceServer(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := func(uid int64, key, name string) pgx.Tx {
		t.Helper()
		tx, err := s.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback(ctx) })
		if _, err = tx.Exec(ctx, `UPDATE users SET name=$2 WHERE id=$1`, uid, name); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO requests(user_id,key,body_hash,response) VALUES($1,$2,'test','{"ok":true}')`, uid, key); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	tx1 := start(3001, "revision-order-first", "first committed")
	first, err := finishCommandRevision(ctx, tx1, 3001, "revision-order-first", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), `"revision": "1"`) {
		t.Fatalf("first revision %s", first)
	}
	tx2 := start(3002, "revision-order-second", "second committed")
	var pid int
	if err = tx2.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type result struct {
		response json.RawMessage
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := finishCommandRevision(ctx, tx2, 3002, "revision-order-second", "")
		done <- result{response, err}
	}()
	// Observe the actual lock wait instead of assuming scheduler timing.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err = s.db.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1))>0`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second revision did not wait for first transaction")
		}
		time.Sleep(5 * time.Millisecond)
	}
	snapshot, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Rollback(ctx)
	if revision, err := readRevision(ctx, snapshot); err != nil || revision != "0" {
		t.Fatalf("uncommitted revision visible: %s %v", revision, err)
	}
	if err = tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var second result
	select {
	case second = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("second revision blocked after commit")
	}
	if second.err != nil || !strings.Contains(string(second.response), `"revision": "2"`) {
		t.Fatalf("second revision %s %v", second.response, second.err)
	}
	if revision, err := readRevision(ctx, s.db); err != nil || revision != "1" {
		t.Fatalf("uncommitted later revision: %s %v", revision, err)
	}
	if err = tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if revision, err := readRevision(ctx, snapshot); err != nil || revision != "0" {
		t.Fatalf("repeatable-read revision changed: %s %v", revision, err)
	}
	var names []string
	rows, err := snapshot.Query(ctx, `SELECT name FROM users WHERE id IN (3001,3002) ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	if reflect.DeepEqual(names, []string{"first committed", "second committed"}) {
		t.Fatal("snapshot data escaped its revision")
	}
	if revision, err := readRevision(ctx, s.db); err != nil || revision != "2" {
		t.Fatalf("committed revision %s %v", revision, err)
	}
	aborted := start(3001, "revision-order-aborted", "must roll back")
	if _, err = finishCommandRevision(ctx, aborted, 3001, "revision-order-aborted", ""); err != nil {
		t.Fatal(err)
	}
	if err = aborted.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if revision, err := readRevision(ctx, s.db); err != nil || revision != "2" {
		t.Fatalf("rollback advanced revision: %s %v", revision, err)
	}
	var currentName string
	if err = s.db.QueryRow(ctx, `SELECT name FROM users WHERE id=3001`).Scan(&currentName); err != nil || currentName != "first committed" {
		t.Fatalf("rollback did not restore data: %s %v", currentName, err)
	}
}

func readRevisionSSE(t *testing.T, reader *bufio.Reader) (string, updateSignal) {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(line, "event: ") {
			continue
		}
		event := strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		data, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		var signal updateSignal
		if err = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(data, "data: "))), &signal); err != nil {
			t.Fatalf("SSE %s: %v", data, err)
		}
		if _, err = reader.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		return event, signal
	}
}

func TestRevisionSSEAuthoritativeReconnectAndLegacy(t *testing.T) {
	s, ctx := acceptanceServer(t)
	s.updates = newUpdateHub()
	peer := &server{db: s.db, updates: newUpdateHub()}
	listenerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); peer.listenUpdates(listenerCtx) }()
	defer func() { stop(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for !peer.updates.available() {
		if time.Now().After(deadline) {
			t.Fatal("listener unavailable")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.updates = peer.updates
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/updates", s.auth(s.streamUpdates))
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	connect := func(baseURL string) (*http.Response, *bufio.Reader) {
		t.Helper()
		reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		t.Cleanup(cancel)
		r, _ := http.NewRequestWithContext(reqCtx, "GET", baseURL+"/api/updates", nil)
		r.Header.Set("X-Dev-User", "1001")
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != 200 {
			t.Fatalf("SSE status %d", response.StatusCode)
		}
		return response, bufio.NewReader(response.Body)
	}
	response, reader := connect(httpServer.URL)
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "0" || signal.Force {
		t.Fatalf("initial freshness: %s %+v", event, signal)
	}
	acceptanceCommand(t, s, 1001, command{Kind: "profile", Name: "Cross instance"}, 200, "revision-sse-command")
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "1" || signal.Force {
		t.Fatalf("cross-instance freshness: %s %+v", event, signal)
	}
	var schema string
	if err := s.db.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `SELECT pg_notify('labturn_updates',$1)`, schema); err != nil {
		t.Fatal(err)
	}
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "1" || !signal.Force {
		t.Fatalf("legacy invalidation: %s %+v", event, signal)
	}
	response.Body.Close()
	observed, unsubscribe := peer.updates.subscribe()
	defer unsubscribe()
	acceptanceCommand(t, s, 1001, command{Kind: "profile", Name: "Missed while disconnected"}, 200, "revision-missed-command")
	select {
	case <-observed:
	case <-time.After(5 * time.Second):
		t.Fatal("missed cross-instance notification")
	}
	_, reader = connect(httpServer.URL)
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "2" {
		t.Fatalf("reconnected freshness: %s %+v", event, signal)
	}
	peer.updates.publish(false)
	if event, _ := readRevisionSSE(t, reader); event != "unavailable" {
		t.Fatal("outage did not enable fallback")
	}
	peer.updates.publish(true)
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "2" || !signal.Force {
		t.Fatalf("recovery not forced: %s %+v", event, signal)
	}
	// A fresh stream must query the DB even if the hub has never seen this revision.
	other := &server{db: s.db, dev: true, roots: s.roots, updates: newUpdateHub()}
	other.updates.publish(true)
	otherServer := httptest.NewServer(other.auth(other.streamUpdates))
	t.Cleanup(otherServer.Close)
	_, reader = connect(otherServer.URL)
	if event, signal := readRevisionSSE(t, reader); event != "change" || signal.Revision != "2" {
		t.Fatalf("new node trusted local cache: %s %+v", event, signal)
	}
}
