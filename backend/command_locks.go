package main

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
)

func queueCommandKind(kind string) bool {
	switch kind {
	case "join", "leave", "event_update", "event_action", "strategy", "next", "skip", "finish", "move", "remove", "shuffle":
		return true
	default:
		return false
	}
}

// acquireCommandLocks precedes both request replay lookup and all permission
// reads in a READ COMMITTED transaction. Catalog/membership writers exclude all
// queue and grade commands, so those reads remain valid until commit. Never
// upgrade the barrier: order is request identity, barrier, cell/event, revision.
func acquireCommandLocks(ctx context.Context, tx pgx.Tx, uid int64, c command, key string) error {
	// Two-int advisory keys are disjoint from the legacy one-bigint barrier.
	// Hash collisions only serialize unrelated requests; they cannot bypass a lock.
	identity := strconv.FormatInt(uid, 10) + ":" + key
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(764292, hashtext($1))", identity); err != nil {
		return err
	}
	shared := queueCommandKind(c.Kind) || c.Kind == "grade"
	barrier := "SELECT pg_advisory_xact_lock(764291::bigint)"
	if shared {
		barrier = "SELECT pg_advisory_xact_lock_shared(764291::bigint)"
	}
	if _, err := tx.Exec(ctx, barrier); err != nil {
		return err
	}
	if c.Kind == "grade" {
		// Include both complete int64 IDs, without truncating them to int32.
		cell := strconv.FormatInt(c.UserID, 10) + ":" + strconv.FormatInt(c.LabID, 10)
		_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(764293, hashtext($1))", cell)
		return err
	}
	// queueCommand locks its event row before reading or mutating the queue.
	// Unknown commands conservatively use the exclusive barrier as well.
	return nil
}
