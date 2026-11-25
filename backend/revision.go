package main

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

func readRevision(ctx context.Context, q queryer) (string, error) {
	var revision string
	err := q.QueryRow(ctx, `SELECT version::text FROM state_revision WHERE singleton`).Scan(&revision)
	return revision, err
}

// All potentially contended domain work, audit and request insertion precede this
// short commit section. The row lock is held until commit: a reader observing N
// must also observe every mutation assigned a revision <= N.
func finishCommandRevision(ctx context.Context, tx pgx.Tx, uid int64, key string, domain string) (json.RawMessage, error) {
	var response []byte
	err := tx.QueryRow(ctx, `WITH revision AS (
 UPDATE state_revision SET version=version+1 WHERE singleton RETURNING version
 ), saved AS (
 UPDATE requests SET response=jsonb_build_object('ok',true,'revision',revision.version::text)
 FROM revision WHERE user_id=$1 AND key=$2 RETURNING response
 ) SELECT response, pg_notify('labturn_updates',json_build_object(
 'schema',current_schema(),'revision',(SELECT version::text FROM revision),'domain',$3::text)::text)::text FROM saved`, uid, key, domain).Scan(&response, new(string))
	return json.RawMessage(response), err
}

// First login creates a state-visible user even without a command. Include that
// change in the same ordering contract, and do not increment on ordinary reads.
func ensureStateUser(ctx context.Context, q queryer, uid int64) error {
	var ignored string
	return q.QueryRow(ctx, `WITH inserted AS (
 INSERT INTO users(id) VALUES($1) ON CONFLICT DO NOTHING RETURNING id
 ), revision AS (
 UPDATE state_revision SET version=version+1 WHERE singleton AND EXISTS(SELECT 1 FROM inserted) RETURNING version
 ) SELECT pg_notify('labturn_updates',json_build_object('schema',current_schema(),
 'revision',version::text)::text)::text FROM revision`, uid).Scan(&ignored)
}
