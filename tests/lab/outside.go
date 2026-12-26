package lab

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/go-behemoth/behemoth/webhook"
)

// The paths under messagesURL that the messages are posted to.
const (
	pathMail = "/mail"
	pathSMS  = "/sms"
)

// outsideServices are the services around Behemoth: the receiver of its mail
// and text messages, the receiver of the webhooks plugin, the OAuth providers, and
// a secret manager. They run in the test's process, as one handler that tells them
// apart by the host that a request names.
//
// They check what a real service would check, such as the signature of a
// message, the client's secret, and the PKCE verifier. A request that fails a
// check gets a 400, and fails the scenario at its end.
type outsideServices struct {
	inbox     *inbox
	receiver  *receiver
	providers map[string]*provider // by the host of their issuer
	secrets   *secretKeeper        // behind the secret manager, or nil without one

	mu      sync.Mutex
	refused []string
	outages map[string]*outage       // by the host that fails, or the host and the path
	slow    map[string]time.Duration // how long a service takes, by the same
}

func newOutside() (*outsideServices, error) {
	o := &outsideServices{inbox: newInbox(), receiver: newReceiver(), providers: map[string]*provider{}, outages: map[string]*outage{}, slow: map[string]time.Duration{}}
	for _, id := range []string{Acme, Globex} {
		key, err := newSigningKey("k1")
		if err != nil {
			return nil, err
		}
		o.providers[strings.TrimPrefix(issuerOf(id), "https://")] = &provider{
			id: id, issuer: issuerOf(id), published: key, signing: key, globex: id == Globex, asked: map[string]int{},
			codes: map[string]grant{}, refresh: map[string]Identity{}, access: map[string]Identity{}, spent: map[string]Identity{},
			life: 30 * time.Second,
		}
		if id == Globex {
			o.provider(id).life = time.Hour
		}
	}
	return o, nil
}

// ServeHTTP answers a request to any of the services, or fails it as Service
// says.
func (o *outsideServices) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if outage := o.meet(r); outage != nil {
		outage.handle(w, r, o.serve)
		return
	}
	if d := o.slowness(r); d > 0 {
		(&outage{delay: d}).handle(w, r, o.serve)
		return
	}
	o.serve(w, r)
}

func (o *outsideServices) serve(w http.ResponseWriter, r *http.Request) {
	err := errors.New("no service has this address")
	switch "https://" + r.Host {
	case messagesURL:
		err = o.inbox.receive(r)
	case hooksURL:
		err = o.receiver.serve(w, r)
	case secretsURL:
		if o.secrets != nil {
			err = o.secrets.serve(w, r)
		}
	default:
		if provider := o.providers[r.Host]; provider != nil {
			err = provider.serve(w, r)
		}
	}
	if errors.Is(err, errReused) {
		http.Error(w, `{"error": "invalid_grant"}`, http.StatusBadRequest)
		return
	}
	if err != nil {
		o.mu.Lock()
		o.refused = append(o.refused, fmt.Sprintf("%s %s%s: %v", r.Method, r.Host, r.URL.Path, err))
		o.mu.Unlock()
		http.Error(w, `{"error": "invalid_request"}`, http.StatusBadRequest)
	}
}

// refusals returns the requests that a service refused.
func (o *outsideServices) refusals() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.refused...)
}

// provider returns the provider with id, or nil.
func (o *outsideServices) provider(id string) *provider {
	return o.providers[strings.TrimPrefix(issuerOf(id), "https://")]
}

// Message is a mail or a text message that Behemoth sent.
type Message struct {
	Kind  string `json:"kind"`
	To    string `json:"to"`
	URL   string `json:"url"`
	Token string `json:"token"`
	Code  string `json:"code"`

	ExpiresAt time.Time `json:"expires_at"` // zero for a message without a link or a code

	taken bool
}

// inbox holds the messages in the order they arrived.
type inbox struct {
	mu       sync.Mutex
	messages []*Message
	arrived  chan struct{} // closed when a message arrives, and replaced
}

func newInbox() *inbox { return &inbox{arrived: make(chan struct{})} }

// receive stores the message of a post.
func (i *inbox) receive(r *http.Request) error {
	if r.URL.Path != pathMail && r.URL.Path != pathSMS {
		return errors.New("no such path")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if err := webhook.Verify(r.Header, body, time.Now(), messageSecret); err != nil {
		return err
	}
	var envelope struct{ Data Message }
	if err := json.Unmarshal(body, &envelope); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.messages = append(i.messages, &envelope.Data)
	close(i.arrived)
	i.arrived = make(chan struct{})
	return nil
}

// take returns the oldest message of kind to an address or a number that no
// call has returned yet. It waits for one until ctx is done, since Behemoth
// sends in the background.
func (i *inbox) take(ctx context.Context, to, kind string) (Message, error) {
	for {
		i.mu.Lock()
		for _, message := range i.messages {
			if !message.taken && message.To == to && message.Kind == kind {
				message.taken = true
				i.mu.Unlock()
				return *message, nil
			}
		}
		arrived := i.arrived
		i.mu.Unlock()
		select {
		case <-arrived:
		case <-ctx.Done():
			return Message{}, fmt.Errorf("no %s message to %s arrived: %w", kind, to, ctx.Err())
		}
	}
}

// count returns how many messages of kind to an address or a number have
// arrived.
func (i *inbox) count(to, kind string) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	n := 0
	for _, message := range i.messages {
		if message.To == to && message.Kind == kind {
			n++
		}
	}
	return n
}

// secrets returns the tokens and codes of every message.
func (i *inbox) secrets() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	var found []string
	for _, message := range i.messages {
		for _, value := range []string{message.Token, message.Code} {
			if value != "" {
				found = append(found, value)
			}
		}
	}
	return found
}

// Identity is a person's account at an OAuth provider.
type Identity struct {
	Subject string
	Email   string // verified by the provider
}

// provider is an OpenID Connect provider. The two differ in what the standard
// leaves open:
//
//   - Acme puts the email into the ID token, and names itself in the callback.
//     Its access tokens live for 30 seconds, so Behemoth refreshes one each time
//     the application asks for it.
//   - Globex has the email at its user info endpoint, and takes the client's
//     secret in the form. Its access tokens live for an hour.
type provider struct {
	id, issuer string
	globex     bool

	mu        sync.Mutex
	published *signingKey    // the key in the provider's key set
	signing   *signingKey    // the key that signs the ID tokens
	asked     map[string]int // the requests of each path

	codes   map[string]grant    // the codes that were not redeemed yet
	refresh map[string]Identity // by refresh token, each of which works once
	spent   map[string]Identity // by refresh token that was used
	access  map[string]Identity
	revoked int
	life    time.Duration // how long an access token lives
	onReuse Reuse
	reused  int // how often a refresh token was used again
}

// Reuse is what a provider does when a refresh token is used a second time.
type Reuse int

const (
	// ReuseFails refuses the token and fails the scenario, because one replica
	// must not use a token twice. A provider does this unless OnReuse says
	// otherwise.
	ReuseFails Reuse = iota
	// ReuseRefused refuses the token. The tokens that its first use gave go on
	// working.
	ReuseRefused
	// ReuseRevokes refuses the token, and revokes every token of its user. Some
	// providers do this because a token that is used twice may have been stolen.
	ReuseRevokes
)

// errReused is a provider's answer to a refresh token that is used again, when
// the scenario expects that.
var errReused = errors.New("a refresh token that was used")

// OnReuse says what a provider does from now on when a refresh token is used a
// second time.
func (l *Lab) OnReuse(provider string, what Reuse) {
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onReuse = what
}

// Reused returns how often a provider got a refresh token that was used before.
func (l *Lab) Reused(provider string) int {
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reused
}

// TokensLast sets how long the access tokens live that a provider gives out
// from now on. Behemoth refreshes a token in its last minute.
func (l *Lab) TokensLast(provider string, d time.Duration) {
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.life = d
}

// signingKey is a key that a provider signs ID tokens with.
type signingKey struct {
	id      string
	private *ecdsa.PrivateKey
}

func newSigningKey(id string) (*signingKey, error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &signingKey{id: id, private: private}, err
}

// PublishNewKey replaces the key in a provider's key set. The provider goes on
// signing with the old one until UseNewKey, as someone who stole it would.
func (l *Lab) PublishNewKey(provider string) {
	l.Helper()
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	key, err := newSigningKey(p.published.id + "+")
	if err != nil {
		l.Fatal(err)
	}
	p.published = key
}

// UseNewKey makes a provider sign with the key in its key set.
func (l *Lab) UseNewKey(provider string) {
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.signing = p.published
}

// Asked returns how often Behemoth has requested a path of a provider.
func (l *Lab) Asked(provider, path string) int {
	p := l.fakes().provider(provider)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked[path]
}

// grant is what an authorization code stands for.
type grant struct {
	who                             Identity
	nonce, challenge, redirectionTo string
}

// authorize stands for the provider's sign-in page. It checks the URL that led
// there, signs who in, and returns the parameters of the callback that the
// browser is sent to.
func (p *provider) authorize(authorizationURL string, who Identity) (url.Values, error) {
	u, err := url.Parse(authorizationURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	for key, want := range map[string]string{
		"response_type": "code", "client_id": oauthClientID, "redirect_uri": pageCallback + "/" + p.id, "code_challenge_method": "S256",
	} {
		if q.Get(key) != want {
			return nil, fmt.Errorf("the authorization URL has %s=%q, want %q", key, q.Get(key), want)
		}
	}
	if base := strings.TrimSuffix(authorizationURL, "?"+u.RawQuery); base != p.issuer+"/authorize" {
		return nil, fmt.Errorf("the authorization URL leads to %s", base)
	}
	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{who: who, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirectionTo: q.Get("redirect_uri")}
	p.mu.Unlock()
	callback := url.Values{"code": {code}, "state": {q.Get("state")}}
	if !p.globex {
		callback.Set("iss", p.issuer)
	}
	return callback, nil
}

func (p *provider) serve(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked[r.URL.Path]++
	var body any
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		document := map[string]any{
			"issuer": p.issuer, "authorization_endpoint": p.issuer + "/authorize", "token_endpoint": p.issuer + "/token",
			"jwks_uri": p.issuer + "/jwks", "revocation_endpoint": p.issuer + "/revoke",
		}
		if p.globex {
			document["userinfo_endpoint"] = p.issuer + "/userinfo"
			document["token_endpoint_auth_methods_supported"] = []string{"client_secret_post"}
			document["revocation_endpoint_auth_methods_supported"] = []string{"client_secret_post"}
		} else {
			document["authorization_response_iss_parameter_supported"] = true
		}
		body = document
	case "/jwks":
		body = map[string]any{"keys": []any{p.publicKey()}}
	case "/token":
		if err := p.checkClient(r); err != nil {
			return err
		}
		tokens, err := p.tokens(r.PostForm)
		if err != nil {
			return err
		}
		body = tokens
	case "/userinfo":
		who, ok := p.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			return errors.New("an unknown access token")
		}
		body = map[string]any{"sub": who.Subject, "email": who.Email, "email_verified": true}
	case "/revoke":
		if err := p.checkClient(r); err != nil {
			return err
		}
		delete(p.refresh, r.PostForm.Get("token"))
		delete(p.access, r.PostForm.Get("token"))
		p.revoked++
		body = map[string]any{}
	default:
		return errors.New("no such path")
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(body)
}

// checkClient checks that the request comes from Behemoth.
func (p *provider) checkClient(r *http.Request) error {
	id, given, basic := r.BasicAuth()
	if p.globex {
		id, given = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if basic == p.globex || id != oauthClientID || given != oauthSecret {
		return errors.New("the client did not authenticate")
	}
	return nil
}

// tokens answers a request to the token endpoint. A code and a refresh token
// work once.
func (p *provider) tokens(form url.Values) (map[string]any, error) {
	var who Identity
	answer := map[string]any{"token_type": "Bearer", "expires_in": int(p.life.Seconds())}
	switch form.Get("grant_type") {
	case "authorization_code":
		grant, ok := p.codes[form.Get("code")]
		delete(p.codes, form.Get("code"))
		verifier := sha256.Sum256([]byte(form.Get("code_verifier")))
		switch {
		case !ok:
			return nil, errors.New("an unknown code, or one that was used")
		case form.Get("redirect_uri") != grant.redirectionTo:
			return nil, errors.New("another redirect_uri than the authorization's")
		case base64.RawURLEncoding.EncodeToString(verifier[:]) != grant.challenge:
			return nil, errors.New("the verifier does not match the challenge")
		}
		who = grant.who
		claims := jwt.MapClaims{
			"iss": p.issuer, "aud": oauthClientID, "sub": who.Subject, "nonce": grant.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
		}
		if !p.globex {
			claims["email"], claims["email_verified"] = who.Email, true
		}
		token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
		token.Header["kid"] = p.signing.id
		signed, err := token.SignedString(p.signing.private)
		if err != nil {
			return nil, err
		}
		answer["id_token"] = signed
	case "refresh_token":
		token := form.Get("refresh_token")
		known, ok := p.refresh[token]
		if !ok {
			return nil, p.refuseRefresh(token)
		}
		delete(p.refresh, token)
		p.spent[token] = known
		who = known
	default:
		return nil, fmt.Errorf("grant_type %q", form.Get("grant_type"))
	}
	access, refresh := "access-"+rand.Text(), "refresh-"+rand.Text()
	p.access[access], p.refresh[refresh] = who, who
	answer["access_token"], answer["refresh_token"] = access, refresh
	return answer, nil
}

// refuseRefresh returns the error for a refresh token that doesn't work.
func (p *provider) refuseRefresh(token string) error {
	who, spent := p.spent[token]
	if !spent {
		return errors.New("an unknown refresh token")
	}
	p.reused++
	switch p.onReuse {
	case ReuseRefused:
	case ReuseRevokes:
		for _, tokens := range []map[string]Identity{p.access, p.refresh} {
			maps.DeleteFunc(tokens, func(_ string, owner Identity) bool { return owner == who })
		}
	default:
		return errors.New("a refresh token that was used")
	}
	return errReused
}

// publicKey returns the public half of the provider's key as a JWK.
func (p *provider) publicKey() map[string]any {
	encode := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.FillBytes(make([]byte, 32))) }
	return map[string]any{"kty": "EC", "crv": "P-256", "kid": p.published.id, "use": "sig", "alg": "ES256",
		"x": encode(p.published.private.X), "y": encode(p.published.private.Y)}
}

// knows reports whether token is an access token of who that still works.
func (p *provider) knows(token string, who Identity) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	found, ok := p.access[token]
	return ok && found == who
}

// revocations returns how many tokens Behemoth has revoked.
func (p *provider) revocations() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.revoked
}

// secrets returns every token that the provider gave out and has not
// forgotten.
func (p *provider) secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []string
	for _, tokens := range []map[string]Identity{p.access, p.refresh} {
		for token := range tokens {
			found = append(found, token)
		}
	}
	return found
}
