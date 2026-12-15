package oauth

import (
	"context"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/store"
)

var _ core.SealedValuesPlugin = (*Plugin)(nil)

// purposePKCEVerifier is the purpose of the sealed PKCE verifier of a
// started sign-in.
const purposePKCEVerifier = PluginName + ".pkce_verifier"

// SealPurposes lists the purpose of the PKCE verifiers.
func (p *Plugin) SealPurposes() []string { return []string{purposePKCEVerifier} }

// Reseal moves nothing, and returns an empty report. A sealed verifier
// lives in the metadata of the state token of a started sign-in, and
// expires with the token after Options.StateTTL. A sign-in started before
// its version left fails, and the user starts it again. The accounts'
// provider tokens are the store's own values (Store.Reseal).
func (p *Plugin) Reseal(context.Context, int, store.ResealOptions) (store.ResealReport, error) {
	return store.ResealReport{}, nil
}
