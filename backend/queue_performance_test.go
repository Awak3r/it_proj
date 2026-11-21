package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type queueCountingTx struct {
	pgx.Tx
	execs int
}

func (tx *queueCountingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.execs++
	return tx.Tx.Exec(ctx, sql, args...)
}

func TestQueueSetOrderSingleStatement(t *testing.T) {
	s, ctx := notificationETAServer(t)
	tx := &queueCountingTx{Tx: commandLockTx(t, s, ctx)}
	if err := setOrder(ctx, tx, nil); err != nil || tx.execs != 0 {
		t.Fatalf("empty order: %d statements, %v", tx.execs, err)
	}
	items := []entry{{ID: 5}, {ID: 2}, {ID: 4}, {ID: 1}}
	if err := setOrder(ctx, tx, items); err != nil {
		t.Fatal(err)
	}
	if tx.execs != 1 {
		t.Fatalf("setOrder executed %d statements", tx.execs)
	}
	for i, item := range items {
		var position int
		if err := tx.QueryRow(ctx, "SELECT position FROM entries WHERE id=$1", item.ID).Scan(&position); err != nil {
			t.Fatal(err)
		}
		if position != i+1 {
			t.Fatalf("entry %d position=%d, want %d", item.ID, position, i+1)
		}
	}
	var untouched int
	if err := tx.QueryRow(ctx, "SELECT position FROM entries WHERE id=3").Scan(&untouched); err != nil || untouched != 3 {
		t.Fatalf("unlisted entry changed: %d, %v", untouched, err)
	}
}

func TestQueueNearNotificationsCommandScope(t *testing.T) {
	s, ctx := notificationETAServer(t)
	notificationETAExec(t, s, ctx, `INSERT INTO events(id,name,subject_id,teacher_id,starts_at,state,strategy) VALUES(2,'Second',1,1001,now(),'live','fifo'); INSERT INTO event_groups VALUES(2,1); INSERT INTO entries(id,event_id,user_id,position,score) VALUES(6,2,3006,1,0)`)
	tx := &queueCountingTx{Tx: commandLockTx(t, s, ctx)}
	for _, kind := range []string{"profile", "grade", "group", "subject", "role", "transfer", "lab", "event_create", "unknown"} {
		if err := s.nearNotificationsForCommand(ctx, tx, command{Kind: kind, EventID: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if tx.execs != 0 {
		t.Fatalf("nonqueue commands executed %d near scans", tx.execs)
	}
	if err := s.nearNotificationsForCommand(ctx, tx, command{Kind: "next", EventID: 2}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM notifications WHERE event_id=1").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unrelated event notifications: %d, %v", count, err)
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM notifications WHERE event_id=2 AND kind='near'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("affected event notifications: %d, %v", count, err)
	}
	// Preserve the global helper for callers/tests explicitly requesting it.
	if err := s.nearNotifications(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM notifications WHERE kind='near'").Scan(&count); err != nil || count != 4 {
		t.Fatalf("global helper notifications: %d, %v", count, err)
	}
}

func TestQueueEventLockIsolation(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETAExec(t, s, ctx, `INSERT INTO events(id,name,subject_id,teacher_id,starts_at,state,strategy,registration_open) VALUES(2,'Second',1,2001,now(),'live','fifo',true); INSERT INTO event_groups VALUES(2,1)`)
	holder := commandLockTx(t, s, ctx)
	c := command{Kind: "join", EventID: 1}
	commandLockAcquire(t, ctx, holder, 3001, c, "event-holder")
	if err := s.execute(ctx, holder, 3001, c); err != nil {
		t.Fatal(err)
	}
	// A full command on another event commits even while the first event's
	// queue mutation is uncommitted (no revision lock acquired by the holder).
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	w := commandLockRequest(probe, s, 3002, command{Kind: "join", EventID: 2}, "event-independent")
	if w.Code != 200 {
		t.Fatalf("different event blocked: %d %s", w.Code, w.Body.String())
	}
	tx := commandLockTx(t, s, ctx)
	commandLockAcquire(t, ctx, tx, 3003, c, "event-same")
	probe, cancel = context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := s.execute(probe, tx, 3003, c); err == nil || !errors.Is(probe.Err(), context.DeadlineExceeded) {
		t.Fatalf("same event did not wait: %v", err)
	}
}

func TestQueueConcurrentStressConsistency(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETAExec(t, s, ctx, `INSERT INTO users(id,name,group_id) SELECT n,'Stress '||n,1 FROM generate_series(4001,4024) n;
 INSERT INTO events(id,name,subject_id,teacher_id,starts_at,state,strategy,registration_open) SELECT n,'Stress event '||n,1,2001,now(),'live','fifo',true FROM generate_series(2,4) n;
 INSERT INTO event_groups(event_id,group_id) SELECT n,1 FROM generate_series(2,4) n;`)
	type request struct {
		uid int64
		c   command
		key string
	}
	run := func(requests []request, want map[int]int) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, len(requests))
		for _, r := range requests {
			go func(r request) {
				<-start
				results <- commandLockRequest(ctx, s, r.uid, r.c, r.key)
			}(r)
		}
		close(start)
		got := map[int]int{}
		for range requests {
			w := <-results
			got[w.Code]++
			if _, ok := want[w.Code]; !ok {
				t.Errorf("unexpected HTTP %d: %s", w.Code, w.Body.String())
			}
		}
		for code, count := range want {
			if got[code] != count {
				t.Fatalf("HTTP counts = %v, want %v", got, want)
			}
		}
	}
	var joins []request
	for eventID := int64(1); eventID <= 4; eventID++ {
		for uid := int64(4001); uid <= 4024; uid++ {
			for attempt := range 2 {
				joins = append(joins, request{uid, command{Kind: "join", EventID: eventID}, fmt.Sprintf("stress-join-%d-%d-%d", eventID, uid, attempt)})
			}
		}
	}
	run(joins, map[int]int{200: 96, 409: 96})
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries", 96)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM (SELECT event_id,user_id FROM entries WHERE state IN ('waiting','called') GROUP BY event_id,user_id HAVING count(*)>1) q", 0)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM (SELECT event_id FROM entries GROUP BY event_id HAVING count(DISTINCT position)<>24 OR min(position)<>1 OR max(position)<>24) q", 0)
	for phase, stage := range []string{"next", "skip", "next", "finish"} {
		var requests []request
		for eventID := int64(1); eventID <= 4; eventID++ {
			c := command{Kind: stage, EventID: eventID}
			if stage == "skip" || stage == "finish" {
				if err := s.db.QueryRow(ctx, "SELECT id,call_version FROM entries WHERE event_id=$1 AND state='called'", eventID).Scan(&c.ID, &c.CallVersion); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := range 8 {
				requests = append(requests, request{2001, c, fmt.Sprintf("stress-%d-%s-%d-%d-%d", phase, stage, eventID, c.CallVersion, attempt)})
			}
		}
		run(requests, map[int]int{200: 32})
		wantCalled := 4
		if stage != "next" {
			wantCalled = 0
		}
		notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE state='called'", wantCalled)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE state='completed'", 4)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE state='waiting'", 92)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%'", 8)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM (SELECT event_id,position FROM entries WHERE state='waiting' GROUP BY event_id,position HAVING count(*)>1) q", 0)
}
