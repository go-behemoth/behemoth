// Package service runs Behemoth as a service of its own, which a
// configuration file sets up. An application that embeds Behemoth doesn't
// need this package: it calls engine.Prepare and engine.Boot itself.
//
// The package is a module of its own, so that the YAML library, the database
// drivers, and the OpenTelemetry SDK it imports stay out of the applications
// that embed Behemoth.
//
// Main is the program, and service/cmd/behemothd calls it with the plugins
// and the databases that come with Behemoth, which Factories and Openers
// list. Config is the configuration file.
//
// Experimental: the configuration file's keys can still change. The program
// serves requests, checks a configuration file, and migrates its database.
// It writes its log as JSON lines, and sends its traces and metrics over
// OTLP.
package service
