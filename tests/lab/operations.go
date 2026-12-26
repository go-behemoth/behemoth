package lab

// These operations have no route in Behemoth: the application calls them from
// its own code. A replica runs them through its control listener.

// operate runs an operation on the replica whose turn it is, or on the one that
// On chose.
func (l *Lab) operate(path string, in controlRequest) (controlAnswer, error) {
	l.Helper()
	l.needsOwn("an operation that has no route")
	replica := l.next(l.only)
	out, err := replica.call(l.Context(), path, in)
	l.timeline.note("the application asked %s: %s %s, error: %v", replica.name, path, in.UserID, err)
	return out, err
}

// DeleteUser deletes u, and with them everything they have.
func (l *Lab) DeleteUser(u *User) error {
	tokens := l.record.tokensOf(u)
	_, err := l.operate(controlDeleteUser, controlRequest{UserID: u.ID})
	if err != nil {
		u.mayExist()
		for _, token := range tokens {
			l.record.mayEnd(token)
		}
		return err
	}
	u.deleted()
	for _, token := range l.record.tokensOf(u) { // those that began meanwhile too
		l.record.end(token, "the user's deletion")
	}
	return nil
}

// RevokeSessions ends every session of u, as an admin does.
func (l *Lab) RevokeSessions(u *User) error {
	before := l.record.tokensOf(u)
	_, err := l.operate(controlRevokeSessions, controlRequest{UserID: u.ID})
	l.endedSessions(u, "a revocation", "", before, err == nil)
	return err
}

// ResetTwoFactor turns every method of u off, as an admin does.
func (l *Lab) ResetTwoFactor(u *User) error {
	_, err := l.operate(controlResetTwoFactor, controlRequest{UserID: u.ID})
	u.mu.Lock()
	defer u.mu.Unlock()
	clear(u.factors) // after an error, each of them may be off
	if err == nil {
		u.recovery = nil
	}
	return err
}

// RetireVersion moves the sealed values off a version of the master secret, and
// retires it. It returns an error, and retires nothing, while sessions, links, codes,
// or hashes made under the version are left.
func (l *Lab) RetireVersion(version int) error {
	_, err := l.operate(controlRetireVersion, controlRequest{Version: version})
	return err
}

// AccessToken returns an access token of u at a provider, as the application
// gets one to call the provider's API. It checks that the provider knows it.
func (l *Lab) AccessToken(u *User, provider string, who Identity) (string, error) {
	l.Helper()
	out, err := l.operate(controlAccessToken, controlRequest{UserID: u.ID, Provider: provider})
	if err == nil {
		l.record.secret(out.AccessToken, "an access token of "+provider)
		if !l.fakes().provider(provider).knows(out.AccessToken, who) {
			l.Errorf("%s does not know the access token that Behemoth returned for %s", provider, u.Email)
		}
	}
	return out.AccessToken, err
}

// Revocations returns how many tokens Behemoth has revoked at a provider.
func (l *Lab) Revocations(provider string) int { return l.fakes().provider(provider).revocations() }
