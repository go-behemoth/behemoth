package ratelimit

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/dispatch"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
)

// A rule names its algorithm, or brings a Limiter of its own. The catalog
// rejects a name nothing builds and a limit that can't be counted, and the
// rate limiter resolves the name to the Limiter Boot built.
func TestRateLimitRulesNameTheirAlgorithm(t *testing.T) {
	declare := func(rule core.RateLimitRule) error {
		rule.Owner = "test"
		return NewRateLimitCatalog(dispatch.NewDefaultHookCatalog()).DeclareRule(rule)
	}
	limit := core.Limit{Max: 5, Window: time.Minute}
	for name, tc := range map[string]struct {
		rule core.RateLimitRule
		ok   bool
	}{
		"the default algorithm":         {core.RateLimitRule{Name: "a", Limit: limit}, true},
		"fixed window by name":          {core.RateLimitRule{Name: "b", Limit: limit, Algorithm: core.AlgorithmFixedWindow}, true},
		"an unknown algorithm":          {core.RateLimitRule{Name: "c", Limit: limit, Algorithm: "token_bucket"}, false},
		"no limit":                      {core.RateLimitRule{Name: "d"}, false},
		"no window":                     {core.RateLimitRule{Name: "e", Limit: core.Limit{Max: 5}}, false},
		"its own limiter, any limit":    {core.RateLimitRule{Name: "f", Limiter: fixedLimiter{allowed: true}}, true},
		"disabled rules are not judged": {core.RateLimitRule{Name: "g", Disabled: true}, true},
		"reject by name":                {core.RateLimitRule{Name: "h", Limit: limit, Action: core.ActionReject}, true},
		"lockout is not built":          {core.RateLimitRule{Name: "i", Limit: limit, Action: core.ActionLockout, LockoutFor: time.Hour}, false},
		"lockout with its own limiter":  {core.RateLimitRule{Name: "j", Limiter: fixedLimiter{allowed: true}, Action: core.ActionLockout}, false},
		"an unknown action":             {core.RateLimitRule{Name: "k", Limit: limit, Action: "ban"}, false},
	} {
		if err := declare(tc.rule); (err == nil) != tc.ok {
			t.Errorf("%s: Declare = %v, want ok=%v", name, err, tc.ok)
		}
	}

	// A hook rule goes through the same check.
	hookCatalog := dispatch.NewDefaultHookCatalog()
	if err := hookCatalog.Declare(core.HookPointDef{Point: "test.thing.before", Owner: "test", Phase: core.BeforeHookPhase}); err != nil {
		t.Fatal(err)
	}
	err := NewRateLimitCatalog(hookCatalog).DeclareHookRateLimitRule(core.HookRateLimitRule{
		Name: "l", Point: "test.thing.before", KeyFunc: core.KeyByValues("email"), Limit: limit,
		Action: core.ActionLockout, LockoutFor: time.Hour, Owner: "test",
	})
	if err == nil || !strings.Contains(err.Error(), "ActionLockout") {
		t.Errorf("a hook rule with ActionLockout: Declare = %v, want an error naming the action", err)
	}

	built, own := fixedLimiter{allowed: true}, fixedLimiter{allowed: false}
	rl := &DefaultRateLimiter{limiters: map[core.RateLimitAlgorithm]core.Limiter{core.AlgorithmFixedWindow: built}}
	if got, err := rl.limiterFor("r", "", nil); err != nil || got != core.Limiter(built) {
		t.Errorf("an empty algorithm resolved to (%v, %v), want the fixed window", got, err)
	}
	if got, err := rl.limiterFor("r", core.AlgorithmFixedWindow, own); err != nil || got != core.Limiter(own) {
		t.Errorf("a rule's own limiter resolved to (%v, %v), want its own", got, err)
	}
	if _, err := rl.limiterFor("r", "token_bucket", nil); !errs.IsCategory(err, errs.CategoryConfiguration) {
		t.Errorf("an algorithm with no limiter returned %v, want a configuration error", err)
	}
}

// keyRecorder is a Limiter that allows every attempt and keeps the keys it
// was asked about.
type keyRecorder struct{ keys *[]string }

func (l keyRecorder) Allow(_ context.Context, key string, _ core.Limit) (core.LimitDecision, error) {
	*l.keys = append(*l.keys, key)
	return core.LimitDecision{Allowed: true}, nil
}

// A hook rule whose KeyFunc returns false is skipped for the call: nothing
// is counted for it, and the point's other rules are still checked. An empty
// key returned with true is counted like any other.
func TestHookRuleIsSkippedWhenItDoesNotApply(t *testing.T) {
	const point = core.HookPoint("test.thing.before")
	hookCatalog := dispatch.NewDefaultHookCatalog()
	if err := hookCatalog.Declare(core.HookPointDef{Point: point, Owner: "test", Phase: core.BeforeHookPhase}); err != nil {
		t.Fatal(err)
	}
	var keys []string
	catalog := NewRateLimitCatalog(hookCatalog)
	for name, keyFunc := range map[string]func(*core.HookContext) (string, bool){
		"per.email": core.KeyByValues("email"),
		"global":    func(*core.HookContext) (string, bool) { return "", true },
	} {
		if err := catalog.DeclareHookRateLimitRule(core.HookRateLimitRule{
			Name: name, Point: point, KeyFunc: keyFunc, Limiter: keyRecorder{&keys}, Owner: "test",
		}); err != nil {
			t.Fatal(err)
		}
	}
	tel, rec := telemetrytest.New()
	rl := &DefaultRateLimiter{catalog: catalog, tel: tel}
	ctx := context.Background()

	for _, values := range []behemoth.M{{}, {"email": ""}, {"email": "ada@example.com"}} {
		if err := rl.CheckHookLimit(ctx, point, &core.HookContext{Ctx: ctx, Values: values}); err != nil {
			t.Fatal(err)
		}
	}

	slices.Sort(keys)
	if want := []string{"global:", "global:", "global:", "per.email:ada@example.com"}; !slices.Equal(keys, want) {
		t.Errorf("keys counted = %q, want %q", keys, want)
	}
	for rule, want := range map[string]int64{"per.email": 2, "global": 0} {
		if n := rec.Metrics.Count(telemetry.MetricRateLimitChecks, behemoth.M{telemetry.AttrRule: rule, telemetry.AttrResult: "skipped"}); n != want {
			t.Errorf("skipped checks of %q = %d, want %d", rule, n, want)
		}
	}
}

// fixedLimiter answers every check the same way.
type fixedLimiter struct {
	allowed bool
	first   bool // a refusal is the first of its window
	err     error
}

func (l fixedLimiter) Allow(context.Context, string, core.Limit) (core.LimitDecision, error) {
	return core.LimitDecision{Allowed: l.allowed, RetryAfter: time.Second, FirstRefusal: l.first}, l.err
}

// storeDown fails every count, as a counter storage that is down does.
var storeDown = fixedLimiter{err: errors.New("redis down")}

// Each evaluated rule is counted once with how it ended. The first rejection
// of a window is also an audit event with the outcome "denied"; a later one
// is counted and not recorded.
func TestRateLimiterMetrics(t *testing.T) {
	tel, rec := telemetrytest.New()
	rl := &DefaultRateLimiter{tel: tel}
	ctx := context.Background()
	check := func(l core.Limiter) error {
		return rl.evaluate(ctx, "signin", "signin:203.0.113.7", "203.0.113.7", l, rl.settingsFor("signin", core.Limit{}), "", 0)
	}

	if err := check(fixedLimiter{allowed: true}); err != nil {
		t.Fatal(err)
	}
	for _, first := range []bool{true, false} {
		if err := check(fixedLimiter{first: first}); !errs.IsCategory(err, errs.CategoryRateLimited) {
			t.Fatalf("a rejected check (first %v) returned %v", first, err)
		}
	}
	if err := check(storeDown); !errs.IsCode(err, errs.CodeServerBusy) {
		t.Fatalf("a store failure returned %v, want server_busy: a rule fails closed by default", err)
	}

	for result, want := range map[string]int64{"allowed": 1, "limited": 2, "error": 1} {
		if n := rec.Metrics.Count(telemetry.MetricRateLimitChecks, behemoth.M{telemetry.AttrRule: "signin", telemetry.AttrResult: result}); n != want {
			t.Errorf("checks with result %q = %d, want %d", result, n, want)
		}
	}
	events := rec.Audit.OfType(telemetry.AuditRateLimitExceeded)
	if len(events) != 1 || events[0].Outcome != telemetry.OutcomeDenied || events[0].IPAddress != "203.0.113.7" {
		t.Errorf("audit events = %+v, want one denied event with the address, for the first rejection", events)
	}
}

// limitRecorder allows every check and records the rule and limit of each.
type limitRecorder struct{ seen map[string]core.Limit }

func (l limitRecorder) Allow(_ context.Context, key string, limit core.Limit) (core.LimitDecision, error) {
	rule, _, _ := strings.Cut(key, ":")
	l.seen[rule] = limit
	return core.LimitDecision{Allowed: true}, nil
}

// RateLimitConfig.Rules replaces a rule's limit or turns the rule off, for
// hook rules and the rules a transport applies, such as route rules, alike.
// An entry that sets only the failure handling keeps the declared limit. A
// name no rule has, a limit that can't be counted, a mode no check knows,
// and a negative timeout are configuration errors.
func TestRateLimitConfigChangesRulesByName(t *testing.T) {
	const point = core.HookPoint("test.thing.before")
	hookCatalog := dispatch.NewDefaultHookCatalog()
	if err := hookCatalog.Declare(core.HookPointDef{Point: point, Owner: "test", Phase: core.BeforeHookPhase}); err != nil {
		t.Fatal(err)
	}
	recorder := limitRecorder{seen: map[string]core.Limit{}}
	declared := core.Limit{Max: 10, Window: time.Minute}
	catalog := NewRateLimitCatalog(hookCatalog)
	for _, name := range []string{"hook.tuned", "hook.off", "hook.kept"} {
		if err := catalog.DeclareHookRateLimitRule(core.HookRateLimitRule{
			Name: name, Point: point, KeyFunc: core.KeyByValues(), Limit: declared, Limiter: recorder, Owner: "test",
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"route.tuned", "route.off"} {
		if err := catalog.DeclareRule(core.RateLimitRule{
			Name: name, Limit: declared, Limiter: recorder, Owner: "test",
		}); err != nil {
			t.Fatal(err)
		}
	}

	tuned := core.Limit{Max: 3, Window: time.Hour}
	cfg := core.RateLimitConfig{Rules: map[string]core.RuleConfig{
		"hook.tuned": {Limit: tuned}, "route.tuned": {Limit: tuned},
		"hook.off": {Disabled: true}, "route.off": {Disabled: true},
		"hook.kept": {FailureMode: core.FailOpen, Timeout: time.Second},
	}}
	rl, err := NewDefaultRateLimiter(catalog, nil, nil, cfg, core.AuditConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := rl.CheckHookLimit(ctx, point, &core.HookContext{Ctx: ctx}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"route.tuned", "route.off"} {
		if err := rl.CheckRule(ctx, name, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]core.Limit{"hook.tuned": tuned, "hook.kept": declared, "route.tuned": tuned}
	if !maps.Equal(recorder.seen, want) {
		t.Errorf("checks made = %v, want %v: the tuned rules with their new limit, the disabled ones not at all", recorder.seen, want)
	}

	for name, bad := range map[string]core.RateLimitConfig{
		"a limit for no rule":           {Rules: map[string]core.RuleConfig{"no.such.rule": {Limit: tuned}}},
		"disabling no rule":             {Rules: map[string]core.RuleConfig{"no.such.rule": {Disabled: true}}},
		"a limit that can't count":      {Rules: map[string]core.RuleConfig{"hook.tuned": {Limit: core.Limit{Max: 0, Window: time.Minute}}}},
		"a limit without a window":      {Rules: map[string]core.RuleConfig{"hook.tuned": {Limit: core.Limit{Max: 3}}}},
		"an unknown mode":               {FailureMode: "fail_closd"},
		"an unknown mode for a rule":    {Rules: map[string]core.RuleConfig{"hook.tuned": {FailureMode: "open"}}},
		"a negative timeout":            {Timeout: -time.Second},
		"a negative timeout for a rule": {Rules: map[string]core.RuleConfig{"hook.tuned": {Timeout: -time.Second}}},
	} {
		if _, err := NewDefaultRateLimiter(catalog, nil, nil, bad, core.AuditConfig{}, nil); !errs.IsCategory(err, errs.CategoryConfiguration) {
			t.Errorf("%s: got %v, want a configuration error", name, err)
		}
	}
}

// With AuditConfig.OmitIPAndAgent the event of a refusal records neither
// the address nor the key, which for a rule per address is the address.
func TestRateLimitRefusalOmitsTheAddressWhenConfigured(t *testing.T) {
	tel, rec := telemetrytest.New()
	rl := &DefaultRateLimiter{tel: tel, audit: core.AuditConfig{OmitIPAndAgent: true}}
	ctx := context.Background()
	err := rl.evaluate(ctx, "signin", "signin:203.0.113.7", "203.0.113.7", fixedLimiter{first: true}, rl.settingsFor("signin", core.Limit{}), "", 0)
	if !errs.IsCategory(err, errs.CategoryRateLimited) {
		t.Fatalf("got %v", err)
	}
	events := rec.Audit.OfType(telemetry.AuditRateLimitExceeded)
	if len(events) != 1 || events[0].IPAddress != "" || events[0].Metadata["key"] != nil || events[0].Metadata["rule"] != "signin" {
		t.Errorf("audit events = %+v, want one event with the rule and without the address or the key", events)
	}
}

// CheckRule counts a call against a rule declared with DeclareRule, under
// the rule's name and the key the transport passes, and records the
// transport's address in the event of a refusal. A rule declared Disabled
// counts nothing, and an undeclared name is a mistake in the transport.
func TestCheckRuleCountsWhatTheTransportPasses(t *testing.T) {
	catalog := NewRateLimitCatalog(dispatch.NewDefaultHookCatalog())
	var keys []string
	for _, rule := range []core.RateLimitRule{
		{Name: "transport.counted", Limiter: keyRecorder{&keys}, Owner: "test"},
		{Name: "transport.refused", Limiter: fixedLimiter{first: true}, Owner: "test"},
		{Name: "transport.exempt", Disabled: true, Owner: "test"},
	} {
		if err := catalog.DeclareRule(rule); err != nil {
			t.Fatal(err)
		}
	}
	tel, rec := telemetrytest.New()
	rl := &DefaultRateLimiter{catalog: catalog, tel: tel}
	ctx := context.Background()

	if err := rl.CheckRule(ctx, "transport.counted", "203.0.113.7", "203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"transport.counted:203.0.113.7"}; !slices.Equal(keys, want) {
		t.Errorf("keys counted = %q, want %q", keys, want)
	}
	err := rl.CheckRule(ctx, "transport.refused", "k", "203.0.113.7")
	if !errs.IsCategory(err, errs.CategoryRateLimited) {
		t.Errorf("a refusal returned %v, want a rate-limited error", err)
	}
	if events := rec.Audit.OfType(telemetry.AuditRateLimitExceeded); len(events) != 1 || events[0].IPAddress != "203.0.113.7" {
		t.Errorf("audit events = %+v, want one with the transport's address", events)
	}
	if err := rl.CheckRule(ctx, "transport.exempt", "k", ""); err != nil {
		t.Errorf("a disabled rule returned %v", err)
	}
	if err := rl.CheckRule(ctx, "no.such.rule", "k", ""); !errs.IsCategory(err, errs.CategoryConfiguration) {
		t.Errorf("an undeclared rule returned %v, want a configuration error", err)
	}
}

// declareRules returns a catalog with one rule a transport applies per
// entry of limiters, counted by that Limiter.
func declareRules(t *testing.T, limiters map[string]core.Limiter) *DefaultRateLimitCatalog {
	t.Helper()
	catalog := NewRateLimitCatalog(dispatch.NewDefaultHookCatalog())
	for name, l := range limiters {
		if err := catalog.DeclareRule(core.RateLimitRule{Name: name, Limiter: l, Owner: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	return catalog
}

// A count that fails gets the rule's failure mode: the one its RuleConfig
// sets, else RateLimitConfig's, else FailClosed. Closed refuses with
// server_busy and a Retry-After of one second. The refusal is not a
// rejection, so the flow's failed point does not fire. Open lets the
// request through.
func TestRateLimitFailureModeIsPerRule(t *testing.T) {
	catalog := declareRules(t, map[string]core.Limiter{"rule.a": storeDown, "rule.b": storeDown})
	ctx := context.Background()
	check := func(cfg core.RateLimitConfig, rule string) error {
		t.Helper()
		rl, err := NewDefaultRateLimiter(catalog, nil, nil, cfg, core.AuditConfig{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rl.CheckRule(ctx, rule, "k", "")
	}

	err := check(core.RateLimitConfig{}, "rule.a")
	de, ok := errors.AsType[*errs.DomainError](err)
	if !ok || de.Category != errs.CategoryUnavailable || de.Code != errs.CodeServerBusy || de.RetryAfter != time.Second {
		t.Fatalf("a failed count with no mode set returned %v, want server_busy with a Retry-After of one second", err)
	}
	if errs.IsRejection(err) {
		t.Error("the refusal is a rejection, which would fire the flow's failed point")
	}

	oneOpen := core.RateLimitConfig{Rules: map[string]core.RuleConfig{"rule.b": {FailureMode: core.FailOpen}}}
	if err := check(oneOpen, "rule.b"); err != nil {
		t.Errorf("a rule set to fail open returned %v", err)
	}
	if err := check(oneOpen, "rule.a"); !errs.IsCode(err, errs.CodeServerBusy) {
		t.Errorf("a rule next to one that fails open returned %v, want server_busy", err)
	}

	openByDefault := core.RateLimitConfig{FailureMode: core.FailOpen, Rules: map[string]core.RuleConfig{"rule.a": {FailureMode: core.FailClosed}}}
	if err := check(openByDefault, "rule.b"); err != nil {
		t.Errorf("a rule under RateLimitConfig.FailureMode fail_open returned %v", err)
	}
	if err := check(openByDefault, "rule.a"); !errs.IsCode(err, errs.CodeServerBusy) {
		t.Errorf("a rule that fails closed under a default of fail_open returned %v, want server_busy", err)
	}
}

// stuckLimiter answers no count until release is closed, and ignores its
// context, as a go-redis client without ContextTimeoutEnabled does.
type stuckLimiter struct{ release <-chan struct{} }

func (l stuckLimiter) Allow(context.Context, string, core.Limit) (core.LimitDecision, error) {
	<-l.release
	return core.LimitDecision{Allowed: true}, nil
}

// deadlineLimiter answers when its context ends, as database/sql does.
type deadlineLimiter struct{}

func (deadlineLimiter) Allow(ctx context.Context, _ string, _ core.Limit) (core.LimitDecision, error) {
	<-ctx.Done()
	return core.LimitDecision{}, ctx.Err()
}

// slowLimiter allows every count after delay.
type slowLimiter struct{ delay time.Duration }

func (l slowLimiter) Allow(context.Context, string, core.Limit) (core.LimitDecision, error) {
	time.Sleep(l.delay)
	return core.LimitDecision{Allowed: true}, nil
}

// A count that takes longer than the rule's timeout gets the rule's failure
// mode, whether or not the store gives up at the deadline, and the wait ends
// at the timeout. A rule's own timeout replaces RateLimitConfig's.
func TestRateLimitCountTimesOut(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := slowLimiter{delay: 50 * time.Millisecond}
	catalog := declareRules(t, map[string]core.Limiter{
		"store.stuck":           stuckLimiter{release},
		"store.honors.deadline": deadlineLimiter{},
		"store.slow":            slow,
		"store.stuck.open":      stuckLimiter{release},
		"store.slow.patient":    slow,
	})
	tel, rec := telemetrytest.New()
	rl, err := NewDefaultRateLimiter(catalog, nil, nil, core.RateLimitConfig{
		Timeout: 10 * time.Millisecond,
		Rules: map[string]core.RuleConfig{
			"store.stuck.open":   {FailureMode: core.FailOpen},
			"store.slow.patient": {Timeout: 10 * time.Second},
		},
	}, core.AuditConfig{}, tel)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// A store that never answers would block a check without the bound: the
	// test finishing at all shows the wait ended.
	for _, rule := range []string{"store.stuck", "store.honors.deadline", "store.slow"} {
		if err := rl.CheckRule(ctx, rule, "k", ""); !errs.IsCode(err, errs.CodeServerBusy) {
			t.Errorf("%s: got %v, want server_busy", rule, err)
		}
	}
	if err := rl.CheckRule(ctx, "store.stuck.open", "k", ""); err != nil {
		t.Errorf("a rule that fails open returned %v", err)
	}
	if err := rl.CheckRule(ctx, "store.slow.patient", "k", ""); err != nil {
		t.Errorf("a rule with a timeout of 10s returned %v for a count of 50ms", err)
	}

	for rule, want := range map[string]string{
		"store.stuck": "timeout", "store.honors.deadline": "timeout", "store.slow": "timeout",
		"store.stuck.open": "timeout", "store.slow.patient": "allowed",
	} {
		if n := rec.Metrics.Count(telemetry.MetricRateLimitChecks, behemoth.M{telemetry.AttrRule: rule, telemetry.AttrResult: want}); n != 1 {
			t.Errorf("checks of %q with result %q = %d, want 1", rule, want, n)
		}
	}
	var timedOut []string
	for _, e := range rec.Logger.At(slog.LevelWarn) {
		if e.Message == "rate limit count timed out" {
			timedOut = append(timedOut, e.Fields["rule"].(string))
		}
	}
	slices.Sort(timedOut)
	if want := []string{"store.honors.deadline", "store.slow", "store.stuck", "store.stuck.open"}; !slices.Equal(timedOut, want) {
		t.Errorf("timeouts logged for %q, want %q", timedOut, want)
	}
}

// A check whose caller's context ends before the count answers returns the
// context's error. No failure mode applies, fail open included, and the
// check is counted as "canceled", apart from the store's failures.
func TestRateLimitCheckStopsWithItsCaller(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	catalog := declareRules(t, map[string]core.Limiter{"caller.gone": stuckLimiter{release}})
	tel, rec := telemetrytest.New()
	rl, err := NewDefaultRateLimiter(catalog, nil, nil, core.RateLimitConfig{FailureMode: core.FailOpen, Timeout: time.Minute}, core.AuditConfig{}, tel)
	if err != nil {
		t.Fatal(err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if err := rl.CheckRule(cancelled, "caller.gone", "k", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("a check whose caller gave up returned %v, want context.Canceled", err)
	}
	expiring, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if err := rl.CheckRule(expiring, "caller.gone", "k", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a check past its caller's deadline returned %v, want context.DeadlineExceeded", err)
	}

	for result, want := range map[string]int64{"canceled": 2, "timeout": 0, "error": 0} {
		if n := rec.Metrics.Count(telemetry.MetricRateLimitChecks, behemoth.M{telemetry.AttrRule: "caller.gone", telemetry.AttrResult: result}); n != want {
			t.Errorf("checks with result %q = %d, want %d", result, n, want)
		}
	}
}
