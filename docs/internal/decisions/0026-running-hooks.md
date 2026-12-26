# 0026. Give every hook point one phase, one owner, and one contract

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `core`, `core/hooks`, `dispatch`, `store`, `auth`, every plugin that declares or handles a point

## Context and problem

Plugins extend Behemoth through hook points. A data point fires around one database write, and a flow point around an operation such as a sign-in. Core and plugins both declare points and both register handlers, and one operation can run inside another: a sign-up writes a user, which fires the data points of that write.

This record holds the decisions about what identifies a point, how handlers are ordered, what they share, and what their errors do. [`hooks.md`](../hooks/hooks.md) describes the hook system.

## Decision drivers

In priority order:

1. A handler gets the same contract however its point is reached.
2. A mistake in the setup is reported as an error.
3. Plugins hook each other without depending on boot order.
4. A flow runs from a job or another transport as it does from HTTP.

## Decisions

### Hooks get their own context type

**Context:** Route handlers already receive a `RequestContext`. Hook handlers need much of the same (a context, the `AuthContext`, a scratch map).

**Options considered:**

- *Reuse `RequestContext`.* One type to learn. Every firing site without a request would have to build an empty one, and handlers would need nil checks on `Request.Header` and the response recorder in code that has nothing to do with HTTP.
- *A separate `HookContext` with the request as an optional field.* A second type. Firing sites below the HTTP layer build it from what they have, and the nil `Request` states plainly that there is none.

**Decision:** Chosen - the separate type. It also gives a place for fields a request context has no use for: `Point`, `Phase`, and `Tx`.

### A point has one phase

**Context:** A point could carry a list of valid phases (`data.user` with before and after), with handlers registered per point and phase. Chains would then be keyed by both.

**Options considered:**

- *A list of phases per point.* Fewer names to declare. Every lookup needs the pair, the registry and the dispatcher each validate the pair, and a rate-limit rule or an audit spec on the point has to say which phase it means.
- *One phase per point.* More names. A point name alone identifies a chain, a handler type and a contract, so `frozenChains` is keyed by point, an `AuditSpec` belongs to one chain, and a rate-limit rule can be checked against "is this a before point" at declaration.

**Decision:** Chosen - one phase per point. `HookPointDef.Phase` is a single value and the name carries the moment (`beforeCreate`, `afterCreate`).

**Revisit if:** the number of points per operation grows enough that declaring them one by one becomes a source of mistakes. A helper that declares a group would be the first step, before changing the model.

### Declaration and registration are separate passes

**Context:** A plugin may hook a point that another plugin declares. With a single initialization step, that works only when the declaring plugin runs first.

**Options considered:**

- *One step, ordered by plugin dependencies.* Simple. A plugin must then list every plugin whose points it hooks as a dependency, including optional integrations, and two plugins hooking each other's points can't be ordered at all.
- *Two passes: all declarations, then all registrations.* Each plugin implements two methods. Any plugin can hook any declared point, whatever the order.

**Decision:** Chosen - two passes. They also match the `Prepare` and `Boot` split, which keeps declarations available to tooling that never boots the application.

### An owner registers one handler per point

**Context:** Order is resolved by owner name: `Before` and `After` name owners, the topological sort has one node per owner, and ties are broken by the owner's position in the boot order. Two handlers from one owner on one point can't be told apart by any of these. In the sort they would collapse into one node and one of them would be lost.

**Options considered:**

- *Allow several and add a sequence number as a last tie-break.* Keeps plugins free to split work. `Before: ["x"]` would then mean "before all of x's handlers", the graph needs a node per handler, and the result depends on the order of calls inside `Register`.
- *Reject the second registration.* A plugin with two steps on a point writes one handler that calls both. Names keep identifying exactly one handler per point.

**Decision:** Chosen - reject it, with an error naming the owner and the point. A different priority does not make a second slot.

**Revisit if:** plugins commonly need two handlers on a point in different priority buckets, for example a gatekeeper and an observer on the same before point.

### An undeclared hook point is a configuration error, not a panic

**Context:** `checkPhase` panicked when a point was dispatched without being declared, or in the wrong phase. Core fired the `auth.*`, `auth.session.*`, and `token.*` points without declaring them, so sign-in, session creation and token issue panicked under a real `Boot`. Every other setup mistake (a duplicate declaration, a handler on an unknown point, a reserved owner name) is returned as a `ConfigurationError`.

**Options considered:**

- *Keep the panic.* Loud, and the signatures of `RunAfter` and `Fail` stay without a return value. A missing declaration in one flow takes the whole process down at request time, unless the HTTP layer recovers.
- *Return the error from `RunBefore` and `RunAfterTx`, log it in `RunAfter` and `Fail`.* No interface change. A flow with an undeclared after or failed point then looks healthy while its handlers and audit events never run.
- *Return a `ConfigurationError` from all four methods.* The mistake reaches the caller as an error on every path. `RunAfter` and `Fail` gain an error return that every caller has to check, and a flow can fail after its work is done (the session row exists, the after point is undeclared).

**Decision:** Chosen - return a `ConfigurationError` from all four methods. `RunAfter` and `Fail` return only this error; handler errors are still logged. Core now declares every point it fires (`CoreDeclareHookPoints`), with the session points split into `beforeCreate`/`afterCreate` and `beforeRevoke`/`afterRevoke` because a point has one phase.

**Revisit if:** the set of dispatched points can be known at boot (for example flows registering the points they fire). The check could then move to `Boot` entirely and `RunAfter` and `Fail` could drop the return value.

### `Values` last for one operation

**Context:** `Values` was documented as scoped to one chain, and the managers and `dataHooks` built a fresh map per dispatch. The email/password flows reused one context, so there a note lasted from the before point to the after point. An after handler receives the result and not the input, so a handler that resolves something from the input (an invite id, a consent flag, a risk score) needs a way to hand it to the after or failed point.

**Options considered:**

- *One chain everywhere.* Matches the old comment. The invite case then needs `Request.Values`, which is missing when a flow runs from a job, or a second lookup in the after handler.
- *Whatever the firing site does.* No code change. The same handler behaves differently depending on who fires the point.
- *One operation: the before, after, and failed points of one call share a map.* The managers and `dataHooks` need a way to tie their dispatches together. Handlers get one rule for every point.

**Decision:** Chosen - one operation, whose before, after, and failed points share the map. `forPoint` in the dispatcher sets `Point` and `Phase` on a copy that shares the map, so a flow can use one context for all its points.

**Revisit if:** operations start running handlers concurrently. The shared map would then need a lock or a per-goroutine copy.

### A nested operation gets a copy of the outer values

**Context:** The user write inside a sign-up is the place to add rows atomically with the user. Its handlers need what the flow's handlers resolved.

**Options considered:**

- *Nested operations start empty.* Simple. The invite link can then only be made after commit, in `auth.signUp.after`, with a claim-and-release scheme to stay correct.
- *Nested operations share the outer map.* One map for the whole call tree. Unrelated handlers in different operations write to it, a key collision is silent, and `dataHooks` writing the row id for update points would land in the flow's map.
- *A map with a fallback to the outer one.* Reads see the outer values and writes stay local. `Values` could no longer be a plain map; every handler would change to `Get` and `Set`.
- *A copy of the outer map at the start.* Same reads and local writes, with a plain map. A value the outer operation writes after the inner one started is not seen, which can't happen while operations run in sequence.

**Decision:** Chosen - a copy of the outer map at the start. It costs one small map per nested operation and keeps `Values` a `behemoth.M`.

**Revisit if:** an inner operation has to hand something back to the outer one. Today it can only do that through the result.

### The operation's values travel in the context

**Context:** The data hooks of a write and the points of a manager have to find the operation they are nested in. Between the flow and those sites are `Store` and manager methods that take a `context.Context`.

**Options considered:**

- *A store bound to the operation* (`ac.Store.WithScope(hctx)`). Explicit at the call site, and `store.Hooks` already receives the store. It covers the store only; every manager method would need a parameter as well. A flow body that uses `ac.Store` directly loses the link, and so does any helper in between.
- *A parameter on every store and manager method.* The most explicit and the most invasive.
- *The context.* No signature changes, and it reaches any depth, including another plugin's function called from the flow. It is implicit: a callee handed a fresh context starts with empty values and nothing reports it.

**Decision:** Chosen - the context, set by `WithLifecycle` (`AsOperation`) and `BeginOperation`, so flow bodies need no code for it. It is an exception to the repository rule of preferring visible parameters, made for the same reason as for the request, which travels there too: the value is scoped to the call, and the code in between should not know about hooks.

**Revisit if:** lost links become a source of bugs. A scoped store could be added next to the context for the store path.

### A handler error in `RunAfter` is logged, not returned

**Context:** The after point of a flow fires when the operation has succeeded and its writes are committed.

**Options considered:**

- *Return the first error.* The caller learns about it. The caller can't undo the operation, so a failed welcome email would turn a successful sign-up into an error response, and later handlers would be skipped.
- *Log and continue.* The operation's result stands, and each handler gets its turn. A failure is only visible in the log.

**Decision:** Chosen - log and continue. Work that should be able to fail the operation belongs in a before point, or in the in-transaction data points, which use `RunAfterTx`.

## Consequences

Gains:

- A point's name says when it fires, and which contract its handlers have.
- Two plugins can hook each other's points.
- A value that a before handler resolves reaches the after handler and the nested write.

Costs and risks:

- More point names than with several phases per point.
- Every caller of `RunAfter` and `Fail` checks an error that only a missing declaration causes.
- The operation travels in the context, so a callee that gets a fresh context loses the values without a report.

## Invariants

- A point has one phase, and an owner has one handler on it. Priorities, `Before` and `After`, audit events, and rate-limit rules all name a point or an owner, and would become ambiguous.
- A handler's error after the commit is logged and never returned. The operation has succeeded, and its caller can't undo it.
- A nested operation reads a copy of the outer values, and its own writes stay inside it.

## References

- [ADR-0001](0001-reporting-a-hook-refusal.md): how a refusal is reported
- [ADR-0004](0004-carrying-the-caller-in-the-context.md): the caller in the context
- [ADR-0021](0021-calling-hook-handlers-over-http.md): handlers in other processes
