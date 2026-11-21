package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

func revisionState(t *testing.T, s *server, uid int64, query string, status int) map[string]json.RawMessage {
	t.Helper()
	r := httptest.NewRequest("GET", "/api/state"+query, nil)
	w := httptest.NewRecorder()
	s.state(w, r, uid)
	if w.Code != status {
		t.Fatalf("state %s user %d: %d %s", query, uid, w.Code, w.Body.String())
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func revisionRows(t *testing.T, state map[string]json.RawMessage, key string) []map[string]json.RawMessage {
	t.Helper()
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(state[key], &rows); err != nil || rows == nil {
		t.Fatalf("%s is not an array: %s (%v)", key, state[key], err)
	}
	return rows
}

func TestStateExactTotalsShareSnapshot(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETAExec(t, s, ctx, `
 UPDATE users SET group_id=NULL;
 UPDATE users SET group_id=1 WHERE id IN (3001,3002);
 INSERT INTO labs(id,subject_id,group_id,number,name,weight,required) VALUES
 (1,1,1,1,'Tiny exact A',5.05000000000000000001e-3001,false),
 (2,1,1,2,'Tiny exact B',4.94999999999999999999e-3001,false);
 INSERT INTO grades(student_id,lab_id,value) VALUES(3001,1,4),(3001,2,5);`)
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	revision, err := readRevision(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	scope := &stateScope{View: "statistics", SubjectID: 1, GroupID: 1}
	totals, err := readGradingTotals(ctx, tx, 2001, false, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(totals) != 2 || totals[0].Average == nil || totals[0].Average.String() != "4.49" || totals[1].Average != nil {
		t.Fatalf("exact summaries: %+v", totals)
	}
	acceptanceGrade(t, s, 2001, 3001, 1, 5, 1)
	boards, labs, err := readStatisticsFromTotals(ctx, tx, 2001, false, scope, totals)
	if err != nil {
		t.Fatal(err)
	}
	if len(boards) != 1 || boards[0].Average == nil || boards[0].Average.String() != "4.49" || len(labs) != 2 || labs[0].Average.String() != "4.00" {
		t.Fatalf("statistics escaped snapshot: %+v %+v", boards, labs)
	}
	if current, err := readRevision(ctx, tx); err != nil || current != revision {
		t.Fatalf("snapshot revision changed: %s %v", current, err)
	}
	fresh := revisionState(t, s, 2001, "?view=statistics&subject_id=1&group_id=1", 200)
	var freshBoards []gradeStatistics
	if err = json.Unmarshal(fresh["grade_statistics"], &freshBoards); err != nil {
		t.Fatal(err)
	}
	if len(freshBoards) != 1 || freshBoards[0].Average.String() != "5.00" || string(fresh["revision"]) == `"`+revision+`"` {
		t.Fatalf("fresh snapshot did not advance: %s", fresh["grade_statistics"])
	}
}

func TestStateScopeStrictParameters(t *testing.T) {
	for _, query := range []string{"?view=bad", "?view=board&subject_id=-1", "?view=board&group_id=1.0", "?view=board&group_id=9223372036854775808", "?view=board&subject_id=+1", "?view=board&subject_id=1&subject_id=2", "?view=", "?subject_id=1", "?view=board&group_id=", "?view=events&extra=1", "?view=events&group_id=%zz", "?view=events;group_id=1"} {
		t.Run(query, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/api/state"+query, nil)
			if _, err := parseStateScope(r); err == nil {
				t.Fatal("accepted invalid scope")
			}
		})
	}
	for _, query := range []string{"", "?view=events", "?view=board&subject_id=0&group_id=0", "?view=statistics&subject_id=1&group_id=2", "?view=admin", "?view=group"} {
		if _, err := parseStateScope(httptest.NewRequest("GET", "/api/state"+query, nil)); err != nil {
			t.Fatalf("valid query %s: %v", query, err)
		}
	}
}

func TestStateScopedProjections(t *testing.T) {
	s, ctx := acceptanceServer(t)
	notificationETAExec(t, s, ctx, `
 INSERT INTO groups(id,name) VALUES(2,'Foreign group');
 INSERT INTO subjects(id,name) VALUES(2,'Foreign subject');
 INSERT INTO subject_groups VALUES(2,2);
 INSERT INTO users(id,name,group_id) VALUES(4001,'Foreign student',2);
 INSERT INTO labs(id,subject_id,group_id,number,name,weight) VALUES(1,1,1,1,'Local lab',1),(2,2,2,1,'Foreign lab',1);
 INSERT INTO grades(student_id,lab_id,value,author_id) VALUES(3001,1,5,2001),(4001,2,3,2001);`)
	for _, uid := range []int64{1001, 2001, 3001} {
		state := revisionState(t, s, uid, "?view=events", 200)
		if users := revisionRows(t, state, "users"); len(users) != 1 || string(users[0]["id"]) != fmt.Sprint(uid) {
			t.Fatalf("events users: %s", state["users"])
		}
		if len(revisionRows(t, state, "events")) != 1 {
			t.Fatal("lost visible event")
		}
		for _, key := range []string{"labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics", "audit"} {
			if len(revisionRows(t, state, key)) != 0 {
				t.Fatalf("events leaked %s", key)
			}
		}
		state = revisionState(t, s, uid, "?view=board&subject_id=1&group_id=1", 200)
		if len(revisionRows(t, state, "labs")) != 1 || len(revisionRows(t, state, "grades")) != 1 {
			t.Fatalf("bad board: %s %s", state["labs"], state["grades"])
		}
		grade := revisionRows(t, state, "grades")[0]
		if len(grade) != 4 || grade["student_id"] == nil || grade["lab_id"] == nil || grade["value"] == nil || grade["version"] == nil {
			t.Fatalf("wrong grade projection: %s", state["grades"])
		}
		for _, key := range []string{"events", "entries", "grade_statistics", "lab_statistics", "audit"} {
			if len(revisionRows(t, state, key)) != 0 {
				t.Fatalf("board leaked %s", key)
			}
		}
		for _, u := range revisionRows(t, state, "users") {
			if string(u["group_id"]) != "1" || string(u["teacher"]) != "false" {
				t.Fatal("board contains unrelated user")
			}
		}
		full := revisionState(t, s, uid, "", 200)
		if grade := revisionRows(t, full, "grades")[0]; grade["author_id"] == nil || grade["updated_at"] == nil {
			t.Fatal("legacy grade metadata missing")
		}
		var revision string
		if err := json.Unmarshal(state["revision"], &revision); err != nil || !validRevision(revision) {
			t.Fatalf("invalid revision: %s", state["revision"])
		}
	}
	revisionState(t, s, 3001, "?view=board&subject_id=2&group_id=2", 403)
	revisionState(t, s, 2001, "?view=admin", 403)
	revisionState(t, s, 3001, "?view=admin", 403)
	acceptanceCommand(t, s, 1001, command{Kind: "profile", Name: "Root audit scope"}, 200)
	admin := revisionState(t, s, 1001, "?view=admin", 200)
	if len(revisionRows(t, admin, "audit")) == 0 {
		t.Fatal("root lost audit")
	}
	if len(revisionRows(t, admin, "users")) < 3 {
		t.Fatal("root lost user catalog")
	}
	for _, key := range []string{"labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics", "events", "entries"} {
		if len(revisionRows(t, admin, key)) != 0 {
			t.Fatalf("admin leaked domain %s", key)
		}
	}
	group := revisionState(t, s, 3001, "?view=group", 200)
	for _, u := range revisionRows(t, group, "users") {
		if string(u["group_id"]) != "1" || string(u["teacher"]) != "false" {
			t.Fatal("group contains unrelated user")
		}
	}
	group = revisionState(t, s, 2001, "?view=group", 200)
	if len(revisionRows(t, group, "users")) != 0 {
		t.Fatal("teacher has student group roster")
	}
	for _, query := range []string{"?view=board", "?view=statistics&subject_id=0&group_id=1", "?view=board&subject_id=1&group_id=0", "?view=board&subject_id=999&group_id=2"} {
		state := revisionState(t, s, 3001, query, 200)
		for _, key := range []string{"users", "labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics"} {
			if len(revisionRows(t, state, key)) != 0 {
				t.Fatalf("unselected scope %s returned %s", query, key)
			}
		}
	}
	full := revisionState(t, s, 2001, "", 200)
	stats := revisionState(t, s, 2001, "?view=statistics&subject_id=1&group_id=1", 200)
	var all, scoped []gradeStatistics
	if err := json.Unmarshal(full["grade_statistics"], &all); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stats["grade_statistics"], &scoped); err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || !reflect.DeepEqual(scoped[0], all[0]) {
		t.Fatalf("scoped statistics differ: %+v %+v", scoped, all)
	}
	notificationETAExec(t, s, ctx, `DELETE FROM subject_groups`)
	for _, uid := range []int64{1001, 2001, 3001} {
		state := revisionState(t, s, uid, "?view=statistics&subject_id=1&group_id=1", 200)
		for _, key := range []string{"users", "labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics"} {
			if len(revisionRows(t, state, key)) != 0 {
				t.Fatalf("unbound catalog returned %s", key)
			}
		}
	}
}
