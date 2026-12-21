// Package service runs Behemoth as a service of its own, which a
// configuration file sets up. An application that embeds Behemoth doesn't
// need this package: it calls engine.Prepare and engine.Boot itself.
//
// The package is a module of its own, so that the YAML library and the
// database drivers it imports stay out of the applications that embed
// Behemoth.
//
// Main is the program, and service/cmd/behemothd calls it with the plugins
// and the databases that come with Behemoth, which Factories and Openers
// list. Config is the configuration file.
//
// Experimental: the configuration file's keys can still change. The program
// serves requests, checks a configuration file, and migrates its database.
// It logs JSON lines at Info, and sends no traces or metrics yet.
package service
