package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// notificationBatch bounds how many outbox rows one deliver transaction
	// locks; notificationBurst bounds how many messages reach the transport
	// per tick, so a backlog drains gradually and one slow bot never stalls
	// the loop for long.
	notificationBatch = 50
	notificationBurst = 5
)

type notice struct {
	id        int64
	recipient int64
	message   string
	attempts  int
}

// Read committed snapshots deliberately avoid row locks on events/entries. The
// outbox rows are locked by deliver, so concurrent workers cannot resend them.
func notificationCurrent(ctx context.Context, tx pgx.Tx, id int64) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx, `SELECT CASE
 WHEN n.kind='call' OR n.kind LIKE 'call-%' THEN EXISTS(
   SELECT 1 FROM entries q JOIN events e ON e.id=q.event_id
   WHERE q.id=n.entry_id AND q.event_id=n.event_id AND q.user_id=n.recipient
     AND e.state='live' AND q.state='called'
     AND n.call_version>0 AND q.call_version=n.call_version)
 WHEN n.kind='near' THEN EXISTS(
   SELECT 1 FROM (
     SELECT q.*,row_number() OVER(ORDER BY CASE WHEN state='called' THEN 0 ELSE 1 END,position,id) AS n
     FROM entries q WHERE event_id=n.event_id AND state IN ('waiting','called')
   ) q JOIN events e ON e.id=q.event_id
   WHERE q.id=n.entry_id AND q.user_id=n.recipient AND q.state='waiting' AND q.n<=3
     AND q.call_version=n.call_version AND e.state='live' AND (e.strategy<>'random' OR e.shuffled))
 ELSE true END FROM notifications n WHERE n.id=$1`, id).Scan(&current)
	return current, err
}

// Stale rows are dropped without touching the transport, so a backlog of
// obsolete notices can never delay a fresh one beyond one tick.
func notificationCurrentBatch(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]bool, error) {
	rows, err := tx.Query(ctx, `SELECT n.id, CASE
 WHEN n.kind='call' OR n.kind LIKE 'call-%' THEN EXISTS(
   SELECT 1 FROM entries q JOIN events e ON e.id=q.event_id
   WHERE q.id=n.entry_id AND q.event_id=n.event_id AND q.user_id=n.recipient
     AND e.state='live' AND q.state='called'
     AND n.call_version>0 AND q.call_version=n.call_version)
 WHEN n.kind='near' THEN EXISTS(
   SELECT 1 FROM (
     SELECT q.*,row_number() OVER(ORDER BY CASE WHEN state='called' THEN 0 ELSE 1 END,position,id) AS n
     FROM entries q WHERE event_id=n.event_id AND state IN ('waiting','called')
   ) q JOIN events e ON e.id=q.event_id
   WHERE q.id=n.entry_id AND q.user_id=n.recipient AND q.state='waiting' AND q.n<=3
     AND q.call_version=n.call_version AND e.state='live' AND (e.strategy<>'random' OR e.shuffled))
 ELSE true END FROM notifications n WHERE n.id=ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	current := make(map[int64]bool, len(ids))
	for rows.Next() {
		var id int64
		var ok bool
		if err = rows.Scan(&id, &ok); err != nil {
			return nil, err
		}
		current[id] = ok
	}
	return current, rows.Err()
}

func (s *server) worker(ctx context.Context) {
	if s.token == "" {
		return
	}
	tick := time.NewTicker(time.Second * 2)
	defer tick.Stop()
	client := &http.Client{Timeout: 8 * time.Second}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.deliver(ctx, client)
		}
	}
}

// deliver every due notice that is still fresh. Up to notificationBatch rows are
// locked per transaction, but at most notificationBurst messages reach the
// transport per tick and the first failure ends the burst: one rate-limited or
// offline bot must not turn a backlog into a pile of duplicate sends.
func (s *server) deliver(ctx context.Context, client *http.Client) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return
	}
	defer tx.Rollback(ctx)
	rows, e := tx.Query(ctx, "SELECT id,recipient,message,attempts FROM notifications WHERE delivered_at IS NULL AND discarded_at IS NULL AND next_at<=now() AND attempts<8 ORDER BY id FOR UPDATE SKIP LOCKED LIMIT $1", notificationBatch)
	if e != nil {
		return
	}
	var due []notice
	for rows.Next() {
		var n notice
		if e = rows.Scan(&n.id, &n.recipient, &n.message, &n.attempts); e != nil {
			rows.Close()
			return
		}
		due = append(due, n)
	}
	rows.Close()
	if e = rows.Err(); e != nil || len(due) == 0 {
		return
	}
	fresh, e := notificationCurrentBatch(ctx, tx, idsOf(due))
	if e != nil {
		return
	}
	sent := 0
	for _, n := range due {
		if !fresh[n.id] {
			if _, e = tx.Exec(ctx, "UPDATE notifications SET discarded_at=now() WHERE id=$1", n.id); e != nil {
				return
			}
			continue
		}
		if sent >= notificationBurst {
			// Still due and untouched: the next tick re-locks it.
			break
		}
		if !s.send(ctx, client, n.recipient, n.message) {
			// A command may have made the notice obsolete while HTTP was in flight.
			current, e := notificationCurrent(ctx, tx, n.id)
			if e != nil {
				return
			}
			if !current {
				if _, e = tx.Exec(ctx, "UPDATE notifications SET discarded_at=now(),attempts=attempts+1 WHERE id=$1", n.id); e != nil {
					return
				}
			} else {
				delay := time.Duration(1<<min(n.attempts, 7)) * 15 * time.Second
				if _, e = tx.Exec(ctx, "UPDATE notifications SET attempts=attempts+1,next_at=$2 WHERE id=$1", n.id, time.Now().Add(delay)); e != nil {
					return
				}
			}
			// Persist the retry/discard state; the remaining rows stay free
			// for the next tick instead of piling up behind one failure.
			break
		}
		sent++
		if _, e = tx.Exec(ctx, "UPDATE notifications SET delivered_at=now(),attempts=attempts+1 WHERE id=$1", n.id); e != nil {
			return
		}
	}
	if e = tx.Commit(ctx); e != nil {
		return
	}
}

func idsOf(due []notice) []int64 {
	ids := make([]int64, len(due))
	for i, n := range due {
		ids[i] = n.id
	}
	return ids
}

// send posts one Telegram message. Failures are signalled, never panicked.
func (s *server) send(ctx context.Context, client *http.Client, recipient int64, message string) bool {
	payload := map[string]any{"chat_id": recipient, "text": message}
	if s.appURL != "" {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{{map[string]any{"text": "Открыть очередь", "web_app": map[string]string{"url": s.appURL}}}}}
	}
	data, _ := json.Marshal(payload)
	req, e := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+s.token+"/sendMessage", bytes.NewReader(data))
	if e != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, e := client.Do(req)
	if e != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		OK bool `json:"ok"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result)
	return resp.StatusCode == 200 && result.OK
}
