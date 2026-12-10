package config_test

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/config"
)

func ExampleDecode() {
	type Limit struct {
		Max    int64         `config:"max"`
		Window time.Duration `config:"window"`
	}
	type Options struct {
		LinkURL      string        `config:"link_url"`
		TTL          time.Duration `config:"ttl"`
		RequestLimit Limit         `config:"request_limit"`
		WaitForSend  bool          `config:"wait_for_send"`
	}

	// A YAML or TOML library returns the same kinds of values as
	// encoding/json: maps, lists, strings, numbers and booleans.
	var file map[string]any
	err := json.Unmarshal([]byte(`{
		"magiclink": {
			"link_url": "https://app.example.com/magic-link",
			"ttl": "15m",
			"request_limit": {"max": 3, "window": "1h"}
		}
	}`), &file)
	if err != nil {
		log.Fatal(err)
	}

	var opts Options
	if err := config.Decode(file["magiclink"], &opts, config.Prefix("magiclink")); err != nil {
		log.Fatal(err)
	}
	fmt.Println(opts.LinkURL)
	fmt.Println(opts.TTL, opts.RequestLimit.Max, opts.RequestLimit.Window)
	// The file has no wait_for_send, so the field keeps its zero value.
	fmt.Println(opts.WaitForSend)
	// Output:
	// https://app.example.com/magic-link
	// 15m0s 3 1h0m0s
	// false
}

func ExampleDecode_errors() {
	type Options struct {
		LinkURL  string        `config:"link_url"`
		TTL      time.Duration `config:"ttl"`
		MaxSends int           `config:"max_sends"`
	}

	section := map[string]any{
		"linkurl":   "https://app.example.com/magic-link",
		"ttl":       900,
		"max_sends": 2.5,
	}
	err := config.Decode(section, &Options{}, config.Prefix("magiclink"))
	fmt.Println(err)
	// Output:
	// magiclink.linkurl: unknown key (known keys: link_url, max_sends, ttl)
	// magiclink.max_sends: want a whole number, got 2.5
	// magiclink.ttl: want a duration such as "15m" or "72h", got 900
}

func ExampleKeys() {
	type Provider struct {
		Kind     string   `config:"kind"`
		ClientID string   `config:"client_id"`
		Scopes   []string `config:"scopes"`
	}
	type Options struct {
		Providers   []Provider    `config:"providers"`
		CallbackURL string        `config:"callback_url"`
		StateTTL    time.Duration `config:"state_ttl"`
		HTTPClient  *http.Client  `config:"-"`
	}

	keys, err := config.Keys(Options{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(strings.Join(keys, "\n"))
	// Output:
	// callback_url
	// providers[].client_id
	// providers[].kind
	// providers[].scopes[]
	// state_ttl
}

func ExampleWith() {
	type Options struct {
		Listen net.Addr `config:"listen"`
	}

	// readAddr reads an address such as "127.0.0.1:8080" from the file.
	readAddr := func(value any) (net.Addr, error) {
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf(`want an address such as "127.0.0.1:8080", got %T`, value)
		}
		return net.ResolveTCPAddr("tcp", s)
	}

	var opts Options
	err := config.Decode(map[string]any{"listen": "127.0.0.1:8080"}, &opts, config.With(readAddr))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(opts.Listen.Network(), opts.Listen)
	// Output: tcp 127.0.0.1:8080
}
