package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// purgeAttempts is how many times a purge runs a delete that keeps losing
// deadlocks. One more attempt was always enough when four purges raced on
// MySQL.
const purgeAttempts = 4

// PurgeOptions holds the cutoffs of Purge. A zero cutoff leaves its table
// alone.
type PurgeOptions struct {
	// SessionsBefore removes the sessions that expired before it, as
	// PurgeExpiredSessions does.
	SessionsBefore time.Time
	// TokensBefore removes the tokens that expired before it, and those with
	// no expiry that were consumed or revoked before it, as
	// PurgeExpiredTokens does.
	TokensBefore time.Time
	// AuditEventsBefore removes the audit events recorded before it, as
	// PurgeAuditEvents does.
	AuditEventsBefore time.Time
}

// Purge runs each of the store's purges once. The sessions, tokens and audit
// events go up to the cutoffs in opts. The expired rate-limit counters,
// one-time codes and value reservations always go: they take no cutoff,
// because an expired row of theirs already acts as a missing one. A purge
// that fails does not stop the others, and the error joins the failures,
// each naming its table.
//
// Purge only deletes rows, so it is safe to run from several processes at
// once. Two of them can deadlock on MySQL and SQL Server. The database then
// undoes the delete of one, and that purge runs its delete again. Inside a
// Transaction a deadlock is returned, because it ends the whole transaction.
//
// engine.BootConfig.Purge runs it on a timer in every replica. Without that,
// the application runs it from its own scheduler or from a job, such as a
// Kubernetes CronJob.
func (s *Store) Purge(ctx context.Context, opts PurgeOptions) error {
	var failed []error
	note := func(table string, err error) {
		if err != nil {
			failed = append(failed, fmt.Errorf("store: purge %s: %w", table, err))
		}
	}
	if !opts.SessionsBefore.IsZero() {
		note(models.SessionTable, s.PurgeExpiredSessions(ctx, opts.SessionsBefore))
	}
	if !opts.TokensBefore.IsZero() {
		note(models.TokenTable, s.PurgeExpiredTokens(ctx, opts.TokensBefore))
	}
	if !opts.AuditEventsBefore.IsZero() {
		note(models.AuditLogTable, s.PurgeAuditEvents(ctx, opts.AuditEventsBefore))
	}
	note(models.RateLimitTable, s.PurgeExpiredRateLimits(ctx))
	note(models.VerificationCodeTable, s.PurgeExpiredVerificationCodes(ctx))
	note(models.ReservedValueTable, s.PurgeExpiredReservedValues(ctx))
	return errors.Join(failed...)
}

// purge deletes the rows of m that match where. Every purge deletes through
// it, so that one that loses a deadlock to another process's purge runs its
// delete again. A delete inside a transaction runs once; see lostDeadlock.
func (s *Store) purge(ctx context.Context, m behemoth.Model, where clause.Expression) error {
	for attempt := 1; ; attempt++ {
		err := s.db.DeleteMany(ctx, m, where)
		if !s.lostDeadlock(err) || attempt == purgeAttempts {
			return err
		}
	}
}

// lostDeadlock reports whether err is a deadlock after which the statement, or
// the transaction s opened for it, can run again. A purge can deadlock with
// another purge, and with a request that writes a row the purge is deleting,
// such as an expired counter. The database undoes what lost. When s is bound to
// a transaction it is false:
// the deadlock ended the transaction, and a statement that succeeded after it
// would hide that the transaction's other writes are gone.
func (s *Store) lostDeadlock(err error) bool { return !s.inTx && errs.IsDeadlock(err) }
