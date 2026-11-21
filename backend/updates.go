package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only freshness metadata leaves this hub; snapshots retain per-user authorization.
type updateSignal struct {
	Revision string `json:"revision,omitempty"`
	Force    bool   `json:"force,omitempty"`
	Domain   string `json:"domain,omitempty"`
	online   bool
}

// Root audit receives every change, regardless of its domain.
func commandUpdateDomain(kind string) string {
	if kind == "grade" {
		return "grades"
	}
	if kind == "event_create" || queueCommandKind(kind) {
		return "queue"
	}
	return ""
}

type updateHub struct {
	mu              sync.Mutex
	online          bool
	clients         map[chan struct{}]struct{}
	revisionClients map[chan updateSignal]struct{}
}

func newUpdateHub() *updateHub {
	return &updateHub{clients: make(map[chan struct{}]struct{}), revisionClients: make(map[chan updateSignal]struct{})}
}

// Preserve the legacy channel API for in-process consumers and tests.
func (h *updateHub) subscribe() (chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := make(chan struct{}, 1)
	h.clients[c] = struct{}{}
	return c, func() { h.mu.Lock(); delete(h.clients, c); h.mu.Unlock() }
}

func (h *updateHub) subscribeRevision() (chan updateSignal, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := make(chan updateSignal, 1)
	h.revisionClients[c] = struct{}{}
	return c, func() { h.mu.Lock(); delete(h.revisionClients, c); h.mu.Unlock() }
}

// Legacy signals, including listener recovery, cannot be deduplicated by revision.
func (h *updateHub) publish(online bool) { h.publishSignal(updateSignal{Force: true, online: online}) }
func (h *updateHub) publishRevision(revision string) {
	h.publishSignal(updateSignal{Revision: revision, online: true})
}

func newerRevision(a, b string) string {
	if len(a) > len(b) || len(a) == len(b) && a > b {
		return a
	}
	return b
}

func (h *updateHub) publishSignal(signal updateSignal) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.online = signal.online
	for c := range h.clients {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	for c := range h.revisionClients {
		// Never lose a forced invalidation when coalescing an outage/legacy message
		// with a later numbered notification. Keep the greatest revision as well.
		merged := signal
		select {
		case pending := <-c:
			merged.Force = merged.Force || pending.Force
			if merged.Domain != pending.Domain {
				merged.Domain = ""
			}
			merged.Revision = newerRevision(merged.Revision, pending.Revision)
		default:
		}
		c <- merged
	}
}

func (h *updateHub) available() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.online }

func validRevision(revision string) bool {
	n, err := strconv.ParseInt(revision, 10, 64)
	return err == nil && n >= 0 && strconv.FormatInt(n, 10) == revision
}

func parseUpdateNotification(payload, schema string) (updateSignal, bool) {
	if payload == schema {
		return updateSignal{Force: true, online: true}, true
	}
	var message struct {
		Schema   string `json:"schema"`
		Revision string `json:"revision"`
		Domain   string `json:"domain"`
	}
	if json.Unmarshal([]byte(payload), &message) != nil || message.Schema != schema {
		return updateSignal{}, false
	}
	if !validRevision(message.Revision) {
		return updateSignal{Force: true, online: true}, true
	}
	if message.Domain != "grades" && message.Domain != "queue" {
		message.Domain = ""
	}
	return updateSignal{Revision: message.Revision, Domain: message.Domain, online: true}, true
}

func (s *server) listenUpdates(ctx context.Context) {
	for ctx.Err() == nil {
		s.listenOnce(ctx)
		s.updates.publish(false)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *server) listenOnce(ctx context.Context) {
	config := s.db.Config().ConnConfig.Copy()
	config.ConnectTimeout = 5 * time.Second
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Close(cleanup)
	}()
	var schema string
	if err = conn.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return
	}
	if _, err = conn.Exec(ctx, "LISTEN labturn_updates"); err != nil {
		return
	}
	// NOTIFY is not durable. This also covers changes made by an old node that
	// emitted only a schema notification while this listener was disconnected.
	s.updates.publish(true)
	for {
		waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		n, err := conn.WaitForNotification(waitCtx)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			pingCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			err = conn.Ping(pingCtx)
			stop()
			if err == nil {
				continue
			}
		}
		if err != nil {
			return
		}
		if signal, ok := parseUpdateNotification(n.Payload, schema); ok {
			s.updates.publishSignal(signal)
		}
	}
}

func (s *server) streamUpdates(w http.ResponseWriter, r *http.Request, _ int64) {
	if s.updates == nil {
		http.Error(w, "Updates unavailable", http.StatusServiceUnavailable)
		return
	}
	changes, unsubscribe := s.updates.subscribeRevision()
	defer unsubscribe()
	// Subscribe before reading so a concurrent commit is either in this revision
	// or queued. Never use a node-local remembered revision for a new stream.
	revision, err := readRevision(r.Context(), s.db)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(message string) bool {
		if err := rc.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return false
		}
		if _, err := fmt.Fprint(w, message); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	change := func(signal updateSignal) bool {
		if signal.Force {
			// Legacy writes do not advance the counter, so revision equality alone is
			// insufficient. Read authoritative freshness but retain the force marker.
			current, err := readRevision(r.Context(), s.db)
			if err != nil {
				return send("event: unavailable\ndata: {}\n\n")
			}
			signal.Revision = newerRevision(signal.Revision, current)
		}
		data, _ := json.Marshal(signal)
		return send("event: change\ndata: " + string(data) + "\n\n")
	}
	online := s.updates.available()
	if !change(updateSignal{Revision: revision, Force: !online}) {
		return
	}
	if !online && !send("event: unavailable\ndata: {}\n\n") {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	lifetime := time.NewTimer(30 * time.Minute)
	defer lifetime.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-lifetime.C:
			return
		case signal := <-changes:
			if !signal.online {
				if !send("event: unavailable\ndata: {}\n\n") {
					return
				}
			} else if !change(signal) {
				return
			}
		case <-tick.C:
			if _, err := s.identity(r); err != nil {
				return
			}
			if !send(": heartbeat\n\n") {
				return
			}
		}
	}
}
