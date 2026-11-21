package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Current teachers can read every gradebook. Other group members, including
// former teachers, retain only their own-group read access. All gradebook
// representations share this predicate so role revocation applies consistently.
const boundLab = `EXISTS(SELECT 1 FROM subject_groups sg WHERE sg.subject_id=l.subject_id AND sg.group_id=l.group_id)`

const visibleLab = boundLab + ` AND ($2 OR
    l.group_id=(SELECT group_id FROM users WHERE id=$1) OR
    (SELECT teacher FROM users WHERE id=$1))`

// DIV computes positive half-up rounding directly from the exact ratio, without
// an intermediate rounded quotient (including at the two-decimal boundary).
const gradingCTE = `WITH totals AS (
    SELECT u.id AS student_id,l.subject_id,l.group_id,
        SUM(l.weight * COALESCE(g.value,2)) FILTER (WHERE l.required OR g.value IS NOT NULL) AS numerator,
        SUM(l.weight) FILTER (WHERE l.required OR g.value IS NOT NULL) AS denominator,
        COUNT(*) FILTER (WHERE l.required)::int AS required_total,
        COUNT(*) FILTER (WHERE l.required AND g.value>=3)::int AS required_passed
    FROM labs l
    JOIN users u ON u.group_id=l.group_id AND NOT u.teacher
    LEFT JOIN grades g ON g.lab_id=l.id AND g.student_id=u.id
    WHERE NOT l.archived AND ` + visibleLab + `
    GROUP BY u.id,l.subject_id,l.group_id
), summaries AS (
SELECT totals.*,
    DIV(200*numerator+denominator,2*NULLIF(denominator,0))*0.01 AS average,
    CASE WHEN required_total=required_passed AND denominator>0
        THEN DIV(2*numerator+denominator,2*denominator)::int END AS final_hint
FROM totals
)`

const gradeSummariesSQL = gradingCTE + `
SELECT student_id,subject_id,group_id,average,final_hint,required_total,required_passed
FROM summaries ORDER BY group_id,subject_id,student_id`

type gradeSummary struct {
	StudentID      int64        `json:"student_id"`
	SubjectID      int64        `json:"subject_id"`
	GroupID        int64        `json:"group_id"`
	Average        *json.Number `json:"average"`
	FinalHint      *int         `json:"final_hint"`
	RequiredTotal  int          `json:"required_total"`
	RequiredPassed int          `json:"required_passed"`
}

type gradingTotal struct {
	gradeSummary
	numerator, denominator *string
}

func readGradingTotals(ctx context.Context, tx pgx.Tx, uid int64, root bool, scope *stateScope) ([]gradingTotal, error) {
	cte := gradingCTE
	args := []any{uid, root}
	if scope != nil && scope.board() {
		cte = strings.Replace(cte, "WHERE NOT l.archived AND", "WHERE l.subject_id=$3 AND l.group_id=$4 AND NOT l.archived AND", 1)
		args = append(args, scope.SubjectID, scope.GroupID)
	}
	rows, err := tx.Query(ctx, cte+` SELECT student_id,subject_id,group_id,average::text,final_hint,required_total,required_passed,numerator::text,denominator::text FROM summaries ORDER BY group_id,subject_id,student_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals := []gradingTotal{}
	for rows.Next() {
		var t gradingTotal
		var average *string
		if err = rows.Scan(&t.StudentID, &t.SubjectID, &t.GroupID, &average, &t.FinalHint, &t.RequiredTotal, &t.RequiredPassed, &t.numerator, &t.denominator); err != nil {
			return nil, err
		}
		if average != nil {
			n := json.Number(*average)
			t.Average = &n
		}
		totals = append(totals, t)
	}
	return totals, rows.Err()
}
