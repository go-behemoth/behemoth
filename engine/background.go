package engine

import (
	"context"
	"fmt"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// pluginWork is the background work of one plugin, started by Boot.
type pluginWork struct {
	plugin string        // the plugin's name
	done   chan struct{} // closed once the work has returned
}

// backgroundPlugins returns the names of the plugins that implement
// core.BackgroundPlugin, in the order of plugins.
func backgroundPlugins(plugins []core.Plugin) []string {
	names := []string{} // never nil, so that a JSON log line has a list
	for _, p := range plugins {
		if _, ok := p.(core.BackgroundPlugin); ok {
			names = append(names, p.Meta().Name)
		}
	}
	return names
}

// startPluginWork starts the work of each core.BackgroundPlugin in plugins, in
// a goroutine of its own that runs until ctx is done, and returns what it
// started.
func startPluginWork(ctx context.Context, plugins []core.Plugin, log telemetry.Logger) []pluginWork {
	var started []pluginWork
	for _, p := range plugins {
		background, ok := p.(core.BackgroundPlugin)
		if !ok {
			continue
		}
		work := pluginWork{plugin: p.Meta().Name, done: make(chan struct{})}
		go func() {
			defer close(work.done)
			runPluginWork(ctx, work.plugin, background, log)
		}()
		started = append(started, work)
	}
	return started
}

// runPluginWork runs the work of the plugin called name until it returns. It
// logs a panic, which would otherwise end the process and every request in it.
// It doesn't run the work again: a panic is a bug, and the same input would
// most likely cause the next one.
func runPluginWork(ctx context.Context, name string, background core.BackgroundPlugin, log telemetry.Logger) {
	defer func() {
		if r := recover(); r != nil {
			err := errs.NewInternalError("Boot", fmt.Errorf("panic in the background work of plugin %q: %v", name, r))
			log.Error(ctx, "a plugin's background work panicked; it stays stopped until the process restarts",
				telemetry.ErrorFields(err, behemoth.M{telemetry.FieldPlugin: name}))
		}
	}()
	background.RunBackground(ctx)
}
