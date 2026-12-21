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
// Experimental: the package is being built. The program runs the service,
// checks a configuration file, and migrates its database. The service doesn't
// answer CORS preflight requests, limit the size of a request body, or serve
// TLS yet, and has no routes for a platform's health checks.
package service
