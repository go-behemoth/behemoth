package webhooks

import (
	"context"
	"errors"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/webhook"
)

// eventPoint is a point that one target or more gets the events of.
type eventPoint struct {
	plugin  *Plugin
	point   core.HookPoint
	senders []*sender
}

// eventPoints returns the points of the event targets, each once, in the order
// in which the targets name them.
func (p *Plugin) eventPoints() []*eventPoint {
	var points []*eventPoint
	index := map[core.HookPoint]*eventPoint{}
	for _, s := range p.senders {
		for _, point := range s.opts.Points {
			e, ok := index[point]
			if !ok {
				e = &eventPoint{plugin: p, point: point}
				index[point] = e
				points = append(points, e)
			}
			e.senders = append(e.senders, s)
		}
	}
	return points
}

// register attaches the handler that writes the point's events. phase is the
// point's.
//
// The event of a user write is written by a handler on the point inside the
// write's transaction: one on the point after the commit could miss a crash
// between the two. It has the lowest priority, so that it runs after the
// handlers that can still fail the write.
func (e *eventPoint) register(reg core.HookRegistry, phase core.HookPhase) error {
	opts := &core.HookOptions{Priority: core.PriorityLowest}
	for inside, committed := range committedPoints {
		if e.point == committed {
			return reg.OnAfter(inside, e.inTransaction, opts)
		}
	}
	if phase == core.FailedHookPhase {
		return reg.OnFailed(e.point, e.failed, opts)
	}
	return reg.OnAfter(e.point, e.after, opts)
}

// inTransaction writes the events of a user write through its transaction, so
// that they commit or roll back with it. An error rolls the write back. The
// senders wake up once the transaction has committed.
func (e *eventPoint) inTransaction(hctx *core.HookContext, result any) error {
	data, err := e.plugin.resultData(e.point, hctx.Values, result)
	if err != nil {
		return err
	}
	rows, err := e.rows(data)
	if err != nil {
		return err
	}
	for _, row := range rows {
		// The error is returned as it is: MongoDB's driver reads from it
		// whether to run the transaction again.
		if err := hctx.Tx.DB().Create(hctx.Ctx, row); err != nil {
			return err
		}
	}
	hctx.Tx.AfterCommit(hctx.Ctx, func(context.Context) {
		for _, s := range e.senders {
			s.wake()
		}
	})
	return nil
}

func (e *eventPoint) after(hctx *core.HookContext, result any) error {
	data, err := e.plugin.resultData(e.point, hctx.Values, result)
	if err != nil {
		return err
	}
	return e.write(hctx.Ctx, data)
}

func (e *eventPoint) failed(hctx *core.HookContext, reason core.FailureReason) error {
	data, err := e.plugin.failureData(hctx.Values, reason)
	if err != nil {
		return err
	}
	return e.write(hctx.Ctx, data)
}

// write stores the events of an operation that is over, and wakes the senders.
// It goes on when ctx ends, since a client that has left doesn't undo the
// operation. An event that can't be stored is lost. The dispatcher logs the
// error, and the events of the other targets are stored all the same.
func (e *eventPoint) write(ctx context.Context, data behemoth.M) error {
	rows, err := e.rows(data)
	if err != nil {
		return err
	}
	ctx, cancel := statement(ctx)
	defer cancel()
	var failed []error
	for i, row := range rows {
		if err := retryDeadlock(func() error { return e.plugin.store.DB().Create(ctx, row) }); err != nil {
			failed = append(failed, err)
			continue
		}
		e.senders[i].wake()
	}
	return errors.Join(failed...)
}

// rows returns a row for each sender, in their order, with the event that has
// data. Each is due now.
func (e *eventPoint) rows(data behemoth.M) ([]*outboxRow, error) {
	now := e.plugin.store.Now()
	body, err := eventBody(e.point, now, data)
	if err != nil {
		return nil, err
	}
	// Some databases store milliseconds. One that rounds up would make the
	// row due after the wake-up.
	due := now.Truncate(time.Millisecond)
	rows := make([]*outboxRow, len(e.senders))
	for i, s := range e.senders {
		rows[i] = &outboxRow{ID: webhook.NewID(), Target: s.name, Point: string(e.point), Body: body, NextAttemptAt: &due, CreatedAt: due}
	}
	return rows, nil
}
