// Command custom-service is behemothd with one more plugin: emaildomains,
// which lets users sign up only with an email address at the domains that
// the configuration file lists. It takes the commands, the flags, and the
// configuration file of behemothd:
//
//	custom-service config validate -config config.yaml   # check the file
//	custom-service migrate -config config.yaml -confirm  # migrate its database
//	custom-service serve -config config.yaml             # serve requests
//
// To build behemothd with a plugin of your own, copy this folder and replace
// emaildomains with your plugin. README.md has the steps.
package main

import (
	"github.com/go-behemoth/behemoth/service"

	"github.com/go-behemoth/behemoth/examples/custom-service/emaildomains"
)

func main() {
	parts := service.Builtin() // the plugins and the storages of behemothd
	parts.Plugins = append(parts.Plugins, emaildomains.Factory())
	service.Main(parts)
}
