package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type stateScope struct {
	View      string `json:"view"`
	SubjectID int64  `json:"subject_id"`
	GroupID   int64  `json:"group_id"`
}

func (s *stateScope) board() bool { return s.View == "board" || s.View == "statistics" }

func parseStateScope(r *http.Request) (*stateScope, error) {
	// URL.Query silently drops malformed escapes; never fall back to a broader snapshot.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, fail("Некорректные параметры снимка")
	}
	if len(q) == 0 {
		return nil, nil
	}
	scope := &stateScope{}
	for key, values := range q {
		if len(values) != 1 {
			return nil, fail("Повторный параметр снимка")
		}
		switch key {
		case "view":
			scope.View = values[0]
		case "subject_id", "group_id":
			text := values[0]
			if text == "" || strings.IndexFunc(text, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
				return nil, fail("Некорректный ID снимка")
			}
			id, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return nil, fail("Некорректный ID снимка")
			}
			if key == "subject_id" {
				scope.SubjectID = id
			} else {
				scope.GroupID = id
			}
		default:
			return nil, fail("Неизвестный параметр снимка")
		}
	}
	switch scope.View {
	case "events", "board", "statistics", "admin", "group":
	default:
		return nil, fail("Неизвестный вид снимка")
	}
	return scope, nil
}

func (s *server) authorizeStateScope(ctx context.Context, tx pgx.Tx, uid int64, scope *stateScope) error {
	if scope == nil {
		return nil
	}
	if scope.View == "admin" && !s.roots[uid] {
		return forbidden()
	}
	if !scope.board() || scope.SubjectID == 0 || scope.GroupID == 0 {
		return nil
	}
	var foreign bool
	err := tx.QueryRow(ctx, `SELECT NOT $2 AND NOT teacher AND group_id IS DISTINCT FROM $4::bigint
 AND EXISTS(SELECT 1 FROM subject_groups WHERE subject_id=$3 AND group_id=$4)
 FROM users WHERE id=$1`, uid, s.roots[uid], scope.SubjectID, scope.GroupID).Scan(&foreign)
	if err != nil {
		return err
	}
	if foreign {
		return forbidden()
	}
	return nil
}

// Retain the legacy State shape: omitted domains are empty arrays, never null.
func scopeStateQueries(queries map[string]string, scope *stateScope) {
	if scope == nil {
		return
	}
	keep := map[string]bool{"groups": true, "subjects": true, "subject_groups": true, "users": true}
	switch scope.View {
	case "events":
		keep["events"], keep["entries"] = true, true
	case "board", "statistics":
		keep["labs"], keep["grades"] = true, true
	case "admin":
		keep["audit"] = true
	}
	for key := range queries {
		if !keep[key] {
			delete(queries, key)
		}
	}
	userSelect := `SELECT u.id,u.name,CASE WHEN u.teacher THEN NULL ELSE u.group_id END AS group_id,u.teacher,u.created_at FROM users u WHERE `
	switch scope.View {
	case "events":
		queries["users"] = userSelect + `u.id=$1 ORDER BY u.name`
	case "group":
		queries["users"] = userSelect + `NOT u.teacher AND u.group_id=(SELECT group_id FROM users WHERE id=$1 AND NOT teacher) ORDER BY u.name`
	case "board", "statistics":
		queries["users"] = userSelect + `NOT u.teacher AND u.group_id=$4 AND EXISTS(SELECT 1 FROM subject_groups WHERE subject_id=$3 AND group_id=$4) AND ($2 OR (SELECT teacher FROM users WHERE id=$1) OR u.group_id=(SELECT group_id FROM users WHERE id=$1)) ORDER BY u.name`
		queries["labs"] = `SELECT l.*,l.weight::text AS weight_text FROM labs l WHERE ` + visibleLab + ` AND l.subject_id=$3 AND l.group_id=$4 ORDER BY number,id`
		queries["grades"] = `SELECT g.student_id,g.lab_id,g.value,g.version FROM grades g JOIN labs l ON l.id=g.lab_id WHERE ` + visibleLab + ` AND l.subject_id=$3 AND l.group_id=$4`
	}
}
