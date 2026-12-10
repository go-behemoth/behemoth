package engine_test

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/username"
)

func ExampleBuildPlugins() {
	// A YAML or TOML library returns the same kinds of values as
	// encoding/json: maps, lists, strings, numbers and booleans.
	var file struct {
		Plugins map[string]any `json:"plugins"`
	}
	err := json.Unmarshal([]byte(`{
		"plugins": {
			"emailpassword": {"min_password_length": 12},
			"username": {"reserved": ["admin", "support"]},
			"magiclink": {
				"link_url": "https://app.example.com/auth/magic",
				"ttl": "10m",
				"request_limit": {"max": 3, "window": "1h"}
			}
		}
	}`), &file)
	if err != nil {
		log.Fatal(err)
	}

	// The plugins the program can build. The file names the ones it uses.
	factories := []core.PluginFactory{
		emailpassword.Factory(),
		username.Factory(),
		magiclink.Factory(),
	}
	plugins, err := engine.BuildPlugins(factories, file.Plugins)
	if err != nil {
		log.Fatal(err)
	}
	// Each plugin comes after the plugins it needs, and the others are
	// sorted by name: the order engine.Prepare takes them in.
	for _, p := range plugins {
		fmt.Println(p.Meta().Name)
	}
	// Output:
	// emailpassword
	// magiclink
	// username
}

func ExampleBuildPlugins_errors() {
	factories := []core.PluginFactory{emailpassword.Factory(), username.Factory(), magiclink.Factory()}
	sections := map[string]any{
		"magiclinks": map[string]any{"link_url": "https://app.example.com/auth/magic"},
		"magiclink":  map[string]any{"link_url": "https://app.example.com/auth/magic", "ttl": 10},
		"username":   map[string]any{"min_length": 4},
	}

	// One error holds every problem, one per line.
	_, err := engine.BuildPlugins(factories, sections)
	fmt.Println(err)
	// Output:
	// BuildPlugins: no plugin is named "magiclinks"; the plugins are: emailpassword, magiclink, username
	// BuildPlugins: magiclink.ttl: want a duration such as "15m" or "72h", got 10
	// BuildPlugins: username needs the plugin "emailpassword", and the file has no section for it
}
