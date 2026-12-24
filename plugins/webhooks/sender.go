package webhooks

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/webhook"
)

const (
	// pollInterval is how often a sender looks for due rows.
	pollInterval = 5 * time.Second
	// maxSends is how many events a sender posts at once.
	maxSends = 8
	// sendTimeout bounds one request, the answer included.
	sendTimeout = 15 * time.Second
	// statementTimeout bounds each read and write of a sender. SQL Server can
	// take 5 seconds to end a deadlock.
	statementTimeout = 10 * time.Second
	// lease is how long a claimed row belongs to its sender. The claim, the
	// request, and the write of its result take 35 seconds at most, and the
	// rest is for replicas whose clocks differ.
	lease = time.Minute
	// stopGrace is how long a request in progress may go on once the
	// plugin's work was told to stop.
	stopGrace = 5 * time.Second

	// keepEvents is how long a row stays after its event. The attempts end
	// after about three days, so an operator has the rest of the week to look
	// at the rows of the events that weren't delivered.
	keepEvents = 7 * 24 * time.Hour
	// cleanUpInterval is the time between two deletes of older rows.
	cleanUpInterval = time.Hour
)

// retryWaits are the waits between the attempts to deliver an event: the
// example schedule of the Standard Webhooks specification, about three days
// in all.
var retryWaits = [...]time.Duration{
	5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 5 * time.Hour,
	10 * time.Hour, 14 * time.Hour, 20 * time.Hour, 24 * time.Hour,
}

// The results of an attempt, as the result attribute of
// telemetry.MetricWebhookDeliveries and telemetry.SpanWebhookDeliver.
const (
	resultDelivered = "delivered"
	resultRetry     = "retry"  // it failed, and the event will be sent again
	resultFailed    = "failed" // it failed, and it was the last one
	// resultSkipped is on spans only: another sender claimed the row first, so
	// there was no attempt.
	resultSkipped = "skipped"
)

// eventAttempts is how often an event is sent, the first time included.
const eventAttempts = len(retryWaits) + 1

// retryWait returns how long an event waits after its failed attempt, counted
// from 1, and up to a tenth longer, so that events that failed together don't
// come back together. It returns false after the last attempt.
func retryWait(attempt int) (time.Duration, bool) {
	if attempt >= eventAttempts {
		return 0, false
	}
	wait := retryWaits[attempt-1]
	return wait + rand.N(wait/10), true
}

// RunBackground implements [core.BackgroundPlugin]. It sends the events in
// [OutboxTable] to their targets, with a loop for each target, and deletes the
// rows that are older than 7 days. The delete runs without a target too: the
// rows of one that left the options hold personal data, and nothing else would
// delete them.
//
// Once ctx is done it starts no request, and returns when the ones in progress
// have ended, or were cut short 5 seconds later. An event whose request was cut
// short is due at once, for another replica to send.
func (p *Plugin) RunBackground(ctx context.Context) {
	var wg sync.WaitGroup
	for _, s := range p.senders {
		wg.Go(func() { s.run(ctx) })
	}
	wg.Go(func() { p.cleanUp(ctx) })
	wg.Wait()
}

// cleanUp deletes the rows older than keepEvents every cleanUpInterval, until
// ctx is done. The first delete comes at a random point in the first interval,
// so that replicas started together rarely delete at the same moment.
//
// It has no spans: DeleteOlder deletes one row at a time, and each delete would
// be a trace of its own.
func (p *Plugin) cleanUp(ctx context.Context) {
	ctx = telemetry.ContextWithoutSpans(ctx)
	timer := time.NewTimer(rand.N(cleanUpInterval))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := caught(func() error {
			return (&outboxRow{}).DeleteOlder(ctx, p.store.DB(), p.store.Now().Add(-keepEvents))
		})
		if err != nil && ctx.Err() == nil {
			p.log.Warn(ctx, "old webhook events couldn't be deleted; trying again at the next interval",
				telemetry.ErrorFields(err, behemoth.M{"interval": cleanUpInterval.String()}))
		}
		timer.Reset(cleanUpInterval)
	}
}

// sender sends the events of one entry of Options.Events. Every replica runs
// one for each target, over the same rows. The claim of a row decides which
// one sends it.
type sender struct {
	plugin *Plugin
	name   string // the target's key in Options.Events
	opts   EventTarget
	woken  chan struct{} // holds one wake-up

	poster *webhook.Poster // set by Init
}

func newSender(p *Plugin, name string, opts EventTarget) *sender {
	return &sender{plugin: p, name: name, opts: opts, woken: make(chan struct{}, 1)}
}

// wake makes the sender look for due rows now and not at its next poll. It
// never blocks. The handler that writes a row calls it once the row has
// committed (events.go).
func (s *sender) wake() {
	select {
	case s.woken <- struct{}{}:
	default: // a wake-up is waiting already
	}
}

// run sends the target's due rows until ctx is done, and returns once no
// request is in progress.
func (s *sender) run(ctx context.Context) {
	// The requests outlive ctx by stopGrace at most.
	sending, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(stopGrace, cancel) })()

	b := &batch{sending: sending, room: make(chan struct{}, maxSends)}
	defer b.running.Wait()
	for {
		more := false
		err := caught(func() (err error) {
			more, err = s.sendDue(ctx, b)
			return err
		})
		if err != nil && ctx.Err() == nil {
			s.plugin.log.Warn(ctx, "webhook events couldn't be read or claimed; trying again at the next poll",
				telemetry.ErrorFields(err, behemoth.M{"target": s.name, "interval": pollInterval.String()}))
		}
		if !more && !s.wait(ctx) {
			return
		}
	}
}

// wait returns true at the next poll or wake-up, and false once ctx is done.
func (s *sender) wait(ctx context.Context) bool {
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	case <-s.woken:
	}
	return true
}

// batch is the requests that a sender has in progress.
type batch struct {
	sending context.Context // the requests end with it
	room    chan struct{}   // holds a value for each request
	running sync.WaitGroup
}

// sendDue reads the due rows, and starts a request for each one that it
// claims, waiting for room before each. It returns true when it should be
// called again at once: more rows may be due, and it claimed one of these.
// Without a claim it returns false, so that rows it can never claim don't
// keep it busy.
//
// The read has no span. It runs at every poll, and with one, each poll would be
// a trace of its own, also when no row is due.
func (s *sender) sendDue(ctx context.Context, b *batch) (more bool, err error) {
	reading, cancel := context.WithTimeout(telemetry.ContextWithoutSpans(ctx), statementTimeout)
	defer cancel()
	rows, err := (&outboxRow{Target: s.name}).Due(reading, s.plugin.store.DB(), s.plugin.store.Now(), maxSends)
	if err != nil {
		return false, err
	}
	claimed := false
	for _, m := range rows {
		started, err := s.start(ctx, b, m.(*outboxRow))
		if err != nil {
			return false, err
		}
		claimed = claimed || started
	}
	return claimed && len(rows) == maxSends, nil
}

// start waits for room, claims row, and sends it in a goroutine of its own.
// It returns false when ctx is done or another sender has the row.
//
// The claim, the request, and the write of the result are in one span,
// telemetry.SpanWebhookDeliver. It is started from b.sending, whose values are
// those of ctx, because the request has to end with that context.
func (s *sender) start(ctx context.Context, b *batch, row *outboxRow) (started bool, err error) {
	select {
	case <-ctx.Done():
		return false, nil
	case b.room <- struct{}{}:
	}
	defer func() {
		if !started {
			<-b.room
		}
	}()
	if ctx.Err() != nil { // both cases were ready
		return false, nil
	}
	sending, span := s.plugin.tel.StartSpan(b.sending, telemetry.SpanWebhookDeliver,
		behemoth.M{telemetry.AttrTarget: s.name, telemetry.AttrPoint: row.Point, "webhook_id": row.ID})
	err = caught(func() (err error) {
		claiming, cancel := statement(sending)
		defer cancel()
		started, err = row.Claim(claiming, s.plugin.store.DB(), s.plugin.store.Now().Add(lease))
		return err
	})
	if !started {
		if err == nil {
			span.SetAttributes(behemoth.M{telemetry.AttrResult: resultSkipped})
		}
		telemetry.FinishSpan(span, err)
		return false, err
	}
	span.SetAttributes(s.fields(row)) // the claim has counted the attempt
	b.running.Go(func() {
		defer func() { <-b.room }()
		telemetry.FinishSpan(span, s.deliver(sending, row))
	})
	return true, nil
}

// deliver makes the attempt that row was claimed for, and stores its result.
// When the result can't be stored, the row is due again after its lease.
//
// The request ends with ctx, and the write of the result does not. deliver has
// logged the error that it returns, which is there for the span: the attempt
// failed, or its result couldn't be stored.
func (s *sender) deliver(ctx context.Context, row *outboxRow) error {
	// A row that was due with all its attempts used is one whose sender died in
	// the last attempt. It ends here, without another request.
	failure := errors.New("a process stopped during the last attempt")
	if row.Attempts <= eventAttempts {
		failure = caught(func() error { return s.send(ctx, row) })
	}
	stopped := failure != nil && ctx.Err() != nil
	if stopped {
		failure = errors.New("the process stopped before the receiver answered")
	}
	err := caught(func() error {
		storing, cancel := statement(ctx)
		defer cancel()
		if failure == nil {
			s.count(ctx, resultDelivered)
			return row.Delivered(storing, s.plugin.store.DB())
		}
		return s.reschedule(storing, row, failure, stopped)
	})
	if err != nil {
		s.plugin.log.Warn(ctx, "the result of a webhook event's attempt couldn't be stored; the event may be sent again",
			telemetry.ErrorFields(err, s.fields(row)))
	}
	return errors.Join(failure, err)
}

// send posts row's event once, signed with the secret as it is now. It returns
// nil when the receiver answered with a 2xx status, even when the rest of the
// answer can't be read.
func (s *sender) send(ctx context.Context, row *outboxRow) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	status, _, err := s.poster.Send(ctx, row.ID, []byte(row.Body), 0)
	switch {
	case status/100 == 2:
		return nil
	case status != 0:
		return fmt.Errorf("the receiver answered %d, not a 2xx status", status)
	}
	return err
}

// reschedule sets the time of the attempt after a failed one: after a wait, at
// once when a stop cut the attempt short, or never after the last one. An
// attempt that was cut short counts, so an event has the same number of them
// however often its senders are stopped.
//
// It logs and counts the failure. The end of an event is logged as an error,
// since nothing sends the event again. Only the sender that stored the end
// reports it. When the write failed, or another sender has claimed the row
// since, the end is reported by the sender that stores it.
func (s *sender) reschedule(ctx context.Context, row *outboxRow, failure error, stopped bool) error {
	var next *time.Time
	if wait, ok := retryWait(row.Attempts); ok {
		if stopped {
			wait = 0
		}
		at := s.plugin.store.Now().Add(wait)
		next = &at
	}
	stored, err := row.Reschedule(ctx, s.plugin.store.DB(), next)
	fields := s.fields(row)
	if stored && next == nil {
		s.plugin.log.Error(ctx, "webhook event given up after its last attempt", telemetry.ErrorFields(failure, fields))
		s.count(ctx, resultFailed)
		return nil
	}
	if stored {
		fields["next_attempt_at"] = *next
	}
	s.plugin.log.Warn(ctx, "webhook event not delivered", telemetry.ErrorFields(failure, fields))
	s.count(ctx, resultRetry)
	return err
}

// count counts an attempt, and puts its result on the span that ctx carries.
func (s *sender) count(ctx context.Context, result string) {
	telemetry.SpanFrom(ctx).SetAttributes(behemoth.M{telemetry.AttrResult: result})
	s.plugin.tel.Count(ctx, telemetry.MetricWebhookDeliveries, behemoth.M{telemetry.AttrTarget: s.name, telemetry.AttrResult: result})
}

// fields returns what names row in a log line. The body stays out: it holds
// personal data. The claim that ends the row of a dead sender counted one more
// attempt than there was.
func (s *sender) fields(row *outboxRow) behemoth.M {
	return behemoth.M{"target": s.name, telemetry.FieldPoint: row.Point, "webhook_id": row.ID, "attempt": min(row.Attempts, eventAttempts)}
}

// statement returns the context of one write. It goes on when ctx ends, so that
// a stop doesn't interrupt a claim that the database may have made already.
func statement(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), statementTimeout)
}

// caught runs fn and returns its error, or an internal error when fn panics,
// such as in the application's secret source. The senders run in goroutines of
// their own, where a panic would end the process.
func caught(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errs.NewInternalError("webhooks.RunBackground", fmt.Errorf("panic: %v", r))
		}
	}()
	return fn()
}
