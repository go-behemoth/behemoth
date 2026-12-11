package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/messaging"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the Instance Boot returns: what Close stops and waits for, what
// Boot's context does not stop, and how a Boot that fails stops what it
// started.

// waitLimit bounds a wait for something that happens at once when the code
// under test is right. Only a failing test reaches it.
const waitLimit = 5 * time.Second

// closeRuns is how many times a test repeats a Close whose context has
// already ended. Whether such a Close names a part can depend on which
// goroutine runs first, so one run could pass by chance.
const closeRuns = 100

var (
	testSecret = strings.Repeat("ab", 32)
	testMail   = core.MailMessage{Kind: core.MailEmailVerification, To: "ada@example.com", URL: "https://app.example.com/verify?token=t"}
	testSMS    = core.SMSMessage{Kind: core.SMSPhoneVerification, To: "+14155550123", Code: "123456"}
)

// boot boots core and plugins with cfg, over a new SQLite database, and
// closes the instance when the test ends. cfg gets a static secret when it
// has no source, and testutils.Quiet() when it has no Telemetry.
func boot(t *testing.T, ctx context.Context, cfg engine.BootConfig, plugins ...core.Plugin) (*engine.Instance, error) {
	t.Helper()
	prepared, err := engine.Prepare(plugins, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "instance.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	testutils.MigrateApp(t, db, prepared)
	if cfg.Crypto.Secrets == nil {
		cfg.Crypto.Secrets = crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1}
	}
	if cfg.Telemetry == nil {
		cfg.Telemetry = testutils.Quiet()
	}

	inst, err := engine.Boot(ctx, prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), cfg)
	if err != nil {
		return nil, err
	}
	// Before the database closes, and on a context of its own: the test's
	// is done by the time cleanups run.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
		defer cancel()
		_ = inst.Close(ctx)
	})
	return inst, nil
}

// withinLimit returns a context that ends after waitLimit, for a Close that
// returns nil at once when the code under test is right. A Close that
// would hang returns an error instead.
func withinLimit(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	t.Cleanup(cancel)
	return ctx
}

// hold keeps code waiting until the test releases it.
type hold struct {
	released chan struct{}
	once     sync.Once
}

func newHold() *hold { return &hold{released: make(chan struct{})} }

// release lets every waiting call through, and those to come. Calling it
// again does nothing.
func (h *hold) release() { h.once.Do(func() { close(h.released) }) }

// heldSenders sends the mail and the SMS of a test. Each send waits until
// the test releases the senders, and is then recorded.
type heldSenders struct {
	*hold

	mu   sync.Mutex
	mail int
	sms  int
}

func newHeldSenders() *heldSenders {
	return &heldSenders{hold: newHold()}
}

// configure makes h cfg's mail and SMS senders.
func (h *heldSenders) configure(cfg *engine.BootConfig) {
	cfg.Mail.Sender = core.MailSenderFunc(func(ctx context.Context, _ core.MailMessage) error {
		return h.send(ctx, &h.mail)
	})
	cfg.SMS.Sender = core.SMSSenderFunc(func(ctx context.Context, _ core.SMSMessage) error {
		return h.send(ctx, &h.sms)
	})
}

func (h *heldSenders) send(ctx context.Context, count *int) error {
	select {
	case <-h.released:
	case <-ctx.Done():
		return ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	*count++
	return nil
}

// sent returns how many mail messages and text messages were sent.
func (h *heldSenders) sent() (mail, sms int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mail, h.sms
}

// watchProbe is a WatchableSecretSource whose Watch hands the test the
// context it was given, closes started when it begins and returned when it
// ends, and waits for its context in between. When hold is set, Watch then
// also waits until the test releases it, like a watch in the middle of a
// slow load.
type watchProbe struct {
	crypto.StaticSecretSource
	contexts          chan context.Context
	started, returned chan struct{}
	hold              *hold
}

func newWatchProbe() *watchProbe {
	return &watchProbe{
		StaticSecretSource: crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1},
		contexts:           make(chan context.Context, 1),
		started:            make(chan struct{}),
		returned:           make(chan struct{}),
	}
}

// Watch panics when it is called a second time: an instance runs one watch.
func (p *watchProbe) Watch(ctx context.Context, _ func(map[int]string, int)) error {
	p.contexts <- ctx
	close(p.started)
	defer close(p.returned)
	<-ctx.Done()
	if p.hold != nil {
		<-p.hold.released
	}
	return nil
}

// queuingPlugin queues a mail message and a text message in Init, and then
// fails, like a plugin whose Init goes wrong halfway. It keeps the
// AuthContext, so that the test can use it after Boot has failed. When
// cancelBoot is set, Init calls it before it fails, as if Boot's deadline
// had passed.
type queuingPlugin struct {
	auth       *core.AuthContext
	cancelBoot context.CancelFunc
}

func (*queuingPlugin) Meta() core.PluginMeta                 { return core.PluginMeta{Name: "queuing"} }
func (*queuingPlugin) Version() string                       { return "1.0.0" }
func (*queuingPlugin) Declare(*core.PluginInitContext) error { return nil }
func (*queuingPlugin) Register(core.HookRegistry) error      { return nil }

func (p *queuingPlugin) Init(ac *core.AuthContext) error {
	p.auth = ac
	if err := ac.Mailer.SendAsync(context.Background(), testMail); err != nil {
		return err
	}
	if err := ac.SMS.SendAsync(context.Background(), testSMS); err != nil {
		return err
	}
	if p.cancelBoot != nil {
		p.cancelBoot()
	}
	return errors.New("init failed after queuing")
}

// waitClosed waits until ch is closed. It fails the test with msg if ch is
// not closed within waitLimit.
func waitClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitLimit):
		t.Fatal(msg)
	}
}

// isClosed reports whether ch is closed, without waiting.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// partsNamed calls closeFn closeRuns times, and returns how many of the
// calls named each part in their error. The keys are the parts, such as
// "mail queue".
func partsNamed(closeFn func() error) map[string]int {
	named := map[string]int{}
	for range closeRuns {
		err := closeFn()
		if err == nil {
			continue
		}
		// Close's error has a line for each part, such as
		// "mail queue: context deadline exceeded".
		for line := range strings.SplitSeq(err.Error(), "\n") {
			part, _, _ := strings.Cut(line, ": ")
			named[part]++
		}
	}
	return named
}

// Close waits for the messages queued for a background send. A first Close
// whose deadline has passed names both queues. A second one, once the
// senders are free, returns nil with every message sent.
func TestCloseWaitsForTheQueuedMessages(t *testing.T) {
	senders := newHeldSenders()
	var cfg engine.BootConfig
	senders.configure(&cfg)
	inst, err := boot(t, t.Context(), cfg)
	require.NoError(t, err)
	// Runs before the instance's Close: when the test fails while the
	// senders are held, that Close does not wait for them.
	t.Cleanup(senders.release)

	require.NoError(t, inst.Auth.Mailer.SendAsync(t.Context(), testMail))
	require.NoError(t, inst.Auth.SMS.SendAsync(t.Context(), testSMS))

	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	err = inst.Close(expired)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "mail queue: ")
	assert.ErrorContains(t, err, "sms queue: ")

	senders.release()
	require.NoError(t, inst.Close(withinLimit(t)), "a second Close waits for what the first left running")
	mail, sms := senders.sent()
	assert.Equal(t, 1, mail)
	assert.Equal(t, 1, sms)
}

// Close stops the background work, not the services: SendAsync is refused
// after it, and Send still calls the sender.
func TestSendAsyncAfterCloseIsRefused(t *testing.T) {
	senders := newHeldSenders()
	senders.release()
	var cfg engine.BootConfig
	senders.configure(&cfg)
	inst, err := boot(t, t.Context(), cfg)
	require.NoError(t, err)
	require.NoError(t, inst.Close(withinLimit(t)))

	assert.ErrorIs(t, inst.Auth.Mailer.SendAsync(t.Context(), testMail), messaging.ErrMailerClosed)
	assert.ErrorIs(t, inst.Auth.SMS.SendAsync(t.Context(), testSMS), messaging.ErrSMSClosed)
	assert.NoError(t, inst.Auth.Mailer.Send(t.Context(), testMail), "Send does not use the queue")
	assert.NoError(t, inst.Auth.SMS.Send(t.Context(), testSMS))
}

// Close cancels the secret watch and waits for it to return. A first Close
// whose deadline passes before the watch returns names it, and not the
// queues, which had nothing to send. A second one returns nil once the watch
// has returned.
func TestCloseWaitsForTheSecretWatch(t *testing.T) {
	src := newWatchProbe()
	src.hold = newHold()
	inst, err := boot(t, t.Context(), engine.BootConfig{Crypto: crypto.Config{Secrets: src}})
	require.NoError(t, err)
	// Runs before the instance's Close: when the test fails while the watch
	// is held, that Close does not wait for it.
	t.Cleanup(src.hold.release)
	waitClosed(t, src.started, "Boot did not start the secret watch")

	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	err = inst.Close(expired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "secret watch: ")
	assert.NotContains(t, err.Error(), "queue")

	src.hold.release()
	require.NoError(t, inst.Close(withinLimit(t)), "a second Close waits for the watch to return")
	assert.True(t, isClosed(src.returned), "the watch has returned when Close does")
}

// Right after Boot, a Close whose context has already ended names nothing:
// no message was queued, and the static secret that boot gives has nothing
// to watch.
func TestCloseRightAfterBootNamesNothing(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()

	named := partsNamed(func() error {
		inst, err := boot(t, t.Context(), engine.BootConfig{})
		require.NoError(t, err)
		return inst.Close(expired)
	})
	assert.Empty(t, named, "Close named these parts, in this many of %d runs", closeRuns)
}

// Once a Close has waited for everything Boot started, a later Close whose
// context has already ended names nothing: the queues are empty and the
// watch has returned. The source can be watched, so that a watch runs.
func TestCloseAfterEverythingStoppedNamesNothing(t *testing.T) {
	senders := newHeldSenders()
	senders.release()
	src := newWatchProbe()
	cfg := engine.BootConfig{Crypto: crypto.Config{Secrets: src}}
	senders.configure(&cfg)
	inst, err := boot(t, t.Context(), cfg)
	require.NoError(t, err)
	waitClosed(t, src.started, "Boot did not start the secret watch")
	require.NoError(t, inst.Auth.Mailer.SendAsync(t.Context(), testMail))
	require.NoError(t, inst.Auth.SMS.SendAsync(t.Context(), testSMS))
	require.NoError(t, inst.Close(withinLimit(t)))
	require.True(t, isClosed(src.returned), "the watch has returned when Close does")

	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	named := partsNamed(func() error { return inst.Close(expired) })
	assert.Empty(t, named, "Close named these parts, in this many of %d calls", closeRuns)
}

// Boot says in its summary line whether it follows the secret source. A
// source that can be watched is followed. TestEmailPasswordLogging checks
// the line for a static secret, which is not.
func TestBootSummarySaysTheSecretIsWatched(t *testing.T) {
	tel, rec := telemetrytest.New()
	src := newWatchProbe()
	_, err := boot(t, t.Context(), engine.BootConfig{Crypto: crypto.Config{Secrets: src}, Telemetry: tel})
	require.NoError(t, err)
	waitClosed(t, src.started, "Boot did not start the secret watch")

	infos := rec.Logger.At(slog.LevelInfo)
	i := slices.IndexFunc(infos, func(e telemetrytest.LogEntry) bool { return e.Message == "behemoth booted" })
	require.GreaterOrEqual(t, i, 0, "Boot wrote no summary line")
	assert.Equal(t, true, infos[i].Fields["secret_watch"])
}

type ctxKey struct{}

// The work Boot starts runs on a context of its own. It keeps the values of
// Boot's context and goes on when Boot's context is cancelled, until Close.
func TestCancellingBootsContextStopsNothing(t *testing.T) {
	src := newWatchProbe()
	bootCtx, cancelBoot := context.WithCancel(context.WithValue(t.Context(), ctxKey{}, "boot"))
	defer cancelBoot()
	inst, err := boot(t, bootCtx, engine.BootConfig{Crypto: crypto.Config{Secrets: src}})
	require.NoError(t, err)

	var watchCtx context.Context
	select {
	case watchCtx = <-src.contexts:
	case <-time.After(waitLimit):
		t.Fatal("Boot did not start the secret watch")
	}
	assert.Equal(t, "boot", watchCtx.Value(ctxKey{}), "the watch keeps the values of Boot's context")

	// A context derived from Boot's would be done as soon as cancelBoot
	// returns, so the checks need no wait.
	cancelBoot()
	assert.NoError(t, watchCtx.Err(), "the watch goes on when Boot's context is cancelled")
	assert.False(t, isClosed(src.returned), "the watch runs until Close")

	require.NoError(t, inst.Close(withinLimit(t)))
	assert.ErrorIs(t, watchCtx.Err(), context.Canceled, "Close stops the watch")
}

// A Boot that fails after the queues exist starts no watch, because the
// watch starts last. Closing the queues on the way out adds nothing to the
// error when nothing was queued.
func TestFailedBootStartsNoWatch(t *testing.T) {
	src := newWatchProbe()
	_, err := boot(t, t.Context(), engine.BootConfig{
		Crypto: crypto.Config{Secrets: src},
		// Checked after the queues are built.
		Session: core.SessionConfig{ExpiresIn: -time.Hour},
	})
	require.ErrorContains(t, err, "SessionConfig.ExpiresIn")
	assert.NotContains(t, err.Error(), "queue", "closing the empty queues adds no error")
	assert.False(t, isClosed(src.started), "a failed Boot starts no watch")
}

// A Boot that fails after a plugin queued messages closes the queues on the
// way out, as Close does: the messages were sent when Boot returns, and the
// queues take no more.
func TestFailedBootSendsWhatWasQueued(t *testing.T) {
	senders := newHeldSenders()
	senders.release()
	var cfg engine.BootConfig
	senders.configure(&cfg)
	plugin := &queuingPlugin{}
	_, err := boot(t, t.Context(), cfg, plugin)
	require.ErrorContains(t, err, "init failed after queuing")

	mail, sms := senders.sent()
	assert.Equal(t, 1, mail, "the failed Boot waited for the queued mail")
	assert.Equal(t, 1, sms, "the failed Boot waited for the queued text message")
	assert.ErrorIs(t, plugin.auth.Mailer.SendAsync(t.Context(), testMail), messaging.ErrMailerClosed)
	assert.ErrorIs(t, plugin.auth.SMS.SendAsync(t.Context(), testSMS), messaging.ErrSMSClosed)
}

// A Boot whose context ends before the queued messages were sent returns
// its error joined with the queues that did not finish.
func TestFailedBootNamesTheQueuesItCouldNotEmpty(t *testing.T) {
	senders := newHeldSenders()
	var cfg engine.BootConfig
	senders.configure(&cfg)
	// Ends the sends that Boot stopped waiting for.
	t.Cleanup(senders.release)
	bootCtx, cancelBoot := context.WithCancel(t.Context())
	defer cancelBoot()

	_, err := boot(t, bootCtx, cfg, &queuingPlugin{cancelBoot: cancelBoot})
	require.ErrorContains(t, err, "init failed after queuing")
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "mail queue: ")
	assert.ErrorContains(t, err, "sms queue: ")
}
