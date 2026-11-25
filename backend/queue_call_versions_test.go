package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// Unlike compatibility helpers, this sends the exact supplied version, even zero.
func callVersionProbe(t *testing.T, s *server, uid int64, c command, key string, status int) {
	t.Helper()
	body, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/command", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	s.command(w, r, uid)
	if w.Code != status {
		t.Fatalf("%s version %d: HTTP %d, want %d: %s", c.Kind, c.CallVersion, w.Code, status, w.Body.String())
	}
	if status == 409 && !strings.Contains(w.Body.String(), "Обновите очередь") {
		t.Fatalf("missing recovery guidance: %s", w.Body.String())
	}
}

func TestQueueCallVersionRejectsStaleRecalledVisit(t *testing.T) {
	for _, kind := range []string{"skip", "finish"} {
		t.Run(kind, func(t *testing.T) {
			s, ctx := acceptanceServer(t)
			acceptanceJoin(t, s, 1, 3001)
			acceptanceCommand(t, s, 2001, command{Kind: "next", EventID: 1}, 200)
			first := acceptanceFindEntry(t, acceptanceSnapshot(t, s, 2001), 1, 3001, "called")
			if first.CallVersion != 1 {
				t.Fatalf("first call version = %d", first.CallVersion)
			}
			skipped := command{Kind: "skip", EventID: 1, ID: first.ID, CallVersion: first.CallVersion}
			callVersionProbe(t, s, 2001, skipped, "version-first-skip", 200)
			// When the entry is not called, an old request remains a harmless no-op.
			callVersionProbe(t, s, 2001, command{Kind: kind, EventID: 1, ID: first.ID}, "version-not-called", 200)
			acceptanceCommand(t, s, 2001, command{Kind: "next", EventID: 1}, 200)
			recalled := acceptanceFindEntry(t, acceptanceSnapshot(t, s, 3001), 1, 3001, "called")
			if recalled.ID != first.ID || recalled.CallVersion != 2 {
				t.Fatalf("recall = %+v", recalled)
			}
			// Same-key replay succeeds without checking against or changing the new visit.
			callVersionProbe(t, s, 2001, skipped, "version-first-skip", 200)
			for i, version := range []int64{0, -1, first.CallVersion, 99} {
				callVersionProbe(t, s, 2001, command{Kind: kind, EventID: 1, ID: first.ID, CallVersion: version}, fmt.Sprintf("version-stale-%d", i), 409)
				current := acceptanceFindEntry(t, acceptanceSnapshot(t, s, 2001), 1, 3001, "called")
				if current.CallVersion != recalled.CallVersion || !current.CalledAt.Equal(*recalled.CalledAt) {
					t.Fatal("rejected command changed visit")
				}
			}
			wantSkips := 1
			if kind == "skip" {
				wantSkips++ // The not-called no-op still has its own audit record.
			}
			notificationETACount(t, s, ctx, "SELECT count(*) FROM audit WHERE action='skip'", wantSkips)
			// Neither a student nor a different teacher can use a valid token.
			notificationETAExec(t, s, ctx, "INSERT INTO users(id,name,teacher) VALUES(2002,'Other teacher',true)")
			valid := command{Kind: kind, EventID: 1, ID: first.ID, CallVersion: recalled.CallVersion}
			callVersionProbe(t, s, 3001, valid, "version-student-denied", 403)
			callVersionProbe(t, s, 2002, valid, "version-peer-denied", 403)
			// Root retains its existing management rights, with the same token contract.
			callVersionProbe(t, s, 1001, valid, "version-current-root", 200)
			state := "waiting"
			if kind == "finish" {
				state = "completed"
			}
			acceptanceFindEntry(t, acceptanceSnapshot(t, s, 2001), 1, 3001, state)
			callVersionProbe(t, s, 1001, valid, "version-current-root", 200)
		})
	}
}

func TestQueueCallVersionLeaveRemainsTokenless(t *testing.T) {
	s, _ := acceptanceServer(t)
	acceptanceJoin(t, s, 1, 3001)
	acceptanceCommand(t, s, 2001, command{Kind: "next", EventID: 1}, 200)
	called := acceptanceFindEntry(t, acceptanceSnapshot(t, s, 3001), 1, 3001, "called")
	callVersionProbe(t, s, 3001, command{Kind: "leave", EventID: 1, ID: called.ID}, "version-leave-own", 200)
	acceptanceFindEntry(t, acceptanceSnapshot(t, s, 3001), 1, 3001, "left")
}

func TestQueueCallVersionUpgradeCompatibility(t *testing.T) {
	s, ctx := notificationETAServer(t)
	// Recreate precisely the pre-0003 columns inside this test's isolated schema.
	notificationETAExec(t, s, ctx, `ALTER TABLE entries DROP COLUMN call_version;
 ALTER TABLE notifications DROP COLUMN call_version, DROP COLUMN discarded_at;
 DELETE FROM schema_migrations WHERE version='0003_queue_call_versions.sql';
 UPDATE entries SET state='called',called_at=now() WHERE id=1;
 INSERT INTO notifications(recipient,entry_id,event_id,kind,message) VALUES
 (3001,1,1,'call-legacy','Old call'),(3002,2,1,'near','Old near'),(3001,1,1,'closed','Closure');`)
	if err := migrate(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE id=1 AND call_version=1", 1)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE id<>1 AND call_version=0", 4)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE discarded_at IS NOT NULL AND delivered_at IS NULL", 2)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind='closed' AND discarded_at IS NULL", 1)
	callVersionProbe(t, s, 1001, command{Kind: "finish", EventID: 1, ID: 1, CallVersion: 1}, "version-upgrade-finish", 200)
	if err := migrate(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM entries WHERE id=1 AND call_version=1 AND state='completed'", 1)
}
