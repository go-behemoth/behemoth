package ratelimit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
)

// dbCounterStore counts in the rate_limits table: the AtomicIncrementer used
// when no KeyValueStorage provides one.
type dbCounterStore struct{ store *store.Store }

func (s *dbCounterStore) Increment(ctx context.Context, key string, ttl time.Duration) (int64, time.Time, error) {
	return s.store.IncrementRateLimit(ctx, key, ttl)
}

// DefaultRateLimiter evaluates the declared rules. limiters holds the Limiter
// Boot built for each algorithm, over the counter storage it resolved
// (newLimiters); a rule's own Limiter takes its place. cfg has passed
// checkRateLimitConfig, and settingsFor applies it to each check.
type DefaultRateLimiter struct {
	catalog  core.RateLimitCatalog
	limiters map[core.RateLimitAlgorithm]core.Limiter
	cfg      core.RateLimitConfig
	audit    core.AuditConfig
	tel      *telemetry.Telemetry
}

// NewDefaultRateLimiter returns the rate limiter of the rules in catalog. It
// counts attempts in kv when kv can count atomically, as the Redis adapter
// can, and in the rate_limits table through st otherwise.
//
// cfg is checked here, so that a mistake fails at Boot: a
// name in cfg.Rules that no rule has, a Limit that is not zero and can't be
// counted, a failure mode other than FailClosed and FailOpen, and a negative
// timeout are configuration errors. audit says what the event of a refusal
// records.
func NewDefaultRateLimiter(catalog core.RateLimitCatalog, kv behemoth.KeyValueStorage, st *store.Store, cfg core.RateLimitConfig, audit core.AuditConfig, tel *telemetry.Telemetry) (*DefaultRateLimiter, error) {
	if err := checkRateLimitConfig(catalog, cfg); err != nil {
		return nil, err
	}
	counter, err := resolveRateLimitStore(kv, st)
	if err != nil {
		return nil, err
	}
	return &DefaultRateLimiter{
		catalog: catalog, limiters: newLimiters(counter), cfg: cfg, audit: audit,
		tel: telemetry.OrDefault(tel).Named("ratelimit"),
	}, nil
}

// checkRateLimitConfig returns a configuration error for the first value in
// cfg that a check could not run with. Rules are checked in the order of
// their names, so the same mistakes give the same error on every start.
func checkRateLimitConfig(catalog core.RateLimitCatalog, cfg core.RateLimitConfig) error {
	bad := func(format string, args ...any) error {
		return errs.NewConfigurationError("RateLimiter", fmt.Sprintf(format, args...), nil)
	}
	if !knownFailureMode(cfg.FailureMode) {
		return bad("RateLimitConfig.FailureMode is %q; use core.FailClosed or core.FailOpen", cfg.FailureMode)
	}
	if cfg.Timeout < 0 {
		return bad("RateLimitConfig.Timeout is negative (%s)", cfg.Timeout)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Rules)) {
		rule := cfg.Rules[name]
		switch {
		case !catalog.HasRule(name):
			return bad("RateLimitConfig.Rules names %q, which no rule has", name)
		case rule.Limit != (core.Limit{}) && (rule.Limit.Max <= 0 || rule.Limit.Window <= 0):
			return bad("RateLimitConfig.Rules[%q].Limit needs a positive Max and Window", name)
		case !knownFailureMode(rule.FailureMode):
			return bad("RateLimitConfig.Rules[%q].FailureMode is %q; use core.FailClosed or core.FailOpen", name, rule.FailureMode)
		case rule.Timeout < 0:
			return bad("RateLimitConfig.Rules[%q].Timeout is negative (%s)", name, rule.Timeout)
		}
	}
	return nil
}

// knownFailureMode reports whether a check can apply mode.
// Empty is means the default.
func knownFailureMode(mode core.FailureMode) bool {
	return mode == "" || mode == core.FailClosed || mode == core.FailOpen
}

// ruleSettings is what one check of a rule runs with: what the rule
// declares, with RateLimitConfig applied.
type ruleSettings struct {
	disabled bool
	limit    core.Limit
	mode     core.FailureMode // never empty
	timeout  time.Duration    // always positive
}

// settingsFor applies RateLimitConfig to the rule declared under name with
// the limit declared. A value comes from the rule's entry in Rules, then
// from RateLimitConfig's defaults, then from behemoth's.
func (rl *DefaultRateLimiter) settingsFor(name string, declared core.Limit) ruleSettings {
	rule := rl.cfg.Rules[name]
	s := ruleSettings{
		disabled: rule.Disabled,
		limit:    declared,
		mode:     cmp.Or(rule.FailureMode, rl.cfg.FailureMode, core.FailClosed),
		timeout:  cmp.Or(rule.Timeout, rl.cfg.Timeout, core.DefaultRateLimitTimeout),
	}
	if rule.Limit != (core.Limit{}) {
		s.limit = rule.Limit
	}
	return s
}

// knownAlgorithms are the algorithms a rule may name; newLimiters builds a
// Limiter for each. The catalog rejects any other name at Prepare.
var knownAlgorithms = map[core.RateLimitAlgorithm]bool{core.AlgorithmFixedWindow: true}

// newLimiters builds the Limiter of every known algorithm over counter.
func newLimiters(counter core.AtomicIncrementer) map[core.RateLimitAlgorithm]core.Limiter {
	return map[core.RateLimitAlgorithm]core.Limiter{
		core.AlgorithmFixedWindow: NewFixedWindow(counter),
	}
}

// limiterFor returns the Limiter a rule is evaluated with: its own, or the
// one built for its algorithm, where an empty name means the fixed window.
func (rl *DefaultRateLimiter) limiterFor(rule string, algorithm core.RateLimitAlgorithm, own core.Limiter) (core.Limiter, error) {
	if own != nil {
		return own, nil
	}
	if algorithm == "" {
		algorithm = core.AlgorithmFixedWindow
	}
	if l, ok := rl.limiters[algorithm]; ok {
		return l, nil
	}
	return nil, errs.NewConfigurationError("RateLimiter", fmt.Sprintf("rule %q names the algorithm %q, which has no limiter", rule, algorithm), nil)
}

// checkRateLimitRule is what the catalog requires of a rule's strategy: an
// action that is built, and a known algorithm with a limit that can be
// counted, or a Limiter of its own, whose limit is its own business.
//
// ActionLockout is refused here, at Prepare, and not at request time: a rule
// that asked for a lockout would otherwise get an ordinary rejection and its
// author would not find out. The check comes before the rule's own Limiter
// is accepted, because the lockout is the rate limiter's to enforce, not the
// Limiter's.
func checkRateLimitRule(name string, action core.RateLimitAction, algorithm core.RateLimitAlgorithm, own core.Limiter, limit core.Limit) error {
	switch action {
	case "", core.ActionReject:
	case core.ActionLockout:
		return fmt.Errorf("ratelimit: rule %q uses ActionLockout, which is not built; use ActionReject", name)
	default:
		return fmt.Errorf("ratelimit: rule %q names an unknown Action %q", name, action)
	}
	if own != nil {
		return nil
	}
	if algorithm != "" && !knownAlgorithms[algorithm] {
		return fmt.Errorf("ratelimit: rule %q names an unknown Algorithm %q", name, algorithm)
	}
	if limit.Max <= 0 || limit.Window <= 0 {
		return fmt.Errorf("ratelimit: rule %q needs a Limit with a positive Max and Window", name)
	}
	return nil
}

func (rl *DefaultRateLimiter) CheckHookLimit(ctx context.Context, point core.HookPoint, hctx *core.HookContext) error {
	// UNLIKE RouteRule (single most-specific match wins), every declared
	// HookPointRule for a point is evaluated and must ALL pass — this is
	// deliberate, not an inconsistency: two independent plugins might each
	// have a legitimate, unrelated reason to bound the same point (core's
	// blunt sign-in lockout AND a plugin's separate suspicious-activity
	// counter), and both should apply simultaneously. Routes get
	// override/specificity semantics because a path is normally ONE
	// deliberately-configured policy; hook points get cumulative semantics
	// because multiple concerns legitimately compose there.

	rules := rl.catalog.RulesForHook(point)
	for _, rule := range rules {
		settings := rl.settingsFor(rule.Name, rule.Limit)
		if settings.disabled {
			continue
		}
		// A rule that has nothing to count this call per (no address for a
		// rule per address, no email on the sign-in) is skipped, not counted
		// under an empty key that every such caller would share.
		ruleKey, ok := rule.KeyFunc(hctx)
		if !ok {
			rl.countCheck(ctx, rule.Name, "skipped")
			continue
		}
		key := rule.Name + ":" + ruleKey
		limiter, err := rl.limiterFor(rule.Name, rule.Algorithm, rule.Limiter)
		if err != nil {
			return err
		}
		ip := hctx.Caller().Peer().IPAddress
		if err := rl.evaluate(ctx, rule.Name, key, ip, limiter, settings, rule.Action, rule.LockoutFor); err != nil {
			return err
		}
	}

	return nil
}

// CheckRule implements [core.RateLimiter].
func (rl *DefaultRateLimiter) CheckRule(ctx context.Context, name, key, ip string) error {
	rule, ok := rl.catalog.Rule(name)
	if !ok {
		return errs.NewConfigurationError("RateLimiter", fmt.Sprintf("no rule %q is declared", name), nil)
	}
	settings := rl.settingsFor(name, rule.Limit)
	if rule.Disabled || settings.disabled {
		return nil
	}
	limiter, err := rl.limiterFor(name, rule.Algorithm, rule.Limiter)
	if err != nil {
		return err
	}
	return rl.evaluate(ctx, name, name+":"+key, ip, limiter, settings, rule.Action, rule.LockoutFor)
}

// evaluate is the shared core: it asks the rule's limiter, waits for the
// answer no longer than the rule's timeout, and turns a refusal into a
// rate-limited error. Hook rules and the rules a transport applies
// (CheckRule) both go through it, so one place bounds the wait for a count
// and handles a refusal and a counter that failed or was slow.
//
// Only the first refusal of a window is an audit event. One per refusal
// would make a client that keeps trying past its limit insert into
// audit_log at the rate it sends; the metric counts every refusal instead.
//
// Deferred: ActionLockout. No rule reaches here with it, because the catalog
// rejects it at declaration. When it is built it belongs here, around the
// call to the limiter: check a lockout key before counting and set it on the
// first refusal (FirstRefusal). action and lockoutFor are passed for that and
// not read.
func (rl *DefaultRateLimiter) evaluate(
	ctx context.Context,
	name, key string,
	ip string, // the client address, when the caller resolved one; recorded in the audit event
	algo core.Limiter,
	settings ruleSettings,
	action core.RateLimitAction,
	lockoutFor time.Duration,
) error {
	var spanAttrs behemoth.M
	if rl.tel.TracingEnabled() {
		spanAttrs = behemoth.M{telemetry.AttrRule: name}
	}
	spanCtx, span := rl.tel.StartSpan(ctx, telemetry.SpanRateLimitCheck, spanAttrs)
	decision, err := allowWithin(spanCtx, algo, key, settings.limit, settings.timeout)
	result := "allowed"
	switch {
	case err != nil && ctx.Err() != nil:
		// The caller gave up, or its own deadline passed. Nobody waits for
		// the answer, and the counter storage is not at fault.
		result = "canceled"
	case errors.Is(err, errCountTimedOut):
		result = "timeout"
	case err != nil:
		result = "error"
	case !decision.Allowed:
		result = "limited"
	}
	if rl.tel.TracingEnabled() {
		span.SetAttributes(behemoth.M{telemetry.AttrResult: result})
	}
	telemetry.FinishSpan(span, err)
	rl.countCheck(ctx, name, result)
	switch result {
	case "canceled":
		return fmt.Errorf("rate limit %q: %w", name, ctx.Err())
	case "timeout", "error":
		return rl.countFailed(ctx, name, settings, result, err)
	}

	if !decision.Allowed {
		if rl.tel != nil && decision.FirstRefusal {
			event := telemetry.AuditEvent{
				Type: telemetry.AuditRateLimitExceeded, Outcome: telemetry.OutcomeDenied,
				IPAddress: ip, Metadata: behemoth.M{"rule": name, "key": key},
			}
			if rl.audit.OmitIPAndAgent {
				// The key of a rule per address is the address.
				event.IPAddress = ""
				delete(event.Metadata, "key")
			}
			rl.tel.RecordAudit(ctx, event)
		}
		return errs.NewRateLimited(name, name, decision.RetryAfter)
	}

	return nil
}

// errCountTimedOut is the error of a count that took longer than its rule's
// timeout.
var errCountTimedOut = errors.New("ratelimit: the count took longer than the rule's timeout")

// allowWithin asks limiter about one attempt and waits for the answer no
// longer than timeout. The count runs under a context that ends at the
// deadline, which stops a store that honors it, as database/sql does. A
// store that ignores it, as a go-redis client does without
// ContextTimeoutEnabled, goes on in the goroutine after the deadline:
// allowWithin returns anyway, and the late answer is dropped. See ADR-0012.
//
// A count still running at the deadline returns errCountTimedOut. A store
// that honors the context answers only after the deadline has woken
// allowWithin, so its answer is dropped too. A count stopped because ctx
// ended returns ctx's error, which the caller tells apart by checking ctx.
func allowWithin(ctx context.Context, limiter core.Limiter, key string, limit core.Limit, timeout time.Duration) (core.LimitDecision, error) {
	countCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type answer struct {
		decision core.LimitDecision
		err      error
	}
	// Buffered, so that an answer nobody waits for anymore doesn't keep
	// the goroutine from ending.
	answers := make(chan answer, 1)
	go func() {
		decision, err := limiter.Allow(countCtx, key, limit)
		answers <- answer{decision, err}
	}()
	select {
	case a := <-answers:
		return a.decision, a.err
	case <-countCtx.Done():
		if err := ctx.Err(); err != nil {
			return core.LimitDecision{}, err
		}
		return core.LimitDecision{}, errCountTimedOut
	}
}

// busyRetryAfter is how long a client refused after a failed or late count
// is told to wait. It is short: the refusal says nothing about the client,
// and the counter storage may answer the next attempt.
const busyRetryAfter = time.Second

// countFailed applies the rule's failure mode to a request whose count
// failed or timed out (result is "error" or "timeout"). It returns nil to
// let the request through, or the refusal: a server_busy error, which is not
// a rejection, so that the flow's failed point does not fire and an outage
// is not recorded as refused attempts. See ADR-0012.
func (rl *DefaultRateLimiter) countFailed(ctx context.Context, rule string, settings ruleSettings, result string, err error) error {
	if rl.tel != nil {
		msg, fields := "rate limit store unavailable", behemoth.M{"rule": rule, "failure_mode": string(settings.mode)}
		if result == "timeout" {
			msg = "rate limit count timed out"
			fields["timeout"] = settings.timeout.String()
		}
		rl.tel.Logger.Warn(ctx, msg, telemetry.ErrorFields(err, fields))
	}
	if settings.mode == core.FailOpen {
		return nil
	}
	return errs.NewServerBusy(rule, busyRetryAfter)
}

// countCheck counts one evaluation of rule by how it ended: "allowed",
// "limited", "error" when the counter storage failed, "timeout" when the
// count took longer than the rule's timeout, "canceled" when the caller's
// context ended first, or "skipped" when a hook rule's KeyFunc said the rule
// does not apply to the call. After "error" and "timeout", the rule's
// failure mode decides what happens to the request.
func (rl *DefaultRateLimiter) countCheck(ctx context.Context, rule, result string) {
	if rl.tel.MetricsEnabled() {
		rl.tel.Count(ctx, telemetry.MetricRateLimitChecks, behemoth.M{telemetry.AttrRule: rule, telemetry.AttrResult: result})
	}
}

// resolveRateLimitStore picks where counters are kept: the key-value storage
// when it can count atomically (the Redis adapter), otherwise the
// rate_limits table.
func resolveRateLimitStore(kv behemoth.KeyValueStorage, st *store.Store) (core.AtomicIncrementer, error) {
	if kv != nil {
		if inc, ok := kv.(core.AtomicIncrementer); ok {
			return inc, nil
		}
	}
	return &dbCounterStore{store: st}, nil
}

var _ core.RateLimiter = (*DefaultRateLimiter)(nil)
