package lab

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The desk causes and ends faults for someone who tries things by hand.
func TestDesk(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.kv, components.replicas = kvNone, 1
	NeedsSecretManager(&components)
	l.start(components)
	desk := l.desk()
	ask := func(method, path string) (int, string) {
		answer := httptest.NewRecorder()
		desk.ServeHTTP(answer, httptest.NewRequest(method, path, nil))
		return answer.Code, answer.Body.String()
	}
	do := func(path string, want int, text string) {
		t.Helper()
		status, body := ask(http.MethodPost, path)
		assert.Equal(t, want, status)
		assert.Contains(t, body, text)
	}
	do("/database/refuse", 200, "done")
	l.Client().SignUp(l.NewUser()).MustFail()
	do("/restore", 200, "done")
	u := l.SignUp()
	do("/database/delay?for=5ms", 200, "done")
	do("/database/delay", 409, "for: ")
	do("/redis/hang", 409, "there is no Redis")
	do("/service/fail?name=callouts&status=503", 200, "done")
	do("/service/lose-answers?name=acme/token", 200, "done")
	l.Client().SignUp(l.NewUser()).MustFail()
	do("/service/hang?name=fax", 409, `"fax" is not mail`)
	do("/service/fail?name=mail", 409, "status: ")
	do("/restore", 200, "done")
	l.Client().SignUp(l.NewUser()).MustBeDone()
	do("/replica/freeze?n=1", 200, "done")
	do("/restore", 200, "done")
	do("/replica/kill?n=1", 200, "done")
	do("/replica/kill?n=1", 409, "was killed already")
	do("/replica/restart?n=1", 200, "done")
	do("/restore", 200, "done")
	l.Client().SignUp(l.NewUser()).MustBeDone()
	do("/service/hang?name=secrets", 200, "done")
	l.SecretManager().Await(1)
	do("/restore", 200, "done")
	do("/secrets/add", 200, "done")
	do("/secrets/use?version=2", 200, "done")
	do("/secrets/use?version=9", 409, "there is no version 9")
	c, _ := l.SignedIn()
	assert.NotEmpty(t, c.SessionToken().MustBeDone().Body["token"])
	assert.False(t, t.Skipped())

	l.Client().Mail(u, MailVerification) // it has arrived
	_, inbox := ask(http.MethodGet, "/inbox")
	assert.Contains(t, inbox, u.Email)
	_, log := ask(http.MethodGet, "/log/1")
	assert.Contains(t, log, logServing)
	status, _ := ask(http.MethodGet, "/log/2")
	assert.Equal(t, 404, status)
	for _, fault := range faultsByHand() {
		assert.Equal(t, l.redis != nil || fault.path[:7] != "/redis/", strings.Contains(l.instructions("http://desk"), "http://desk"+fault.path), fault.path)
	}
	t.Log(l.coverDir)
	require.NoError(t, l.replicas[0].stop())
}
