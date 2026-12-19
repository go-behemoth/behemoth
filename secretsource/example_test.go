package secretsource_test

import (
	"fmt"
	"log"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
)

func ExampleDecode() {
	type Options struct {
		ClientSecret crypto.SecretSource `config:"client_secret"`
	}

	// The section as a YAML library reads
	//
	//	client_secret:
	//	  file: /run/secrets/google-client-secret
	section := map[string]any{
		"client_secret": map[string]any{"file": "/run/secrets/google-client-secret"},
	}
	var opts Options
	if err := config.Decode(section, &opts, config.With(secretsource.Decode)); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%T %s\n", opts.ClientSecret, opts.ClientSecret.(secretsource.File).Path)

	// A secret written into the file is refused, and the error doesn't show
	// it.
	section = map[string]any{"client_secret": "GOCSPX-written-into-the-file"}
	fmt.Println(config.Decode(section, &opts, config.With(secretsource.Decode)))
	// Output:
	// secretsource.File /run/secrets/google-client-secret
	// client_secret: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string
}
