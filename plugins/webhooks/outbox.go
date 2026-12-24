package webhooks

import (
	"context"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

// OutboxTable is the table that the plugin declares. It holds the events to
// deliver, one row for each event and target. Plugin.RunBackground sends them.
const OutboxTable = "webhook_outbox"

// Columns of OutboxTable.
const (
	colID            = "id"
	colTarget        = "target"
	colPoint         = "point"
	colBody          = "body"
	colAttempts      = "attempts"
	colNextAttemptAt = "next_attempt_at"
	colCreatedAt     = "created_at"
)

// outboxRow is a row of webhook_outbox: one event for one target. See
// ADR-0021.
type outboxRow struct {
	// ID is the webhook-id of every attempt (webhook.NewID), so that the
	// receiver can recognize an event it got before.
	ID     string
	Target string // the target's name in the options
	Point  string // the hook point, which is the type in Body
	// Body is the request's body, as it is sent. It is signed at each attempt
	// and not here, since the signature covers the attempt's time.
	Body     string
	Attempts int // the attempts that were started
	// NextAttemptAt is when the row is due. It is nil once the last attempt
	// has failed: the row is then never due again, and stays for an operator
	// to look at until it is deleted for its age.
	NextAttemptAt *time.Time
	CreatedAt     time.Time
}

func (r *outboxRow) SchemaName() string     { return OutboxTable }
func (r *outboxRow) PrimaryKeyName() string { return colID }
func (r *outboxRow) PrimaryKeyField() any   { return r.ID }
func (r *outboxRow) New() behemoth.Model    { return &outboxRow{} }

func (r *outboxRow) ToMap() (map[string]any, error) {
	var next any // NULL, where a nil *time.Time in an any would not be nil
	if r.NextAttemptAt != nil {
		next = *r.NextAttemptAt
	}
	return map[string]any{
		colID:            r.ID,
		colTarget:        r.Target,
		colPoint:         r.Point,
		colBody:          r.Body,
		colAttempts:      r.Attempts,
		colNextAttemptAt: next,
		colCreatedAt:     r.CreatedAt,
	}, nil
}

func (r *outboxRow) FromMap(m map[string]any) error {
	r.ID, _ = m[colID].(string)
	r.Target, _ = m[colTarget].(string)
	r.Point, _ = m[colPoint].(string)
	r.Body, _ = m[colBody].(string)
	r.Attempts = intOf(m[colAttempts])
	r.NextAttemptAt = nil
	if t, ok := m[colNextAttemptAt].(time.Time); ok {
		r.NextAttemptAt = &t
	}
	r.CreatedAt, _ = m[colCreatedAt].(time.Time)
	return nil
}

// The methods below are the statements that a sender runs (sender.go). Every
// replica runs senders over the same table, so a sender claims a row before it
// posts it, and only one of them gets the row.
//
// They are methods, and exported, so that the contract test in tests/store
// can run them on every database, on the model that Declare registers. A
// sender calls them outside a transaction.

// Due returns the rows of r.Target that are due at now, limit of them at
// most, the longest waiting first. Another sender may get the same rows, so
// Claim each one before it is posted.
func (r *outboxRow) Due(ctx context.Context, db behemoth.Database, now time.Time, limit int) ([]behemoth.Model, error) {
	var rows []behemoth.Model
	err := retryDeadlock(func() (err error) {
		rows, err = db.FindMany(ctx, &outboxRow{}, clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
			{Field: colTarget, Operator: clause.OpEqual, Value: r.Target},
			{Field: colNextAttemptAt, Operator: clause.OpLessEq, Value: now},
		}}, &behemoth.QueryOptions{Limit: limit, OrderBy: behemoth.Order{Field: colNextAttemptAt, Direction: behemoth.Asc}})
		return err
	})
	return rows, err
}

// Claim takes r for one attempt, and counts it. It returns false when the row
// is no longer as r was read: another sender claimed it, or it is gone.
//
// until ends the lease. The row is not due before then, and due again after
// it, which is how the row of a sender that died is sent. until has to be
// later than the attempt can take, with a margin for replicas whose clocks
// differ and for the seconds that a claim can wait for the database.
func (r *outboxRow) Claim(ctx context.Context, db behemoth.Database, until time.Time) (bool, error) {
	ok, err := r.update(ctx, db, behemoth.M{colAttempts: r.Attempts + 1, colNextAttemptAt: until})
	if ok {
		r.Attempts++
		r.NextAttemptAt = &until
	}
	return ok, err
}

// Reschedule ends the attempt that r was claimed for, after a failure. The
// row is due again at next, or never when next is nil. It returns false, and
// changes nothing, when the lease ended and another sender claimed the row
// since: the row is then that sender's.
func (r *outboxRow) Reschedule(ctx context.Context, db behemoth.Database, next *time.Time) (bool, error) {
	var value any // NULL, as in ToMap
	if next != nil {
		value = *next
	}
	ok, err := r.update(ctx, db, behemoth.M{colNextAttemptAt: value})
	if ok {
		r.NextAttemptAt = next
	}
	return ok, err
}

// Delivered deletes the row of r once its event was delivered. It has no
// guard: whoever holds the row by now, the receiver has the event. A row that
// is gone already is not an error.
func (r *outboxRow) Delivered(ctx context.Context, db behemoth.Database) error {
	return deleteRow(ctx, db, r)
}

// deleteBatch is how many rows DeleteOlder reads at a time.
const deleteBatch = 500

// DeleteOlder deletes every row created before cutoff, whichever target it is
// for and whether or not it has attempts left.
//
// It deletes the rows one by one, by their keys. On MySQL, one statement for all
// of them, or for many keys, can deadlock with a user write. The DELETE locks
// gaps between the rows that it passes, and waits for a row that the write has
// added and not committed. The write adds a row for each target in the same
// transaction. If its next row belongs in a locked gap, each waits for the
// other, and MySQL may end the write.
//
// After each delete it waits for as long as the delete took, because SQLite has
// one write lock and no queue for it. A user write that finds the lock taken
// tries again after up to 100 ms. If the next delete started at once, the write
// could keep missing the lock until its busy_timeout ends and it fails.
//
// When ctx ends, also during a wait, it returns the error of ctx. Rows that it
// has already deleted stay deleted.
func (r *outboxRow) DeleteOlder(ctx context.Context, db behemoth.Database, cutoff time.Time) error {
	for {
		var rows []behemoth.Model
		err := retryDeadlock(func() (err error) {
			rows, err = db.FindMany(ctx, &outboxRow{}, clause.Expression{Conditions: []clause.Condition{
				{Field: colCreatedAt, Operator: clause.OpLessThan, Value: cutoff},
			}}, &behemoth.QueryOptions{Limit: deleteBatch, OrderBy: behemoth.Order{Field: colCreatedAt, Direction: behemoth.Asc}})
			return err
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			started := time.Now()
			if err := deleteRow(ctx, db, row); err != nil {
				return err
			}
			if err := pause(ctx, time.Since(started)); err != nil {
				return err
			}
		}
		if len(rows) < deleteBatch {
			return nil
		}
	}
}

// pause waits for d. It returns the error of ctx when ctx ends first.
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// deleteRow deletes row. It is not an error when the row is gone already.
func deleteRow(ctx context.Context, db behemoth.Database, row behemoth.Model) error {
	err := retryDeadlock(func() error { return db.Delete(ctx, row) })
	if errs.IsNotFound(err) {
		return nil
	}
	return err
}

// update writes changes to the row of r, while its number of attempts is
// still r's. Every claim raises that number, so of several senders that read
// the same row one writes, and a sender whose row was claimed again does not.
// The time of the next attempt couldn't be the guard: the databases store it
// with different precision.
func (r *outboxRow) update(ctx context.Context, db behemoth.Database, changes behemoth.M) (bool, error) {
	err := retryDeadlock(func() error {
		return db.UpdateOne(ctx, &outboxRow{}, clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
			{Field: colID, Operator: clause.OpEqual, Value: r.ID},
			{Field: colAttempts, Operator: clause.OpEqual, Value: r.Attempts},
		}}, changes)
	})
	if errs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// deadlockTries is how often a statement runs before its deadlock is
// returned.
const deadlockTries = 5

// retryDeadlock runs statement again when the database ended it to break a
// deadlock, which undoes the statement. On SQL Server, Due and Claim can
// deadlock: Due locks the index and then the row, and Claim the row and then
// the index. The statement must not be part of a transaction, which the
// deadlock would have ended.
func retryDeadlock(statement func() error) error {
	for try := 1; ; try++ {
		if err := statement(); !errs.IsDeadlock(err) || try == deadlockTries {
			return err
		}
	}
}

// intOf reads an integer column in whichever width the driver returned.
func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	}
	return 0
}

// outboxTable declares webhook_outbox. It has no foreign key to users: the
// event of a deleted user is delivered after the user is gone.
//
// body is text and not json, because a database may store a json column in a
// form of its own, with its keys in another order.
func outboxTable() schema.Table {
	return schema.Table{
		Name: OutboxTable,
		Columns: []schema.Column{
			{Name: colID, Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			{Name: colTarget, Type: schema.ColTypeString, Length: 64},
			{Name: colPoint, Type: schema.ColTypeString, Length: 128}, // as in audit_log.event_type
			{Name: colBody, Type: schema.ColTypeText},
			{Name: colAttempts, Type: schema.ColTypeInteger},
			{Name: colNextAttemptAt, Type: schema.ColTypeTimestamp, Nullable: true},
			{Name: colCreatedAt, Type: schema.ColTypeTimestamp},
		},
		// What a sender finds the due rows of one target by. The target comes
		// first, so that the rows waiting for a target that is down don't slow
		// the queries of the others.
		Indexes: []schema.Index{{Name: "idx_webhook_outbox_target_next_attempt_at", Columns: []string{colTarget, colNextAttemptAt}}},
	}
}
