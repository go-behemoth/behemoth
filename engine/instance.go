package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/messaging"
)

// Instance is a booted behemoth: the AuthContext that plugins and the
// application use, and the work Boot started for it. Boot returns it, and
// only the composition root holds it: plugins get the AuthContext alone.
//
// Close stops the work. An Instance must not be copied.
type Instance struct {
	// Auth holds behemoth's services. Close leaves it as it is: its services
	// keep working until the application closes the database.
	Auth *core.AuthContext

	cancel  context.CancelFunc // ends the secret watch
	running sync.WaitGroup     // the secret watch's goroutine
	mail    *messaging.DefaultMailer
	sms     *messaging.DefaultSMS
}

// Close stops what Boot started: it ends the secret watch, stops the mail
// and SMS queues from taking background sends, and waits until the watch has
// returned and the queued messages were sent, or until ctx is done. Each
// error names what did not finish, such as "mail queue: context deadline
// exceeded". Close can be called again, with a later deadline, to wait for
// what is still running.
//
// Close closes nothing Boot was given, such as the database, the key-value
// store, or the telemetry. After Close, SendAsync returns
// [messaging.ErrMailerClosed] or [messaging.ErrSMSClosed], and the other
// services of Auth keep working. An application shuts down in this order:
// its HTTP server, then Close, then its telemetry and its database.
func (i *Instance) Close(ctx context.Context) error {
	i.cancel()
	var mailErr, smsErr, watchErr error
	var wg sync.WaitGroup

	// At the same time, so that a slow mail provider doesn't use up the
	// time the SMS queue and the watch have.
	wg.Go(func() { mailErr = i.mail.Close(ctx) })
	wg.Go(func() { smsErr = i.sms.Close(ctx) })
	wg.Go(func() { watchErr = waitFor(ctx, &i.running) })
	wg.Wait()
	return errors.Join(named("mail queue", mailErr), named("sms queue", smsErr), named("secret watch", watchErr))
}

// waitFor waits until the goroutines of run have returned, or until ctx is
// done. When ctx ends first, the goroutine waitFor starts stays until run's
// goroutines have returned.
func waitFor(ctx context.Context, run *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		run.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// named prefixes err with what did not finish, and keeps nil as nil, which
// errors.Join leaves out.
func named(what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
