package webhooks

import (
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/schema"
)

// OutboxTable is the table that the plugin declares. It holds the events to
// deliver, one row for each event and target.
//
// Not built: the sender that delivers the rows, and the events that write
// them. The table is empty until then.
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
