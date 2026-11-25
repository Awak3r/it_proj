package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func commandLockTx(t *testing.T, s *server, ctx context.Context) pgx.Tx {
	t.Helper()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func commandLockAcquire(t *testing.T, ctx context.Context, tx pgx.Tx, uid int64, c command, key string) {
	t.Helper()
	if err := acquireCommandLocks(ctx, tx, uid, c, key); err != nil {
		t.Fatal(err)
	}
}

func commandLockBlocked(t *testing.T, ctx context.Context, tx pgx.Tx, uid int64, c command, key string) {
	t.Helper()
	probe, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := acquireCommandLocks(probe, tx, uid, c, key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected lock wait to reach deadline, got %v", err)
	}
}

func TestCommandLocksBarrierModes(t *testing.T) {
	s, ctx := acceptanceServer(t)
	shared := []string{"join", "leave", "event_update", "event_action", "strategy", "next", "skip", "finish", "move", "remove", "shuffle", "grade"}
	exclusive := []string{"profile", "group", "subject", "role", "transfer", "lab", "event_create", "assignment", "unknown"}
	for _, holderShared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared-holder=%v", holderShared), func(t *testing.T) {
			holder := commandLockTx(t, s, ctx)
			kind := "subject"
			if holderShared {
				kind = "join"
			}
			commandLockAcquire(t, ctx, holder, 1001, command{Kind: kind}, "barrier-holder")
			for i, kind := range append(shared, exclusive...) {
				t.Run(kind, func(t *testing.T) {
					tx := commandLockTx(t, s, ctx)
					c := command{Kind: kind, UserID: 3001, LabID: 1}
					key := fmt.Sprintf("barrier-probe-%d", i)
					if holderShared && (queueCommandKind(kind) || kind == "grade") {
						commandLockAcquire(t, ctx, tx, 2001, c, key)
					} else {
						commandLockBlocked(t, ctx, tx, 2001, c, key)
					}
				})
			}
		})
	}
}

func TestCommandLocksIdentityAndGradeCells(t *testing.T) {
	for _, tc := range []struct {
		name          string
		holder, probe command
		uid           int64
		key           string
		blocked       bool
	}{
		{"same-key-other-event", command{Kind: "join", EventID: 1}, command{Kind: "join", EventID: 2}, 1001, "identity-holder", true},
		{"same-key-other-resource", command{Kind: "join", EventID: 1}, command{Kind: "grade", UserID: 3001, LabID: 1}, 1001, "identity-holder", true},
		{"same-key-other-user", command{Kind: "join"}, command{Kind: "join"}, 2001, "identity-holder", false},
		{"same-grade-cell", command{Kind: "grade", UserID: 3001, LabID: 1}, command{Kind: "grade", UserID: 3001, LabID: 1}, 2001, "other-identity", true},
		{"other-student", command{Kind: "grade", UserID: 3001, LabID: 1}, command{Kind: "grade", UserID: 3002, LabID: 1}, 2001, "other-identity", false},
		{"other-lab", command{Kind: "grade", UserID: 3001, LabID: 1}, command{Kind: "grade", UserID: 3001, LabID: 2}, 2001, "other-identity", false},
		{"full-width-ids", command{Kind: "grade", UserID: 3001, LabID: 1}, command{Kind: "grade", UserID: 4294970297, LabID: 1}, 2001, "other-identity", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := acceptanceServer(t)
			holder, probe := commandLockTx(t, s, ctx), commandLockTx(t, s, ctx)
			commandLockAcquire(t, ctx, holder, 1001, tc.holder, "identity-holder")
			if tc.blocked {
				commandLockBlocked(t, ctx, probe, tc.uid, tc.probe, tc.key)
			} else {
				commandLockAcquire(t, ctx, probe, tc.uid, tc.probe, tc.key)
			}
		})
	}
}

// No auth fixture writes: concurrent probes exercise the actual command
// transaction, with exact caller-provided CAS/call versions and replay keys.
func commandLockRequest(ctx context.Context, s *server, uid int64, c command, key string) *httptest.ResponseRecorder {
	body, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequest("POST", "/api/command", bytes.NewReader(body)).WithContext(ctx)
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	s.command(w, r, uid)
	return w
}

func TestCommandLocksConcurrentReplayAcrossEvents(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETAExec(t, s, ctx, `INSERT INTO events(id,name,subject_id,teacher_id,starts_at,state,strategy,registration_open) VALUES(2,'Second',1,2001,now(),'live','fifo',true); INSERT INTO event_groups VALUES(2,1)`)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, eventID := range []int64{1, 2} {
		go func(eventID int64) {
			<-start
			results <- commandLockRequest(ctx, s, 3001, command{Kind: "join", EventID: eventID}, "same-key-different-event")
		}(eventID)
	}
	close(start)
	codes := map[int]int{}
	for range 2 {
		w := <-results
		codes[w.Code]++
		if w.Code != 200 && w.Code != 409 {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
	}
	if codes[200] != 1 || codes[409] != 1 {
		t.Fatalf("statuses = %v", codes)
	}
	var eventID int64
	if err := s.db.QueryRow(ctx, "SELECT event_id FROM entries WHERE user_id=3001").Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	w := commandLockRequest(ctx, s, 3001, command{Kind: "join", EventID: eventID}, "same-key-different-event")
	if w.Code != 200 {
		t.Fatalf("replay: %d %s", w.Code, w.Body.String())
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE user_id=3001", 1)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM audit WHERE action='join'", 1)
}

// Wait for PostgreSQL to report the dependency rather than assuming a sleeping
// goroutine has reached the lock. The request remains bounded on test failure.
func commandLockWaitingRequest(t *testing.T, s *server, ctx context.Context, holder pgx.Tx, uid int64, c command, key string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	var pid int32
	if err := holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	t.Cleanup(cancel)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- commandLockRequest(probe, s, uid, c, key) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := s.db.QueryRow(probe, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return result
		}
		select {
		case w := <-result:
			t.Fatalf("request did not wait: HTTP %d %s", w.Code, w.Body.String())
		case <-probe.Done():
			t.Fatal(probe.Err())
		case <-ticker.C:
		}
	}
}

func TestCommandLocksRoleWithdrawalRechecksPermissions(t *testing.T) {
	for _, kind := range []string{"next", "grade"} {
		t.Run(kind, func(t *testing.T) {
			s, ctx := acceptanceServer(t)
			acceptanceLab(t, s, 1)
			holder := commandLockTx(t, s, ctx)
			revoke := command{Kind: "role", UserID: 2001, Enabled: false}
			commandLockAcquire(t, ctx, holder, 1001, revoke, "withdraw-holder")
			if err := s.execute(ctx, holder, 1001, revoke); err != nil {
				t.Fatal(err)
			}
			value := 5
			c := command{Kind: kind, EventID: 1, UserID: 3001, LabID: 1, Value: &value}
			result := commandLockWaitingRequest(t, s, ctx, holder, 2001, c, "withdraw-waiter")
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			w := <-result
			if w.Code != 403 {
				t.Fatalf("revoked teacher: HTTP %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestCommandLocksTransferAndJoin(t *testing.T) {
	for _, transferFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("transfer-first=%v", transferFirst), func(t *testing.T) {
			s, ctx := acceptanceServer(t)
			notificationETAExec(t, s, ctx, "INSERT INTO groups(id,name) VALUES(2,'Transfer destination')")
			join := command{Kind: "join", EventID: 1}
			transfer := command{Kind: "transfer", UserID: 3001, GroupID: 2}
			first, second := join, transfer
			firstUID, secondUID := int64(3001), int64(1001)
			if transferFirst {
				first, second = transfer, join
				firstUID, secondUID = secondUID, firstUID
			}
			holder := commandLockTx(t, s, ctx)
			commandLockAcquire(t, ctx, holder, firstUID, first, "transfer-join-holder")
			if err := s.execute(ctx, holder, firstUID, first); err != nil {
				t.Fatal(err)
			}
			result := commandLockWaitingRequest(t, s, ctx, holder, secondUID, second, "transfer-join-waiter")
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			w := <-result
			if w.Code != 400 {
				t.Fatalf("%s after %s: HTTP %d %s", second.Kind, first.Kind, w.Code, w.Body.String())
			}
			wantGroup, wantEntries := 1, 1
			if transferFirst {
				wantGroup, wantEntries = 2, 0
			}
			notificationETACount(t, s, ctx, "SELECT group_id FROM users WHERE id=3001", wantGroup)
			notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE user_id=3001 AND state IN ('waiting','called')", wantEntries)
		})
	}
}

func TestCommandLocksIdentityPrecedesBarrier(t *testing.T) {
	s, ctx := acceptanceServer(t)
	holder := commandLockTx(t, s, ctx)
	commandLockAcquire(t, ctx, holder, 1001, command{Kind: "subject"}, "identity-order-holder")
	result := commandLockWaitingRequest(t, s, ctx, holder, 3001, command{Kind: "join", EventID: 1}, "identity-order-waiter")
	probe := commandLockTx(t, s, ctx)
	var acquired bool
	if err := probe.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(764292, hashtext('3001:identity-order-waiter'))").Scan(&acquired); err != nil {
		t.Fatal(err)
	}
	if acquired {
		t.Fatal("request waiting for the global barrier did not first lock its identity")
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if w := <-result; w.Code != 200 {
		t.Fatalf("join after barrier: HTTP %d %s", w.Code, w.Body.String())
	}
}

func TestCommandLocksConcurrentGradeVersion(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%v", existing), func(t *testing.T) {
			s, ctx := acceptanceServer(t)
			acceptanceLab(t, s, 1)
			version := 0
			if existing {
				acceptanceGrade(t, s, 2001, 3001, 1, 3, 0)
				version = 1
			}
			start := make(chan struct{})
			results := make(chan *httptest.ResponseRecorder, 2)
			for _, value := range []int{4, 5} {
				go func(value int) {
					<-start
					results <- commandLockRequest(ctx, s, 2001, command{Kind: "grade", UserID: 3001, LabID: 1, Value: &value, Version: version}, fmt.Sprintf("concurrent-grade-%d", value))
				}(value)
			}
			close(start)
			codes := map[int]int{}
			for range 2 {
				w := <-results
				codes[w.Code]++
				if w.Code != 200 && w.Code != 409 {
					t.Errorf("grade: %d %s", w.Code, w.Body.String())
				}
			}
			if codes[200] != 1 || codes[409] != 1 {
				t.Fatalf("statuses = %v", codes)
			}
			notificationETACount(t, s, ctx, "SELECT version FROM grades WHERE student_id=3001 AND lab_id=1", version+1)
		})
	}
}
