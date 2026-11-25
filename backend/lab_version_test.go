package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// Legacy test callers only; production must never infer an edit version.
func testCurrentLabVersion(t *testing.T, s *server, c command) command {
	t.Helper()
	if c.Kind == "lab" && c.ID != 0 && c.Version == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.db.QueryRow(ctx, "SELECT version FROM labs WHERE id=$1", c.ID).Scan(&c.Version); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func labVersionProbe(t *testing.T, s *server, c command, key string, status int) {
	t.Helper()
	body, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/command", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	s.command(w, r, 1001)
	if w.Code != status {
		t.Fatalf("HTTP %d want %d: %s", w.Code, status, w.Body.String())
	}
}

func TestLabVersionConflictsAndReplay(t *testing.T) {
	s, ctx := acceptanceServer(t)
	c := command{Kind: "lab", SubjectID: 1, GroupID: 1, Number: 1, Name: "Original"}
	labVersionProbe(t, s, c, "lab-create-key", 200)
	if err := s.db.QueryRow(ctx, "SELECT id FROM labs WHERE number=1").Scan(&c.ID); err != nil {
		t.Fatal(err)
	}
	c.Name = "Changed"
	for _, v := range []int{0, -1, 2} {
		c.Version = v
		labVersionProbe(t, s, c, fmt.Sprintf("lab-invalid-%d", v), 409)
	}
	notificationETACount(t, s, ctx, "SELECT count(*) FROM labs WHERE name='Original' AND version=1", 1)
	c.Version = 1
	labVersionProbe(t, s, c, "lab-edit-key", 200)
	labVersionProbe(t, s, c, "lab-edit-key", 200)
	labVersionProbe(t, s, c, "lab-stale-key", 409)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM labs WHERE name='Changed' AND version=2", 1)
	c = testCurrentLabVersion(t, s, command{Kind: "lab", ID: c.ID})
	if c.Version != 2 {
		t.Fatal("legacy wrapper did not fetch version")
	}
	c.Version = 1
	if testCurrentLabVersion(t, s, c).Version != 1 {
		t.Fatal("wrapper overwrote stale version")
	}
}

func TestLabVersionAllEdits(t *testing.T) {
	s, ctx := acceptanceServer(t)
	acceptanceLab(t, s, 1)
	c := command{Kind: "lab", ID: 1, Number: 1, Name: "Lab", Version: 1}
	required := false
	weight := json.Number("0.500000000000000000001")
	c.Required = &required
	c.Weight = &weight
	labVersionProbe(t, s, c, "lab-metadata", 200)
	c.Enabled = true
	labVersionProbe(t, s, c, "lab-stale-archive", 409)
	c.Version = 2
	labVersionProbe(t, s, c, "lab-archive", 200)
	c.Enabled = false
	labVersionProbe(t, s, c, "lab-stale-restore", 409)
	c.Version = 3
	labVersionProbe(t, s, c, "lab-restore", 200)
	notificationETACount(t, s, ctx, "SELECT count(*) FROM labs WHERE id=1 AND version=4 AND NOT archived AND NOT required AND weight=0.500000000000000000001", 1)
	w := httptest.NewRecorder()
	s.state(w, httptest.NewRequest("GET", "/api/state", nil), 1001)
	var state struct {
		Labs []struct {
			ID      int64
			Version int
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Labs) != 1 || state.Labs[0].Version != 4 {
		t.Fatalf("lab versions missing in state: %s", w.Body.String())
	}
}
