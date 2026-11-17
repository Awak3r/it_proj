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

// Read committed snapshots deliberately avoid row locks on events/entries. The
// outbox row is already locked by deliver, so concurrent workers cannot send it.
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
func (s *server) deliver(ctx context.Context, client *http.Client) {
	tx, e := s.db.Begin(ctx)
	if e != nil {
		return
	}
	defer tx.Rollback(ctx)
	var id, recipient int64
	var message string
	var attempts int
	e = tx.QueryRow(ctx, "SELECT id,recipient,message,attempts FROM notifications WHERE delivered_at IS NULL AND discarded_at IS NULL AND next_at<=now() AND attempts<8 ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1").Scan(&id, &recipient, &message, &attempts)
	if e == pgx.ErrNoRows || e != nil {
		return
	}
	current, e := notificationCurrent(ctx, tx, id)
	if e != nil {
		return
	}
	if !current {
		if _, e = tx.Exec(ctx, "UPDATE notifications SET discarded_at=now() WHERE id=$1", id); e == nil {
			tx.Commit(ctx)
		}
		return
	}
	// Do not hold queue/event locks across HTTP: commands must remain responsive.
	// A change after this last snapshot can race with the bounded HTTP request;
	// Telegram cannot unsend it, just as a crash after sending can cause a duplicate.
	payload := map[string]any{"chat_id": recipient, "text": message}
	if s.appURL != "" {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{{map[string]any{"text": "Открыть очередь", "web_app": map[string]string{"url": s.appURL}}}}}
	}
	data, _ := json.Marshal(payload)
	req, e := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+s.token+"/sendMessage", bytes.NewReader(data))
	if e != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	ok := false
	resp, e := client.Do(req)
	if e == nil {
		var result struct {
			OK bool `json:"ok"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result)
		resp.Body.Close()
		ok = resp.StatusCode == 200 && result.OK
	}
	if ok {
		_, e = tx.Exec(ctx, "UPDATE notifications SET delivered_at=now(),attempts=attempts+1 WHERE id=$1", id)
	} else {
		// A command may have made the notice obsolete while HTTP was in flight.
		current, e = notificationCurrent(ctx, tx, id)
		if e != nil {
			return
		}
		if !current {
			if _, e = tx.Exec(ctx, "UPDATE notifications SET discarded_at=now(),attempts=attempts+1 WHERE id=$1", id); e == nil {
				tx.Commit(ctx)
			}
			return
		}
		delay := time.Duration(1<<min(attempts, 7)) * 15 * time.Second
		_, e = tx.Exec(ctx, "UPDATE notifications SET attempts=attempts+1,next_at=$2 WHERE id=$1", id, time.Now().Add(delay))
	}
	if e == nil {
		tx.Commit(ctx)
	}
}
