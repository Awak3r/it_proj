package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func freshnessClient(calls *int) *http.Client {
	return &http.Client{Transport: notificationETATransport(func(r *http.Request) (*http.Response, error) {
		*calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}
}

func TestNotificationCallFreshness(t *testing.T) {
	for _, action := range []string{"finish", "skip", "recall", "leave", "remove", "complete", "cancel", "legacy"} {
		t.Run(action, func(t *testing.T) {
			s, ctx := notificationETAServer(t)
			s.token = "synthetic-test-token"
			notificationETAExec(t, s, ctx, "DELETE FROM entries WHERE id<>1")
			notificationETACommand(t, s, command{Kind: "next", EventID: 1})
			// Keep just call notices due so near/closure notices cannot hide the assertion.
			notificationETAExec(t, s, ctx, "UPDATE notifications SET next_at=now()+interval '1 day' WHERE kind NOT LIKE 'call-%'")
			switch action {
			case "finish", "skip", "remove":
				notificationETACommand(t, s, command{Kind: action, EventID: 1, ID: 1})
			case "recall":
				notificationETACommand(t, s, command{Kind: "skip", EventID: 1, ID: 1})
				notificationETACommand(t, s, command{Kind: "next", EventID: 1})
			case "leave":
				callVersionProbe(t, s, 3001, command{Kind: "leave", EventID: 1, ID: 1}, "freshness-leave", 200)
			case "complete", "cancel":
				notificationETACommand(t, s, command{Kind: "event_action", EventID: 1, Action: action})
			case "legacy":
				notificationETAExec(t, s, ctx, "UPDATE notifications SET call_version=NULL WHERE kind LIKE 'call-%'")
			}
			notificationETAExec(t, s, ctx, "UPDATE notifications SET next_at=now()+interval '1 day' WHERE kind NOT LIKE 'call-%'")
			calls := 0
			client := freshnessClient(&calls)
			s.deliver(ctx, client)
			// The obsolete notice must never be delivered; a newer call notice
			// created by a recall may legitimately ship in the same batched tick.
			notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%' AND call_version IS NOT DISTINCT FROM $1::bigint AND delivered_at IS NULL", 1, func() any {
				if action == "legacy" {
					return nil
				}
				return int64(1)
			}())
			notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%' AND call_version IS NOT DISTINCT FROM $1::bigint AND discarded_at IS NOT NULL AND delivered_at IS NULL AND attempts=0", 1, func() any {
				if action == "legacy" {
					return nil
				}
				return int64(1)
			}())
			// A recalled visit has a different persisted version and remains deliverable.
			s.deliver(ctx, client)
			s.deliver(ctx, client)
			want := 0
			if action == "recall" {
				want = 1
			}
			if calls != want {
				t.Fatalf("HTTP calls=%d, want %d", calls, want)
			}
			if action == "recall" {
				notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE call_version=2 AND delivered_at IS NOT NULL AND discarded_at IS NULL", 1)
			}
		})
	}
}

func TestNotificationNearFreshness(t *testing.T) {
	for _, action := range []string{"finish", "cancel", "complete", "called", "called-then-skipped", "moved-back", "random-unshuffled", "legacy", "eligible"} {
		t.Run(action, func(t *testing.T) {
			s, ctx := notificationETAServer(t)
			s.token = "synthetic-test-token"
			notificationETANear(t, s, ctx)
			// Isolate entry 1's notice, preserving all history.
			notificationETAExec(t, s, ctx, "UPDATE notifications SET next_at=now()+interval '1 day' WHERE entry_id<>1")
			switch action {
			case "finish":
				notificationETACommand(t, s, command{Kind: "next", EventID: 1})
				notificationETACommand(t, s, command{Kind: "finish", EventID: 1, ID: 1})
			case "cancel", "complete":
				notificationETACommand(t, s, command{Kind: "event_action", EventID: 1, Action: action})
			case "called", "called-then-skipped":
				notificationETACommand(t, s, command{Kind: "next", EventID: 1})
				if action == "called-then-skipped" {
					notificationETACommand(t, s, command{Kind: "skip", EventID: 1, ID: 1})
					// Even if the same entry returns to the threshold, the old near is stale.
					notificationETAExec(t, s, ctx, "UPDATE entries SET position=0 WHERE id=1")
				}
			case "moved-back":
				notificationETACommand(t, s, command{Kind: "move", EventID: 1, ID: 1, Position: 5})
			case "random-unshuffled":
				notificationETAExec(t, s, ctx, "UPDATE events SET strategy='random',shuffled=false")
			case "legacy":
				notificationETAExec(t, s, ctx, "UPDATE notifications SET call_version=NULL WHERE entry_id=1")
			}
			notificationETAExec(t, s, ctx, "UPDATE notifications SET next_at=now()+interval '1 day' WHERE kind<>'near' OR entry_id<>1")
			calls := 0
			client := freshnessClient(&calls)
			s.deliver(ctx, client)
			s.deliver(ctx, client)
			if action == "eligible" {
				if calls != 1 {
					t.Fatalf("valid near: calls=%d", calls)
				}
				notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE entry_id=1 AND kind='near' AND delivered_at IS NOT NULL AND discarded_at IS NULL", 1)
			} else {
				if calls != 0 {
					t.Fatal("obsolete near reached HTTP transport")
				}
				notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE entry_id=1 AND kind='near' AND discarded_at IS NOT NULL AND delivered_at IS NULL AND attempts=0", 1)
			}
		})
	}
}

func TestNotificationRetryRechecksFreshness(t *testing.T) {
	s, ctx := notificationETAServer(t)
	notificationETAExec(t, s, ctx, "DELETE FROM entries WHERE id<>1")
	notificationETACommand(t, s, command{Kind: "next", EventID: 1})
	calls := 0
	offline := &http.Client{Transport: notificationETATransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("synthetic offline transport")
	})}
	s.deliver(ctx, offline)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%' AND attempts=1 AND discarded_at IS NULL AND delivered_at IS NULL AND next_at>now()", 1)
	notificationETACommand(t, s, command{Kind: "finish", EventID: 1, ID: 1})
	notificationETAExec(t, s, ctx, "UPDATE notifications SET next_at=now()")
	s.deliver(ctx, offline)
	s.deliver(ctx, offline)
	if calls != 1 {
		t.Fatalf("obsolete retry reached transport: %d calls", calls)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%' AND attempts=1 AND discarded_at IS NOT NULL AND delivered_at IS NULL", 1)
}

func TestNotificationFailureDuringClosureIsDiscarded(t *testing.T) {
	s, ctx := notificationETAServer(t)
	notificationETAExec(t, s, ctx, "DELETE FROM entries WHERE id<>1")
	notificationETACommand(t, s, command{Kind: "next", EventID: 1})
	calls := 0
	client := &http.Client{Transport: notificationETATransport(func(r *http.Request) (*http.Response, error) {
		calls++
		// Prove closure does not wait on delivery's transaction, even on the same event.
		notificationETACommand(t, s, command{Kind: "event_action", EventID: 1, Action: "cancel"})
		return nil, errors.New("synthetic failure after closure")
	})}
	s.deliver(ctx, client)
	if calls != 1 {
		t.Fatalf("HTTP calls=%d", calls)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind LIKE 'call-%' AND discarded_at IS NOT NULL AND attempts=1", 1)
	calls = 0
	s.deliver(ctx, freshnessClient(&calls))
	if calls != 1 {
		t.Fatal("closure notification was suppressed")
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM notifications WHERE kind='closed' AND delivered_at IS NOT NULL", 1)
}
