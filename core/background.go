package core

import "context"

// BackgroundPlugin is a plugin with work that runs for as long as the process
// does, such as sending the messages in a table. engine.Boot starts the work,
// and engine.Instance.Close stops it. A plugin that started it in Init would
// also run it in a Boot that only checks the configuration
// (BootConfig.CheckOnly), and in one that fails after Init.
type BackgroundPlugin interface {
	// RunBackground does the work, and returns when ctx is done. Boot calls
	// it once, in a goroutine of its own, after everything else in Boot has
	// succeeded. A plugin that has nothing to do returns at once.
	//
	// ctx has the values of the context that Boot was given, and ends when
	// Instance.Close is called. Close waits for RunBackground to return, so
	// each call that can take long has to end with ctx.
	//
	// Every replica of an application runs the work at the same time.
	// RunBackground logs its own errors, since no caller waits for one. A
	// panic is logged with the plugin's name, and the work then stays stopped
	// until the process restarts.
	RunBackground(ctx context.Context)
}
