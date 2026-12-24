package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/models"
)

// ErrInstanceClosed is the error of Instance.Ready once Close has been
// called.
var ErrInstanceClosed = errors.New("engine: the instance is closed")

// readyUserID is the id Ready looks up in the users table. It has the form
// of the ids Behemoth writes, so that a column typed for them accepts it,
// and it is never one of them: they are random, and this one is all zeros.
const readyUserID = "00000000-0000-0000-0000-000000000000"

// readyKey is the key Ready reads from the key-value storage. Nothing
// writes it.
const readyKey = "behemoth:ready"

// Instance is a booted behemoth: the AuthContext that plugins and the
// application use, and the work Boot started for it. Boot returns it, and
// only the composition root holds it: plugins get the AuthContext alone.
//
// Close stops the work, and Ready reports whether the instance can serve.
// An Instance must not be copied.
type Instance struct {
	// Auth holds behemoth's services. Close leaves it as it is: its services
	// keep working until the application closes the database.
	Auth *core.AuthContext

	db     behemoth.Database        // the database Boot was given, for Ready
	kv     behemoth.KeyValueStorage // the key-value storage Boot was given, for Ready; nil without one
	closed atomic.Bool              // set by Close, so that Ready fails from then on

	cancel    context.CancelFunc // ends the watches, the purges and the plugins' background work
	watchDone chan struct{}      // closed when the secret watch returns; nil when Boot started none
	// servicesDone is closed when the watches of the services' keys have
	// returned; nil when Boot started none.
	servicesDone chan struct{}
	purgeDone    chan struct{} // closed when the purges have stopped; nil when Boot started none
	pluginWork   []pluginWork  // the plugins' background work, in the order of plugins
	mail         *messaging.DefaultMailer
	sms          *messaging.DefaultSMS
	// plugins are the booted plugins in the order Boot registered them,
	// which is their dependency order. Under ADR-0016, the methods that
	// retire a version of the master secret go through the plugins that own
	// values in this order, after the store.
	plugins []core.Plugin
	// skipSecretVersions is PrepareConfig.SkipSecretVersions: without the
	// secret_versions table, RetireVersion marks nothing.
	skipSecretVersions bool
}

// Close stops what Boot started. It ends the secret watch, the watches of the
// services' keys (BootConfig.Services), the purges (BootConfig.Purge), and the
// plugins' background work (core.BackgroundPlugin), and stops the mail and SMS
// queues from taking background sends. It then waits until all of it has
// stopped and the queued messages were sent, or until ctx is done. A purge that
// is running is interrupted, and leaves its rows for the next one.
//
// Each error names what did not finish, such as "mail queue: context deadline
// exceeded", or "background work of webhooks: context deadline exceeded" for
// the work of the plugin webhooks. A part that had nothing left to do is not
// named, even when ctx has already ended. Close can be called again, with a
// later deadline, to wait for what is still running.
//
// Close closes nothing Boot was given, such as the database, the key-value
// store, or the telemetry. From the start of Close, Ready returns
// [ErrInstanceClosed]. After Close, SendAsync returns
// [messaging.ErrMailerClosed] or [messaging.ErrSMSClosed], and the other
// services of Auth keep working. An application shuts down in this order:
// its HTTP server, then Close, then its telemetry and its database.
func (i *Instance) Close(ctx context.Context) error {
	i.closed.Store(true)
	i.cancel()
	var mailErr, smsErr, watchErr, servicesErr, purgeErr error
	var wg sync.WaitGroup

	// At the same time, so that a slow mail provider doesn't use up the
	// time the other parts have.
	wg.Go(func() { mailErr = i.mail.Close(ctx) })
	wg.Go(func() { smsErr = i.sms.Close(ctx) })
	wg.Go(func() { watchErr = waitFor(ctx, i.watchDone) })
	wg.Go(func() { servicesErr = waitFor(ctx, i.servicesDone) })
	wg.Go(func() { purgeErr = waitFor(ctx, i.purgeDone) })
	workErrs := make([]error, len(i.pluginWork))
	for n, work := range i.pluginWork {
		wg.Go(func() { workErrs[n] = named("background work of "+work.plugin, waitFor(ctx, work.done)) })
	}
	wg.Wait()
	return errors.Join(named("mail queue", mailErr), named("sms queue", smsErr), named("secret watch", watchErr),
		named("service key watch", servicesErr), named("purge", purgeErr), errors.Join(workErrs...))
}

// Ready reports whether the instance can serve requests: whether the
// database answers, and the key-value storage when Boot was given one. It
// returns nil when both answer, and ErrInstanceClosed once Close has been
// called, also while Close is still waiting for the queues.
//
// It reads through the interfaces Boot was given, so it works with any
// adapter. It reads:
//
//   - from the database, the user with an id no user has
//   - from the key-value storage, a key that nothing writes
//
// A read that finds nothing is an answer. A read also fails on a missing
// table or a refused permission, which a ping would miss. Both reads run
// at the same time, and each error is named, such as "database: context
// deadline exceeded".
//
// ctx bounds the reads: give it a deadline shorter than the probe's. Ready
// logs nothing and records no metric, since a probe calls it often. It
// doesn't check the mail and SMS senders, the OAuth providers, or the
// secret source: requests can still be served while they are down.
func (i *Instance) Ready(ctx context.Context) error {
	if i.closed.Load() {
		return ErrInstanceClosed
	}
	var dbErr, kvErr error
	var wg sync.WaitGroup
	wg.Go(func() { dbErr = i.databaseAnswers(ctx) })
	if i.kv != nil {
		wg.Go(func() { kvErr = i.keyValueStorageAnswers(ctx) })
	}
	wg.Wait()
	return errors.Join(named("database", dbErr), named("key-value storage", kvErr))
}

// databaseAnswers reads the user with readyUserID. Not finding it is the
// answer Ready expects.
func (i *Instance) databaseAnswers(ctx context.Context) error {
	_, err := i.db.FindOne(ctx, &models.User{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.UserID, Operator: clause.OpEqual, Value: readyUserID},
	}})
	if err == nil || errs.IsNotFound(err) {
		return nil
	}
	return err
}

// keyValueStorageAnswers reads readyKey. A storage may answer a missing key
// with errs.CategoryKeyNotFound or with an empty value, and both are the
// answer Ready expects.
func (i *Instance) keyValueStorageAnswers(ctx context.Context) error {
	_, err := i.kv.Get(ctx, readyKey)
	if err == nil || errs.IsCategory(err, errs.CategoryKeyNotFound) {
		return nil
	}
	return err
}

// waitFor waits until done is closed, or until ctx is done. A nil done means
// nothing was started. done has priority: once it is closed, waitFor returns
// nil even if ctx is done too.
func waitFor(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	default:
	}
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
