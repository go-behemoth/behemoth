// Package keyvalue opens a key-value storage chosen by name, as a
// configuration file names it. A storage adapter module that supports this
// exports an [Opener], and a program that reads the file passes a list of
// openers to [Open]. An application that builds its own client doesn't need
// this package: it wraps the client with the adapter of the module it imports.
package keyvalue

import (
	"context"
	"fmt"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/internal/openbyname"
)

// Opener opens one kind of key-value storage from a URL. A storage adapter
// module that supports it exports a function that returns its Opener. A
// program that chooses the storage from a configuration file builds a list of
// openers and passes it to [Open], which picks one by the file's adapter key.
type Opener struct {
	// Name is the value of the adapter key that selects this opener, such
	// as "redis". Required.
	Name string

	// Open connects to the storage that in.URL names and checks that it
	// answers within ctx. It returns the adapter, and a Close that closes its
	// connections. Required.
	//
	// On an error, Open closes what it opened. [Open] removes the URL and its
	// password from the text of the error, and can't recognize a piece of the
	// password. A client can quote one when the URL isn't well formed, so an
	// implementation returns an error of its own for such a URL, and may
	// return a client's error for any other.
	Open func(ctx context.Context, in OpenInput) (*Opened, error)
}

// OpenInput is what an [Opener] gets from [Open], which sets every field. A
// new input is added as a field, so an opener written in another module keeps
// compiling.
type OpenInput struct {
	// URL says where the storage is and how to connect to it, read from
	// Config.URL. It can hold a password, so the opener must not log it.
	URL string
}

// Opened is a key-value storage that an [Opener] opened.
type Opened struct {
	// Storage is the adapter. Pass it to engine.Boot in BootConfig.KV.
	Storage behemoth.KeyValueStorage

	// Close closes the connections. Call it once, after engine.Instance.Close
	// has returned, since the instance uses Storage until then.
	Close func() error
}

// Config is the section of a configuration file that chooses the key-value
// storage. config.Decode fills it, and decodes its URL with
// config.With(secretsource.Decode):
//
//	adapter: redis
//	url: {file: /run/secrets/redis-url}
type Config struct {
	// Adapter names the [Opener] to use, such as "redis". Required.
	Adapter string `config:"adapter"`

	// URL is the source of the storage's URL. [Open] reads its current secret
	// once. The URL can hold a password, so a file names it by reference,
	// such as a mounted file or an environment variable, and doesn't write it
	// out. Required.
	URL crypto.SecretSource `config:"url"`
}

// Validate returns a configuration error when c has no adapter name or no
// source for the URL. It doesn't check that an opener has the adapter's name:
// [Open] does, against its list.
func (c Config) Validate() error {
	const op = "keyvalue.Config.Validate"
	if c.Adapter == "" {
		return errs.NewConfigurationError(op, "Config.Adapter is empty: name the key-value storage adapter, such as redis", nil)
	}
	if c.URL == nil {
		return errs.NewConfigurationError(op, "Config.URL is nil: name the source of the storage's URL", nil)
	}
	return nil
}

// Open opens the key-value storage that cfg chooses, with the opener in
// openers whose Name is cfg.Adapter:
//
//  1. It checks cfg with [Config.Validate]. It also checks that every opener
//     in openers has a Name and an Open, and that no two share a Name.
//  2. It reads the current secret of cfg.URL once.
//  3. It calls the opener with the URL.
//
// The caller closes the connections with the result's Close, after
// engine.Instance.Close.
//
// Open returns a configuration error for a problem with cfg or openers, an
// adapter no opener has, or a URL that can't be read or is empty. The error
// for an unknown adapter lists the openers' names. Open calls the opener
// once: when the storage doesn't answer within ctx, it returns the opener's
// error.
//
// No error of Open holds the URL or its password. When the text of the
// opener's error holds either, Open replaces it in a new error, which doesn't
// wrap the opener's.
func Open(ctx context.Context, openers []Opener, cfg Config) (*Opened, error) {
	const op = "keyvalue.Open"
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	i, err := openbyname.Find(op, cfg.Adapter, len(openers), func(i int) (string, bool) {
		return openers[i].Name, openers[i].Open != nil
	})
	if err != nil {
		return nil, err
	}
	url, err := openbyname.Current(ctx, cfg.URL)
	if err != nil {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf("the %s URL: %v", cfg.Adapter, err), err)
	}

	opened, err := openers[i].Open(ctx, OpenInput{URL: url})
	if err != nil {
		return nil, fmt.Errorf("%s: open the %s storage: %w", op, cfg.Adapter, openbyname.Redact(err, url))
	}
	if opened == nil || opened.Storage == nil || opened.Close == nil {
		if opened != nil && opened.Close != nil {
			_ = opened.Close()
		}
		return nil, errs.NewConfigurationError(op,
			fmt.Sprintf("the %s opener returned no Storage or no Close", cfg.Adapter), nil)
	}
	return opened, nil
}
