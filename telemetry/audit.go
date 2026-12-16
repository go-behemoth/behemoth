package telemetry

import (
	"context"
	"errors"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/identity"
)

// AuditOutcome says how the audited action ended.
type AuditOutcome string

const (
	OutcomeSuccess AuditOutcome = "success"
	OutcomeFailure AuditOutcome = "failure" // attempted and rejected: a wrong password, an expired token
	OutcomeDenied  AuditOutcome = "denied"  // stopped before it was attempted: a rate limit
)

// ActorType says what kind of actor ActorID names, and what kind of
// delegate DelegateID names.
type ActorType string

const (
	ActorUser      ActorType = "user"      // ActorID is a user id
	ActorService   ActorType = "service"   // ActorID is the id of a service, another program calling behemoth
	ActorAnonymous ActorType = "anonymous" // a call over a transport with no authenticated principal
	ActorSystem    ActorType = "system"    // behemoth itself or code in the process: a job, a CLI, a migration. ActorID is its name, when it gave one
)

// Audit event types behemoth records that are not named after a hook point.
// Events recorded for a hook point declared with an AuditSpec are named
// after the point ("auth.signIn.failed") unless the spec says otherwise. The
// types are part of behemoth's public contract, like the Field keys.
const (
	AuditUserCreated       = "user.created"
	AuditUserUpdated       = "user.updated"
	AuditUserDeleted       = "user.deleted"
	AuditRateLimitExceeded = "ratelimit.exceeded" // the first refused attempt of a rule's window, per key
	AuditMigrationApplied  = "migration.applied"
	AuditSecretRotated     = "crypto.secret.rotated"
	// AuditSecretResealed is recorded by engine.Instance.Reseal, which moves
	// the values sealed under a version of the master secret to the current
	// version. The event carries counts, and no value.
	AuditSecretResealed = "crypto.secret.resealed"
	// AuditSecretRetired is recorded by engine.Instance.RetireVersion, which
	// drops what depends on a version of the master secret and marks it
	// retired. The event carries counts, and no value.
	AuditSecretRetired = "crypto.secret.retired"
)

// AuditEvent is one recorded action: who did what to whom, how it ended,
// and when. Where a log line is for whoever operates the system, an audit
// event is the record of an action on an account, kept and queried.
type AuditEvent struct {
	// ID identifies a stored event. A recorder assigns it; Record ignores
	// the value it is given.
	ID   string
	Type string

	Outcome AuditOutcome // "" is recorded as OutcomeSuccess

	// ActorType and ActorID say who did it: the caller's principal (see
	// AuditActor). An empty ActorType is derived by NormalizeAuditEvent.
	ActorType ActorType
	ActorID   string

	// DelegateType and DelegateID say who acted on the actor's behalf: the
	// user who impersonates the actor, or the code in the process that ran
	// a flow for the actor (identity.System(name).For(userID)). Both are
	// empty when the actor acted itself.
	DelegateType ActorType
	DelegateID   string

	// SubjectType and SubjectID say what it was done to: SubjectType is the
	// table's canonical name ("users", "sessions", "tokens") for a row.
	SubjectType string
	SubjectID   string

	SessionID string
	RequestID string // "" is filled from the context
	IPAddress string
	UserAgent string

	// Metadata holds what is specific to the event type: a failure code, a
	// token kind. It is redacted like log fields, except that email
	// addresses are kept.
	Metadata  behemoth.M
	Timestamp time.Time // zero is recorded as the current time
}

// AuditRecorder stores audit events. It is the write side only, because a
// sink such as a log stream can record an event and cannot query one; see
// AuditReader.
type AuditRecorder interface {
	Record(ctx context.Context, event AuditEvent) error
}

// TxAuditRecorder is an AuditRecorder that can write an event through a
// database transaction, so the event commits or rolls back with the write it
// describes. The hook dispatcher uses RecordTx for audited data points and
// passes the adapter bound to the write's transaction. The database recorder
// (store.AuditRecorder) implements it.
type TxAuditRecorder interface {
	AuditRecorder
	RecordTx(ctx context.Context, tx behemoth.Database, event AuditEvent) error
}

// AuditReader reads recorded events back.
type AuditReader interface {
	Query(ctx context.Context, filter AuditFilter) (AuditPage, error)
}

// AuditFilter selects events. Every field that is set must match; the zero
// value selects everything.
type AuditFilter struct {
	Types       []string // any of these types
	Outcome     AuditOutcome
	ActorID     string
	SubjectType string
	SubjectID   string
	SessionID   string
	RequestID   string
	From        time.Time // recorded at or after From
	To          time.Time // recorded before To

	// Limit is the page size. Zero means DefaultAuditPageSize; values above
	// MaxAuditPageSize are lowered to it.
	Limit int
	// Cursor continues a query: the NextCursor of the page before. The
	// other fields must be the same as in that query.
	Cursor string
}

const (
	DefaultAuditPageSize = 50
	MaxAuditPageSize     = 500
)

// AuditPage is one page of a query, newest event first.
type AuditPage struct {
	Events []AuditEvent
	// NextCursor is the AuditFilter.Cursor of the next page, or "" when
	// this is the last one.
	NextCursor string
}

// NoOpAuditRecorder drops every event. Passing it to New turns auditing
// off: without it, Boot records to the audit_log table.
type NoOpAuditRecorder struct{}

func (NoOpAuditRecorder) Record(context.Context, AuditEvent) error { return nil }

// unsetAuditRecorder is what New puts in place of a nil recorder. It drops
// events like NoOpAuditRecorder, and tells Boot that the application chose
// no recorder, so the default one applies.
type unsetAuditRecorder struct{ NoOpAuditRecorder }

// AuditConfigured reports whether t was given an audit recorder. Boot uses
// the database recorder when it was not.
func (t *Telemetry) AuditConfigured() bool {
	_, unset := t.Audit.(unsetAuditRecorder)
	return t.Audit != nil && !unset
}

// NormalizeAuditEvent returns event as a recorder should store it:
//
//   - Timestamp: the current time in UTC when zero.
//   - RequestID: the context's request ID when empty.
//   - Outcome: OutcomeSuccess when empty.
//   - ActorType, when empty: ActorUser if ActorID is set. An event that
//     names no actor takes the caller on ctx (AuditActor), with its
//     delegate. A caller without a principal is ActorAnonymous when a
//     transport authenticated it or the event has a request ID, and
//     ActorSystem otherwise: code in the process that did not name itself.
//   - Metadata: a redacted copy (see Redact). Email addresses are kept.
//
// RecordAudit calls it. Code that hands an event to a recorder itself, like
// the dispatcher's in-transaction path, calls it first.
func NormalizeAuditEvent(ctx context.Context, event AuditEvent) AuditEvent {
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.RequestID == "" {
		event.RequestID = RequestIDFrom(ctx)
	}
	if event.Outcome == "" {
		event.Outcome = OutcomeSuccess
	}
	if event.ActorType == "" {
		switch caller := identity.CallerFrom(ctx); {
		case event.ActorID != "":
			event.ActorType = ActorUser
		case !caller.Principal().IsZero():
			event.ActorType, event.ActorID, event.DelegateType, event.DelegateID = AuditActor(caller)
		case caller.Peer().Transport != "" || event.RequestID != "":
			event.ActorType = ActorAnonymous
		default:
			event.ActorType = ActorSystem
		}
	}
	event.Metadata = auditRedactor.redact(event.Metadata)
	return event
}

var auditRedactor = newRedactor(options{allowEmails: true})

// AuditActor returns the actor and the delegate an audit event records for
// caller: its principal, and its delegate when it has one. A principal maps
// to the ActorType of its kind, and a system principal's name is its id. A
// caller without a principal, an anonymous one, returns empty values: who
// that is depends on where the call came from, which the code recording the
// event decides.
func AuditActor(caller identity.Caller) (actorType ActorType, actorID string, delegateType ActorType, delegateID string) {
	actorType, actorID = actorOf(caller.Principal())
	delegateType, delegateID = actorOf(caller.Delegate())
	return actorType, actorID, delegateType, delegateID
}

// actorOf returns the ActorType and id of p. The zero principal has none.
func actorOf(p identity.Principal) (ActorType, string) {
	switch p.Type {
	case identity.PrincipalUser:
		return ActorUser, p.ID
	case identity.PrincipalService:
		return ActorService, p.ID
	case identity.PrincipalSystem:
		return ActorSystem, p.ID
	}
	return "", ""
}

// RecordAudit normalizes event and records it, best effort: a failed write
// is logged at Error and returned, and the caller carries on. Components
// record through it, so no audit failure is dropped silently.
func (t *Telemetry) RecordAudit(ctx context.Context, event AuditEvent) error {
	event = NormalizeAuditEvent(ctx, event)
	err := t.Audit.Record(ctx, event)
	if err != nil {
		t.AuditFailed(ctx, event.Type, err)
	}
	return err
}

// AuditFailed reports an audit event of eventType that could not be stored:
// an Error line and one MetricAuditRecordFailures. RecordAudit calls it;
// code that calls a recorder itself calls it for the same result.
func (t *Telemetry) AuditFailed(ctx context.Context, eventType string, err error) {
	t.Logger.Error(ctx, "audit event could not be recorded", ErrorFields(err, behemoth.M{"audit_type": eventType}))
	t.Count(ctx, MetricAuditRecordFailures, behemoth.M{AttrType: eventType})
}

// MultiRecorder returns an AuditRecorder that records each event to every
// one of recorders, for example the database and a log stream a SIEM reads.
// A failing recorder does not stop the others; their errors are joined.
//
// The dispatcher looks inside it (Recorders), so a database recorder in the
// list still writes audited data points in their transaction.
func MultiRecorder(recorders ...AuditRecorder) AuditRecorder {
	return multiRecorder(recorders)
}

type multiRecorder []AuditRecorder

func (m multiRecorder) Record(ctx context.Context, event AuditEvent) error {
	var failures []error
	for _, r := range m {
		if err := r.Record(ctx, event); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Recorders returns the recorders m fans out to.
func (m multiRecorder) Recorders() []AuditRecorder { return m }

// SplitAuditRecorders flattens r (a MultiRecorder, possibly nested) and
// separates the recorders that can write in a transaction from the rest.
func SplitAuditRecorders(r AuditRecorder) (inTx []TxAuditRecorder, rest []AuditRecorder) {
	if multi, ok := r.(interface{ Recorders() []AuditRecorder }); ok {
		for _, child := range multi.Recorders() {
			t, o := SplitAuditRecorders(child)
			inTx, rest = append(inTx, t...), append(rest, o...)
		}
		return inTx, rest
	}
	if tx, ok := r.(TxAuditRecorder); ok {
		return []TxAuditRecorder{tx}, nil
	}
	if r != nil {
		rest = []AuditRecorder{r}
	}
	return nil, rest
}
