# Run background work in a plugin

A plugin can have work that no request waits for, such as sending the messages in a table. This page shows how to implement `core.BackgroundPlugin`, so that `engine.Boot` starts the work and `engine.Instance.Close` stops it.

## Implement `core.BackgroundPlugin`

The interface has one method, `RunBackground`. It does the work until its context ends, and then returns. This plugin sends what is in its queue every five seconds:

```go
var _ core.BackgroundPlugin = (*Plugin)(nil)

func (p *Plugin) RunBackground(ctx context.Context) {
	ctx = identity.WithCaller(ctx, identity.System("crm"))
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := p.sendQueued(ctx); err != nil && ctx.Err() == nil {
			p.log.Warn(ctx, "sending the queued contacts failed", telemetry.ErrorFields(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
```

`sendQueued` is the plugin's own method, and `p.log` is the logger it made in `Init`. The first line names the plugin as the caller of the flows it runs: see [Name your code as the caller](callers.md#name-your-code-as-the-caller).

## How the work starts and stops

- `Boot` calls `RunBackground` once, in a goroutine of its own, after every check has passed and every plugin's `Init` has returned.
- A `Boot` that fails starts no work, and neither does one with `BootConfig.CheckOnly`. Work that you start in `Init` would run in both.
- The work goes on after the context you gave `Boot` ends. The context of `RunBackground` ends when `Instance.Close` is called.
- `Close` waits for `RunBackground` to return, or until its own context ends. Its error then names the plugin, such as `background work of crm: context deadline exceeded`.
- `Close` stops the mail and SMS queues at the same time. `SendAsync` then returns an error, and `Send` still works.

The `background_plugins` field of the [boot summary](telemetry.md#boot-summary) lists the plugins that implement the interface.

## What the work must handle

- Every replica runs the work at the same time. Claim a row before you act on it, so that two replicas don't send the same message.
- `Close` waits for the work to return. Pass the context to every database and network call, so that each ends with it.
- A process can be killed at any point. Keep what is still to be done in a table, and not in memory.
- No caller waits for an error. Log it, and try again later.
- A panic ends the work until the process restarts. Behemoth logs it as an error with the plugin's name, and the process goes on.
- With tracing, each database operation of the work is a trace of its own. [Trace your own code](telemetry.md#trace-your-own-code) shows how to leave out a read that repeats, and how to put the rest under one span.
- If the plugin's options leave nothing to do, return at once.
