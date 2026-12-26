package webhooks

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/webhook"
)

// memoryOutbox is a behemoth.Database that holds the rows of webhook_outbox.
// fail, when set, runs before each statement with its context, and its error is
// the statement's. The contract tests in tests/store run the sender on real
// databases.
type memoryOutbox struct {
	behemoth.Database
	mu   sync.Mutex
	rows map[string]outboxRow
	fail func(ctx context.Context, statement string) error
}

func (db *memoryOutbox) statement(ctx context.Context, name string, run func() error) error {
	if db.fail != nil {
		if err := db.fail(ctx, name); err != nil {
			return err
		}
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return run()
}

func matching(row outboxRow, expr clause.Expression) bool {
	m, _ := row.ToMap()
	for _, c := range expr.Conditions {
		at, isTime := m[c.Field].(time.Time)
		switch {
		case c.Operator == clause.OpEqual && m[c.Field] == c.Value:
		case c.Operator == clause.OpLessEq && isTime && !at.After(c.Value.(time.Time)):
		case c.Operator == clause.OpLessThan && isTime && at.Before(c.Value.(time.Time)):
		default:
			return false
		}
	}
	return true
}

func (db *memoryOutbox) FindMany(ctx context.Context, _ behemoth.Model, expr clause.Expression, o *behemoth.QueryOptions) (found []behemoth.Model, err error) {
	err = db.statement(ctx, "find", func() error {
		var rows []outboxRow
		for _, row := range db.rows {
			if matching(row, expr) {
				rows = append(rows, row)
			}
		}
		slices.SortFunc(rows, func(a, b outboxRow) int {
			if o.OrderBy.Field == colCreatedAt {
				return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
			}
			return cmp.Or(a.NextAttemptAt.Compare(*b.NextAttemptAt), cmp.Compare(a.ID, b.ID))
		})
		for _, row := range rows[:min(len(rows), o.Limit)] {
			found = append(found, &row)
		}
		return nil
	})
	return found, err
}

func (db *memoryOutbox) UpdateOne(ctx context.Context, _ behemoth.Model, expr clause.Expression, changes behemoth.M) error {
	return db.statement(ctx, "update", func() error {
		for id, row := range db.rows {
			if matching(row, expr) {
				m, _ := row.ToMap()
				maps.Copy(m, changes)
				_ = row.FromMap(m)
				db.rows[id] = row
				return nil
			}
		}
		return errs.NewNotFound("test", "webhook_outbox", nil)
	})
}

func (db *memoryOutbox) Delete(ctx context.Context, m behemoth.Model) error {
	return db.statement(ctx, "delete", func() error {
		id := m.PrimaryKeyField().(string)
		if _, ok := db.rows[id]; !ok {
			return errs.NewNotFound("test", "webhook_outbox", nil)
		}
		delete(db.rows, id)
		return nil
	})
}

func (db *memoryOutbox) Create(ctx context.Context, m behemoth.Model) error {
	return db.statement(ctx, "create", func() error {
		row := *m.(*outboxRow)
		db.rows[row.ID] = row
		return nil
	})
}

// add stores a row that is due after wait, and returns its id.
func (db *memoryOutbox) add(target string, wait time.Duration, change ...func(*outboxRow)) string {
	now := time.Now().UTC()
	due := now.Add(wait)
	row := outboxRow{ID: webhook.NewID(), Target: target, Point: "data.user.created", Body: `{"type":"data.user.created"}`,
		NextAttemptAt: &due, CreatedAt: now}
	for _, fn := range change {
		fn(&row)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	db.rows[row.ID] = row
	return row.ID
}

func (db *memoryOutbox) row(id string) (outboxRow, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	row, ok := db.rows[id]
	return row, ok
}

func (db *memoryOutbox) len() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return len(db.rows)
}

// attempt is one request that a target got.
type attempt struct {
	after  time.Duration // since the start of the test
	host   string
	id     string
	header http.Header
	body   string
}

// targets is the transport of every test target. answer returns the status of
// the n-th request to the host, counted from 1.
type targets struct {
	start  time.Time
	answer func(ctx context.Context, host string, n int) (int, error)
	mu     sync.Mutex
	got    []attempt
}

func (r *targets) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.got = append(r.got, attempt{time.Since(r.start), req.URL.Host, req.Header.Get(webhook.HeaderID), req.Header.Clone(), string(body)})
	n := 0
	for _, a := range r.got {
		if a.host == req.URL.Host {
			n++
		}
	}
	r.mu.Unlock()
	status, err := r.answer(req.Context(), req.URL.Host, n)
	if err != nil {
		return nil, err
	}
	answer := io.Reader(strings.NewReader("ok"))
	if req.URL.Host == "broken" { // the connection breaks after the status
		answer = iotest.ErrReader(io.ErrUnexpectedEOF)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(answer), Request: req}, nil
}

func (r *targets) attempts() []attempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// always answers every request with status.
func always(status int) func(context.Context, string, int) (int, error) {
	return func(context.Context, string, int) (int, error) { return status, nil }
}

// hang doesn't answer before the request ends.
func hang(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// secretSource is a crypto.SecretSource that calls itself.
type secretSource func() (map[int]string, int, error)

func (s secretSource) Load(context.Context) (map[int]string, int, error) { return s() }

func signingSecret(b byte) string {
	return webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func fixedSecret() (map[int]string, int, error) {
	return map[int]string{1: signingSecret(1)}, 1, nil
}

// sending is a plugin whose background work runs in a synctest bubble.
type sending struct {
	*Plugin
	db   *memoryOutbox
	to   *targets
	rec  *telemetrytest.Recorder
	stop context.CancelFunc
	done chan struct{} // closed once RunBackground has returned
}

// newSending returns a plugin with a target for each name, which posts to
// that host. Its work starts with begin.
func newSending(t *testing.T, answer func(ctx context.Context, host string, n int) (int, error), secret secretSource, names ...string) *sending {
	t.Helper()
	opts := Options{Events: map[string]EventTarget{}}
	for _, name := range names {
		opts.Events[name] = EventTarget{URL: "https://" + name + "/hook", Secret: secret, Points: []core.HookPoint{"data.user.created"}}
	}
	s := &sending{Plugin: New(opts), db: &memoryOutbox{rows: map[string]outboxRow{}}, to: &targets{start: time.Now(), answer: answer}, done: make(chan struct{})}
	tel, rec := telemetrytest.New()
	s.rec = rec
	require.NoError(t, s.Init(&core.AuthContext{Telemetry: tel, Store: store.New(s.db, store.WithTelemetry(tel)),
		HTTPClient: outbound.NewClient(outbound.Options{Transport: s.to}, tel)}))
	return s
}

func (s *sending) begin(t *testing.T) { s.run(t, s.RunBackground) }

// beginSending starts the one sender without the clean-up, for a test that counts
// statements or makes them fail. The first clean-up comes at a random moment, and its
// read would be one of them.
func (s *sending) beginSending(t *testing.T) {
	require.Len(t, s.senders, 1)
	s.run(t, s.senders[0].run)
}

func (s *sending) run(t *testing.T, work func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(t.Context())
	s.stop = cancel
	go func() {
		defer close(s.done)
		work(ctx)
	}()
	synctest.Wait()
}

// end stops the work and waits until it has returned.
func (s *sending) end() {
	s.stop()
	<-s.done
}

func (s *sending) warnings() []telemetrytest.LogEntry { return s.rec.Logger.Entries() }

// results returns the counted attempts of target: the delivered ones, those
// with another one to come, and the last ones of events that were given up.
func (s *sending) results(target string) [3]int64 {
	var n [3]int64
	for i, result := range []string{"delivered", "retry", "failed"} {
		n[i] = s.rec.Metrics.Count("behemoth.webhook.deliveries", behemoth.M{"target": target, "result": result})
	}
	return n
}

// Init reads the outbox when there is a target. It says to migrate when the
// table doesn't exist, and passes on any other failure.
func TestInitReadsTheOutbox(t *testing.T) {
	initialize := func(targets map[string]EventTarget, failure error) (reads int, err error) {
		db := &memoryOutbox{fail: func(context.Context, string) error {
			reads++
			return failure
		}}
		err = New(Options{Events: targets}).Init(&core.AuthContext{Store: store.New(db)})
		return reads, err
	}
	targets := map[string]EventTarget{"crm": {URL: "https://crm", Secret: secretSource(fixedSecret), Points: []core.HookPoint{"data.user.created"}}}
	undefined, broken := errs.NewUndefinedTable("test", OutboxTable, errors.New("no such table")), errors.New("connection refused")

	reads, err := initialize(targets, nil)
	assert.NoError(t, err)
	assert.Equal(t, 1, reads)
	_, err = initialize(targets, undefined)
	assert.ErrorContains(t, err, "the table webhook_outbox doesn't exist: generate and apply the migration")
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorIs(t, err, undefined)
	_, err = initialize(targets, broken)
	assert.ErrorIs(t, err, broken)
	assert.False(t, errs.IsCategory(err, errs.CategoryConfiguration))
	reads, err = initialize(nil, undefined)
	assert.NoError(t, err, "callouts don't use the table")
	assert.Zero(t, reads)
}

// A due event is posted as it was stored, signed at that moment, and its row
// is deleted. A row that isn't due, one that has ended, and one of a target
// that the options don't have stay.
func TestSenderDelivers(t *testing.T) {
	for _, status := range []int{200, 204} {
		synctest.Test(t, func(t *testing.T) {
			s := newSending(t, always(status), fixedSecret, "crm")
			time.Sleep(time.Hour) // the signature is of the attempt's time, and not of the row's
			body := `{"b": 1.0, "a":"é"}`
			due := s.db.add("crm", 0, func(r *outboxRow) { r.Body = body })
			later := s.db.add("crm", time.Minute)
			ended := s.db.add("crm", 0, func(r *outboxRow) { r.NextAttemptAt = nil })
			unknown := s.db.add("billing", 0)
			s.begin(t)

			got := s.to.attempts()
			require.Len(t, got, 1, "at once, and not at the first poll")
			assert.Equal(t, "crm", got[0].host)
			assert.Equal(t, due, got[0].id)
			assert.Equal(t, body, got[0].body)
			assert.NoError(t, webhook.Verify(got[0].header, []byte(body), time.Now(), signingSecret(1)))
			_, ok := s.db.row(due)
			assert.False(t, ok)

			time.Sleep(time.Minute + pollInterval)
			synctest.Wait()
			got = s.to.attempts()
			require.Len(t, got, 2)
			assert.Equal(t, later, got[1].id)
			s.end()
			assert.Equal(t, [3]int64{2, 0, 0}, s.results("crm"))
			for _, id := range []string{ended, unknown} {
				row, ok := s.db.row(id)
				assert.True(t, ok)
				assert.Zero(t, row.Attempts)
			}
			assert.Empty(t, s.warnings())
		})
	}

	synctest.Test(t, func(t *testing.T) { // an answer that breaks off after its status
		s := newSending(t, always(200), fixedSecret, "broken")
		s.db.add("broken", 0)
		s.begin(t)
		s.end()
		assert.Len(t, s.to.attempts(), 1)
		assert.Zero(t, s.db.len())
		assert.Empty(t, s.warnings())
	})
}

// An event that is never delivered is sent 10 times over about three days,
// under one id. Its row then stays until it is 7 days old.
func TestSenderGivesUpAfterTheSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(http.StatusFound), fixedSecret, "crm") // a redirect isn't followed
		id := s.db.add("crm", 0, func(r *outboxRow) { r.Body = `"body of the event"` })
		s.begin(t)
		time.Sleep(5 * 24 * time.Hour)
		synctest.Wait()

		got := s.to.attempts()
		waits := []time.Duration{5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 5 * time.Hour,
			10 * time.Hour, 14 * time.Hour, 20 * time.Hour, 24 * time.Hour}
		assert.Equal(t, waits, retryWaits[:], "the jitter could hide a wrong hour")
		require.Len(t, got, len(waits)+1)
		var extra time.Duration
		for i, wait := range waits {
			assert.Equal(t, id, got[i+1].id)
			waited := got[i+1].after - got[i].after
			assert.GreaterOrEqual(t, waited, wait, "before attempt %d", i+2)
			assert.LessOrEqual(t, waited, wait+wait/10+pollInterval, "before attempt %d", i+2)
			extra += waited - wait
		}
		assert.Greater(t, extra, time.Duration(len(waits))*pollInterval, "the waits have jitter, and not only the poll's delay")

		row, ok := s.db.row(id)
		require.True(t, ok, "it stays for an operator to look at")
		assert.Nil(t, row.NextAttemptAt)
		assert.Equal(t, 10, row.Attempts)

		assert.Equal(t, [3]int64{0, 9, 1}, s.results("crm"))
		warnings := s.warnings()
		require.Len(t, warnings, 10)
		for i, w := range warnings {
			if i < 9 {
				assert.Equal(t, slog.LevelWarn, w.Level)
				assert.Equal(t, "webhook event not delivered", w.Message)
			} else {
				assert.Equal(t, slog.LevelError, w.Level)
				assert.Equal(t, "webhook event given up after its last attempt", w.Message)
			}
			assert.NotContains(t, fmt.Sprint(w), "body of the event")
			assert.Equal(t, i+1, w.Fields["attempt"])
			assert.Equal(t, id, w.Fields["webhook_id"])
			assert.Equal(t, "crm", w.Fields["target"])
			assert.Equal(t, "data.user.created", w.Fields["point"])
			assert.Contains(t, w.Fields["error"], "answered 302")
			_, again := w.Fields["next_attempt_at"]
			assert.Equal(t, i < 9, again, "the last one has no next attempt")
		}

		time.Sleep(2*24*time.Hour - time.Second)
		synctest.Wait()
		assert.Equal(t, 1, s.db.len(), "not 7 days old")
		time.Sleep(cleanUpInterval + 2*time.Second)
		synctest.Wait()
		assert.Zero(t, s.db.len())
		s.end()
		assert.Len(t, s.to.attempts(), 10)
	})
}

// The clean-up runs without a target, and takes only rows older than 7 days.
func TestCleanUpRunsWithoutTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret)
		old := func(age time.Duration) func(*outboxRow) {
			return func(r *outboxRow) { r.CreatedAt = r.CreatedAt.Add(-age) }
		}
		s.db.add("gone", 0, old(7*24*time.Hour+time.Second))
		young := s.db.add("gone", 0, old(6*24*time.Hour))
		calls := 0
		s.db.fail = func(context.Context, string) error {
			switch calls++; calls {
			case 1:
				return errors.New("connection refused")
			case 2:
				panic("a driver's bug")
			}
			return nil
		}
		s.begin(t)
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		s.end()
		assert.Equal(t, 1, s.db.len())
		_, ok := s.db.row(young)
		assert.True(t, ok)
		warnings := s.warnings()
		require.Len(t, warnings, 2, "a delete that fails is tried again")
		assert.Equal(t, "connection refused", warnings[0].Fields["error"])
		assert.Contains(t, warnings[1].Fields["error"], "a driver's bug")
	})
}

// The first clean-up comes at another time in each process.
func TestCleanUpsAreSpread(t *testing.T) {
	firsts := map[time.Duration]bool{}
	for range 10 {
		synctest.Test(t, func(t *testing.T) {
			s, start := newSending(t, always(200), fixedSecret), time.Now()
			s.db.fail = func(context.Context, string) error {
				firsts[time.Since(start)] = true
				s.stop()
				return context.Canceled
			}
			s.begin(t)
			<-s.done
			assert.LessOrEqual(t, time.Since(start), cleanUpInterval)
			assert.Empty(t, s.warnings(), "a stop isn't a failure")
		})
	}
	assert.Greater(t, len(firsts), 1)
}

// A clean-up that is waiting between two deletes ends at once when the process
// stops, and logs no warning.
func TestCleanUpStopsInAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, deleted := newSending(t, always(200), fixedSecret), make(chan struct{})
		for range 2 {
			s.db.add("gone", 0, func(r *outboxRow) { r.CreatedAt = r.CreatedAt.Add(-8 * 24 * time.Hour) })
		}
		s.db.fail = func(_ context.Context, statement string) error {
			if statement == "delete" {
				time.Sleep(time.Minute)
				close(deleted) // panics when there is a second delete
			}
			return nil
		}
		s.begin(t)
		<-deleted
		time.Sleep(time.Second) // into the wait of a minute
		stopped := time.Now()
		s.stop()
		<-s.done
		assert.Zero(t, time.Since(stopped))
		assert.Equal(t, 1, s.db.len())
		assert.Empty(t, s.warnings())
	})
}

// A target that hangs holds back neither another target nor, while it has
// room, its own events. It gets 8 requests at once, and each one ends after
// 15 seconds.
func TestSlowTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, func(ctx context.Context, host string, n int) (int, error) {
			if host == "slow" || host == "mixed" && n == 1 {
				return hang(ctx)
			}
			return 200, nil
		}, fixedSecret, "slow", "fast", "mixed")
		for range 20 {
			s.db.add("slow", 0)
			s.db.add("fast", 0)
			s.db.add("mixed", 0)
		}
		s.begin(t)
		count := func(host string) (n int) {
			for _, a := range s.to.attempts() {
				if a.host == host {
					n++
				}
			}
			return n
		}
		assert.Equal(t, 20, count("fast"), "at once, and not 8 at each poll")
		assert.Equal(t, 20, count("mixed"))
		assert.Equal(t, 8, count("slow"))
		time.Sleep(15*time.Second - time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 8, count("slow"))
		time.Sleep(time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 16, count("slow"))
		s.end()
	})
}

// A stop starts no request, and gives those in progress 5 seconds. One that is
// cut short is due at once, under the same id and with the attempt counted.
func TestSenderStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, func(ctx context.Context, host string, _ int) (int, error) {
			if host == "slow" {
				time.Sleep(4 * time.Second)
				return 200, nil
			}
			return hang(ctx)
		}, fixedSecret, "slow", "hangs")
		s.db.add("slow", 0)
		cut := s.db.add("hangs", 0)
		last := s.db.add("hangs", 0, func(r *outboxRow) { r.Attempts = eventAttempts - 1 })
		s.begin(t)
		require.Len(t, s.to.attempts(), 3)
		for range maxSends { // the first 6 fill the room of the target, and the others wait for it
			s.db.add("hangs", 0)
		}
		s.senders[0].wake()
		synctest.Wait()
		require.Len(t, s.to.attempts(), 9)

		stopped := time.Now()
		s.end()
		assert.Equal(t, 5*time.Second, time.Since(stopped))
		assert.Len(t, s.to.attempts(), 9)
		assert.Equal(t, 10, s.db.len(), "the slow one was delivered")
		row, ok := s.db.row(cut)
		require.True(t, ok)
		assert.Equal(t, 1, row.Attempts)
		assert.Equal(t, time.Now().UTC(), *row.NextAttemptAt)
		row, ok = s.db.row(last)
		require.True(t, ok)
		assert.Nil(t, row.NextAttemptAt, "no attempt is left")
		for _, w := range s.warnings() {
			assert.Equal(t, "the process stopped before the receiver answered", w.Fields["error"])
		}
	})

	synctest.Test(t, func(t *testing.T) { // with nothing in progress
		s := newSending(t, always(200), fixedSecret, "crm")
		s.begin(t)
		stopped := time.Now()
		s.end()
		assert.Zero(t, time.Since(stopped))
		assert.Empty(t, s.warnings())
	})
}

// The row of a sender that died is due once its lease ends. After the last
// attempt nobody sends it again, since the receiver may have it.
func TestRowOfADeadSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		id := s.db.add("crm", 0)
		row, _ := s.db.row(id)
		ok, err := row.Claim(t.Context(), s.db, time.Now().UTC().Add(lease)) // and no word of it since
		require.NoError(t, err)
		require.True(t, ok)
		last := s.db.add("crm", lease, func(r *outboxRow) { r.Attempts = eventAttempts })
		s.begin(t)
		time.Sleep(lease + pollInterval)
		synctest.Wait()
		s.end()

		got := s.to.attempts()
		require.Len(t, got, 1)
		assert.Equal(t, id, got[0].id)
		assert.GreaterOrEqual(t, got[0].after, lease)
		ended, ok := s.db.row(last)
		require.True(t, ok)
		assert.Nil(t, ended.NextAttemptAt)
		warnings := s.warnings()
		require.Len(t, warnings, 1)
		assert.Equal(t, slog.LevelError, warnings[0].Level)
		assert.Equal(t, last, warnings[0].Fields["webhook_id"])
		assert.Equal(t, 10, warnings[0].Fields["attempt"], "the claim that ended the row was no attempt")
		assert.Equal(t, "a process stopped during the last attempt", warnings[0].Fields["error"])
		assert.Equal(t, [3]int64{1, 0, 1}, s.results("crm"))
	})
}

// The end of an event is reported once: by the sender that stored it, and not
// by one that couldn't, or whose row went to another sender after its lease.
func TestEndOfAnEventIsReportedOnce(t *testing.T) {
	last := func(r *outboxRow) { r.Attempts = eventAttempts - 1 }
	synctest.Test(t, func(t *testing.T) { // the write fails
		s := newSending(t, always(500), fixedSecret, "crm")
		updates := 0
		s.db.fail = func(_ context.Context, name string) error {
			if name == "update" {
				if updates++; updates == 2 { // the first one is the claim
					return errors.New("connection refused")
				}
			}
			return nil
		}
		s.db.add("crm", 0, last)
		s.begin(t)
		require.Len(t, s.warnings(), 2, "the failed attempt, and the failed write")
		assert.NotContains(t, s.warnings()[0].Fields, "next_attempt_at")
		assert.Empty(t, s.rec.Logger.At(slog.LevelError))
		time.Sleep(lease + pollInterval)
		synctest.Wait()
		s.end()
		assert.Len(t, s.rec.Logger.At(slog.LevelError), 1)
		assert.Equal(t, [3]int64{0, 1, 1}, s.results("crm"))
		assert.Len(t, s.to.attempts(), 1)
	})

	for _, change := range []func(*outboxRow){func(*outboxRow) {}, last} {
		synctest.Test(t, func(t *testing.T) { // another sender has the row
			var s *sending
			var id string
			s = newSending(t, func(context.Context, string, int) (int, error) {
				row, _ := s.db.row(id)
				ok, err := row.Claim(context.Background(), s.db, time.Now().UTC().Add(lease))
				assert.NoError(t, err)
				assert.True(t, ok)
				return 500, nil
			}, fixedSecret, "crm")
			id = s.db.add("crm", 0, change)
			s.begin(t)
			s.end()
			require.Len(t, s.warnings(), 1)
			assert.Equal(t, slog.LevelWarn, s.warnings()[0].Level)
			assert.NotContains(t, s.warnings()[0].Fields, "next_attempt_at", "the other sender sets it")
			assert.Equal(t, [3]int64{0, 1, 0}, s.results("crm"))
		})
	}
}

// spanTree returns the names of the recorded spans, each child in the brackets
// of its parent. It fails the test for a span that didn't end exactly once.
func (s *sending) spanTree(t *testing.T) string {
	t.Helper()
	spans := s.rec.Tracer.Spans()
	var under func(parent *telemetrytest.Span) string
	under = func(parent *telemetrytest.Span) string {
		var names []string
		for _, span := range spans {
			if span.Parent == parent {
				name := strings.TrimPrefix(span.Name, "behemoth.")
				if children := under(span); children != "" {
					name += "(" + children + ")"
				}
				names = append(names, name)
			}
		}
		return strings.Join(names, " ")
	}
	for _, span := range spans {
		assert.Equal(t, 1, span.Ended(), span.Name)
	}
	return under(nil)
}

// An attempt is one trace, with its claim, its request, and the write of its
// result. A failed attempt fails the span.
func TestDeliveryIsOneTrace(t *testing.T) {
	const (
		complete = "webhook.deliver(store.update_one outbound.request store.delete)"
		failed   = "webhook.deliver(store.update_one outbound.request store.update_one)"
		claim    = "webhook.deliver(store.update_one)"
	)
	attempts := func(n int) func(*outboxRow) { return func(r *outboxRow) { r.Attempts = n } }
	refused := errors.New("connection refused")
	for name, tc := range map[string]struct {
		status  int
		change  func(*outboxRow)
		fail    map[int]error // the errors of the statements after the first read, from 1
		tree    string
		attempt any
		result  any
		err     string
	}{
		"delivered":              {status: 200, tree: complete, attempt: 1, result: "delivered"},
		"failed":                 {status: 500, tree: failed, attempt: 1, result: "retry", err: "the receiver answered 500, not a 2xx status"},
		"the last attempt":       {status: 500, change: attempts(9), tree: failed, attempt: 10, result: "failed", err: "the receiver answered 500, not a 2xx status"},
		"of a dead sender":       {status: 200, change: attempts(10), tree: "webhook.deliver(store.update_one store.update_one)", attempt: 10, result: "failed", err: "a process stopped during the last attempt"},
		"another sender has it":  {status: 200, fail: map[int]error{1: errs.NewNotFound("test", OutboxTable, nil)}, tree: claim, result: "skipped"},
		"the claim fails":        {status: 200, fail: map[int]error{1: refused}, tree: claim, err: "connection refused"},
		"the result isn't kept":  {status: 200, fail: map[int]error{2: refused}, tree: complete, attempt: 1, result: "delivered", err: "connection refused"},
		"the retry isn't stored": {status: 500, fail: map[int]error{2: refused}, tree: failed, attempt: 1, result: "retry", err: "the receiver answered 500, not a 2xx status\nconnection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t, always(tc.status), fixedSecret, "crm")
				change := tc.change
				if change == nil {
					change = attempts(0)
				}
				id := s.db.add("crm", 0, change)
				statements := 0
				s.db.fail = func(_ context.Context, statement string) error {
					if statement == "find" {
						return nil
					}
					statements++
					return tc.fail[statements]
				}
				s.begin(t)
				s.end()

				assert.Equal(t, "store.find_many "+tc.tree, s.spanTree(t), "the first span is the read of Init")
				span := s.rec.Tracer.Named("behemoth.webhook.deliver")[0]
				want := behemoth.M{"target": "crm", "point": "data.user.created", "webhook_id": id}
				if tc.attempt != nil {
					want["attempt"] = tc.attempt
				}
				if tc.result != nil {
					want["result"] = tc.result
				}
				if tc.err != "" {
					want["error_code"] = errs.CodeUnknown
				}
				assert.Equal(t, want, span.Attrs())
				if tc.err == "" {
					assert.NoError(t, span.Err())
				} else {
					assert.EqualError(t, span.Err(), tc.err)
				}
			})
		})
	}
}

// A claim that panics, such as in a driver, ends its span as failed. The event
// is sent at the next poll.
func TestClaimThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, panicked := newSending(t, always(200), fixedSecret, "crm"), false
		s.db.add("crm", 0)
		s.db.fail = func(_ context.Context, statement string) error {
			if statement == "update" && !panicked {
				panicked = true
				panic("a driver's bug")
			}
			return nil
		}
		s.begin(t)
		time.Sleep(pollInterval)
		synctest.Wait()
		s.end()
		spans := s.rec.Tracer.Named("behemoth.webhook.deliver")
		require.Len(t, spans, 2)
		assert.Equal(t, 1, spans[0].Ended())
		assert.ErrorContains(t, spans[0].Err(), "a driver's bug")
		assert.NoError(t, spans[1].Err())
		assert.Zero(t, s.db.len())
	})
}

// The polls and the clean-up make no trace, whether or not they find a row and
// also when they fail. Their duration is still measured.
func TestPollsAreNotTraced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm", "billing")
		for range 3 {
			s.db.add("gone", 0, func(r *outboxRow) { r.CreatedAt = r.CreatedAt.Add(-8 * 24 * time.Hour) })
		}
		var polls atomic.Int64 // the loops run side by side
		s.db.fail = func(_ context.Context, statement string) error {
			if statement == "find" && polls.Add(1)%2 == 0 {
				return errors.New("connection refused")
			}
			return nil
		}
		before := len(s.rec.Tracer.Spans()) // the read of Init
		s.begin(t)
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		s.end()
		assert.Zero(t, s.db.len(), "the clean-up ran")
		assert.Greater(t, polls.Load(), int64(2*3*600))
		assert.Len(t, s.rec.Tracer.Spans(), before)
		measured := func(op string) int {
			return len(s.rec.Metrics.Observations("behemoth.store.duration", behemoth.M{"op": op, "entity": OutboxTable}))
		}
		assert.EqualValues(t, int64(before)+polls.Load(), measured("find_many"))
		assert.Equal(t, 3, measured("delete"))
	})
}

// Each attempt is signed with the secret as it is then. A source that fails or
// panics fails the attempt.
func TestSenderFollowsTheSecret(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := newSending(t, always(500), func() (map[int]string, int, error) {
			switch age := time.Since(start); {
			case age == 0:
				return fixedSecret()
			case age < time.Minute:
				return map[int]string{2: signingSecret(2)}, 2, nil
			case age < 10*time.Minute:
				panic("a source's bug")
			}
			return nil, 0, errors.New("no such file")
		}, "crm")
		id := s.db.add("crm", 0)
		s.begin(t)
		time.Sleep(2 * pollInterval)
		synctest.Wait()
		got := s.to.attempts()
		require.Len(t, got, 2)
		for i, secret := range []string{signingSecret(1), signingSecret(2)} {
			at := s.to.start.Add(got[i].after)
			assert.NoError(t, webhook.Verify(got[i].header, []byte(got[i].body), at, secret), "attempt %d", i+1)
		}

		time.Sleep(45 * time.Minute)
		s.end()
		assert.Len(t, s.to.attempts(), 2)
		row, _ := s.db.row(id)
		assert.Equal(t, 4, row.Attempts)
		warnings := s.warnings()
		require.Len(t, warnings, 4)
		assert.Contains(t, warnings[2].Fields["error"], "a source's bug")
		assert.Contains(t, warnings[3].Fields["error"], "no such file")
	})
}

// A wake-up makes the sender look at once. Several of them count as one.
func TestSenderWakesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		s.beginSending(t)
		time.Sleep(time.Second)
		s.db.add("crm", 0)
		synctest.Wait()
		assert.Empty(t, s.to.attempts())
		for range 3 {
			s.senders[0].wake()
		}
		synctest.Wait()
		got := s.to.attempts()
		require.Len(t, got, 1)
		assert.Equal(t, time.Second, got[0].after)

		s.db.add("crm", 0)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Len(t, s.to.attempts(), 2, "and the polls go on")
		s.end()
	})

	synctest.Test(t, func(t *testing.T) { // while the sender is busy
		s := newSending(t, always(200), fixedSecret, "crm")
		reads := 0
		s.db.fail = func(_ context.Context, name string) error {
			switch name {
			case "find":
				reads++
			case "update":
				time.Sleep(time.Second)
			}
			return nil
		}
		s.db.add("crm", 0)
		s.beginSending(t)
		s.db.add("crm", 0)
		s.senders[0].wake()
		time.Sleep(3 * time.Second)
		s.end()
		assert.Len(t, s.to.attempts(), 2)
		assert.Equal(t, 2, reads, "a read that found fewer rows than it could take isn't repeated")
	})
}

// A database that fails or panics stops nothing: the sender logs it and goes
// on at the next poll, however often it happens. An event whose result
// couldn't be stored is sent again once the lease ends.
func TestSenderOutlivesTheDatabase(t *testing.T) {
	for _, statement := range []string{"find", "update"} {
		synctest.Test(t, func(t *testing.T) {
			s := newSending(t, always(200), fixedSecret, "crm")
			const failures = 2 * maxSends // more than there is room for
			calls := 0
			s.db.fail = func(_ context.Context, name string) error {
				if name != statement {
					return nil
				}
				switch calls++; {
				case calls > failures:
					return nil
				case calls%2 == 0:
					panic("a driver's bug")
				}
				return errors.New("connection refused")
			}
			s.db.add("crm", 0)
			s.beginSending(t)
			time.Sleep((failures + 1) * pollInterval)
			synctest.Wait()
			s.end()
			assert.Len(t, s.to.attempts(), 1)
			assert.Zero(t, s.db.len())
			warnings := s.warnings()
			require.Len(t, warnings, failures)
			for _, w := range warnings {
				assert.Equal(t, "webhook events couldn't be read or claimed; trying again at the next poll", w.Message)
				assert.Equal(t, "crm", w.Fields["target"])
			}
		})
	}

	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		failed := false
		s.db.fail = func(_ context.Context, name string) error {
			if name == "delete" && !failed {
				failed = true
				return errors.New("connection refused")
			}
			return nil
		}
		id := s.db.add("crm", 0)
		s.beginSending(t)
		time.Sleep(lease + pollInterval)
		synctest.Wait()
		s.end()
		got := s.to.attempts()
		require.Len(t, got, 2)
		assert.Equal(t, got[0].id, got[1].id)
		assert.GreaterOrEqual(t, got[1].after, lease)
		assert.Zero(t, s.db.len())
		warnings := s.warnings()
		require.Len(t, warnings, 1)
		assert.Equal(t, id, warnings[0].Fields["webhook_id"])
	})
}

// blocked returns a memoryOutbox.fail whose n-th statement with the given name
// waits for its context, and for limit at most.
func blocked(statement string, n int, limit time.Duration) func(context.Context, string) error {
	calls := 0
	return func(ctx context.Context, name string) error {
		if name != statement {
			return nil
		}
		if calls++; calls != n {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(limit):
			return nil
		}
	}
}

// A statement that doesn't end is given up after 10 seconds, and the sender
// goes on. The three parts of an attempt fit in its lease.
func TestSenderStatementsHaveALimit(t *testing.T) {
	for _, statement := range []string{"find", "update"} {
		synctest.Test(t, func(t *testing.T) {
			s := newSending(t, always(200), fixedSecret, "crm")
			s.db.fail = blocked(statement, 1, time.Hour)
			s.db.add("crm", 0)
			s.begin(t)
			time.Sleep(15 * time.Second)
			synctest.Wait()
			s.end()
			got := s.to.attempts()
			require.Len(t, got, 1, statement)
			assert.Equal(t, 15*time.Second, got[0].after, "10 seconds, and the wait for the next poll")
			require.Len(t, s.warnings(), 1)
			assert.Equal(t, context.DeadlineExceeded.Error(), s.warnings()[0].Fields["error"])
		})
	}
	assert.Greater(t, lease, 2*statementTimeout+sendTimeout)
}

// A stop interrupts a read, and not a claim: the database may have made it
// already. The event of that claim is sent, and no other one.
func TestSenderStopsDuringAStatement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		s.db.fail = blocked("find", 1, time.Hour)
		s.begin(t)
		stopped := time.Now()
		s.end()
		assert.Zero(t, time.Since(stopped))
		assert.Empty(t, s.warnings(), "a stop isn't a failure")
	})

	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		s.db.fail = blocked("update", 1, time.Second)
		for range maxSends {
			s.db.add("crm", 0)
		}
		s.begin(t)
		stopped := time.Now()
		s.end()
		assert.Equal(t, time.Second, time.Since(stopped))
		assert.Len(t, s.to.attempts(), 1)
		assert.Equal(t, maxSends-1, s.db.len())
		assert.Empty(t, s.warnings())
	})

	synctest.Test(t, func(t *testing.T) { // the answer comes as the request is cut short
		s := newSending(t, func(context.Context, string, int) (int, error) {
			time.Sleep(stopGrace + time.Second)
			return 200, nil
		}, fixedSecret, "crm")
		s.db.add("crm", 0)
		s.begin(t)
		s.end()
		assert.Zero(t, s.db.len(), "the target has the event")
		assert.Empty(t, s.warnings())
	})
}

// Rows that the sender can't claim don't keep it busy until the next poll.
func TestSenderRestsWithoutAClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t, always(200), fixedSecret, "crm")
		reads := 0
		s.db.fail = func(_ context.Context, name string) error {
			switch name {
			case "find":
				reads++
			case "update":
				return errs.NewNotFound("test", "webhook_outbox", nil)
			}
			return nil
		}
		for range 2 * maxSends {
			s.db.add("crm", 0)
		}
		s.beginSending(t)
		time.Sleep(3*pollInterval + time.Millisecond)
		s.end()
		assert.Equal(t, 4, reads)
		assert.Empty(t, s.to.attempts())
		assert.Empty(t, s.warnings())
	})
}

func TestRetryWaitHasJitter(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 50 {
		wait, ok := retryWait(9)
		require.True(t, ok)
		assert.GreaterOrEqual(t, wait, 24*time.Hour)
		assert.Less(t, wait, 24*time.Hour+144*time.Minute)
		seen[wait] = true
	}
	assert.Greater(t, len(seen), 1)
	for _, attempt := range []int{10, 11} {
		_, ok := retryWait(attempt)
		assert.False(t, ok, fmt.Sprint(attempt))
	}
}
