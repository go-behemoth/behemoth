// Command behemothd runs Behemoth as a service of its own, which a
// configuration file sets up, with the plugins and the databases that come
// with Behemoth.
//
//	behemothd secret generate                                # print a new master secret
//	behemothd config validate -config config.yaml            # check the file
//	behemothd migrate -config config.yaml -confirm           # migrate its database
//	behemothd config validate -config config.yaml -database  # check whether the service can start
//	behemothd serve -config config.yaml                      # serve requests
//
// A program with other plugins or databases is a main like this one, which
// passes its own lists to service.Main.
//
// Experimental: the configuration file's keys can still change.
package main

import "github.com/go-behemoth/behemoth/service"

func main() {
	service.Main(service.Factories(), service.Openers())
}
