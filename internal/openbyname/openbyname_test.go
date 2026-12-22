package openbyname

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPasswordsInFindsThePasswordOfEachForm(t *testing.T) {
	cases := map[string]struct {
		dsn  string
		want []string // each must be among the results
	}{
		"a URL":                     {"postgres://app:hunter2@db:5432/app?sslmode=disable", []string{"hunter2"}},
		"a URL, percent-encoded":    {"postgres://app:hun%40ter2@db/app", []string{"hun%40ter2", "hun@ter2"}},
		"a URL, an unescaped slash": {"postgres://app:hun/ter2@db/app", []string{"hun/ter2"}},
		"a URL, an @ in its query":  {"postgres://app:hunter2@db/app?application_name=a@b", []string{"hunter2"}},
		"a URL's query":             {"postgres://db/app?user=app&password=hunter2&sslmode=disable", []string{"hunter2"}},
		"key-value pairs":           {"host=db user=app password=hunter2 dbname=app", []string{"hunter2"}},
		"key-value, quoted":         {"host=db password='hun ter2' dbname=app", []string{"'hun ter2'", "hun ter2"}},
		"key-value, spaced":         {"host=db password = hunter2", []string{"hunter2"}},
		"SQL Server":                {"server=db;user id=app;Password=hunter2;database=app", []string{"hunter2"}},
		"SQL Server, pwd":           {"server=db;uid=app;PWD=hunter2", []string{"hunter2"}},
		"Redis, no user name":       {"redis://:hunter2@cache:6379/0", []string{"hunter2"}},
		"Redis over TLS, a user":    {"rediss://app:hun%2Fter2@cache:6380/1?pool_size=5", []string{"hun%2Fter2", "hun/ter2"}},
		"MySQL":                     {"app:hunter2@tcp(db:3306)/app?parseTime=true", []string{"hunter2"}},
		"MySQL, an @ in it":         {"app:hun@ter2@tcp(db:3306)/app", []string{"hun@ter2"}},
		"MySQL, a socket":           {"app:hunter2@unix(/tmp/mysql.sock)/app", []string{"hunter2"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := passwordsIn(tc.dsn)
			for _, w := range tc.want {
				assert.Contains(t, got, w)
			}
		})
	}
}

func TestPasswordsInFindsNothingWithoutAPassword(t *testing.T) {
	for _, dsn := range []string{
		"postgres://app@db/app",
		"postgres://db/app?sslmode=disable",
		"host=db user=app dbname=app",
		"host=db sslpassword=x", // a key that only ends in "password"
		"app@tcp(db:3306)/app",
		"redis://cache:6379/0",
	} {
		assert.Empty(t, passwordsIn(dsn), dsn)
	}
}

func TestRedactKeepsAnErrorWithoutASecret(t *testing.T) {
	err := errors.New("dial tcp db:5432: connection refused")
	assert.Same(t, err, Redact(err, "postgres://app:hunter2@db:5432/app"))
}

func TestRedactReplacesTheConnectionStringWhole(t *testing.T) {
	const dsn = "postgres://app:hunter2@db/app"
	err := Redact(errors.New(`parse "`+dsn+`": bad`), dsn)
	assert.EqualError(t, err, `parse "[redacted]": bad`)
}

func TestRedactReplacesEachPassword(t *testing.T) {
	const dsn = "postgres://app:hun%40ter2@db/app"
	err := Redact(errors.New("hun@ter2 and hun%40ter2"), dsn)
	assert.EqualError(t, err, "[redacted] and [redacted]")
}

func TestRedactReplacesALongerPasswordFirst(t *testing.T) {
	// The URL's password is "pw" and the query's is "pw2". Replacing "pw"
	// first would leave the "2" of the other one in the text.
	const dsn = "postgres://app:pw@db/app?password=pw2"
	err := Redact(errors.New("failed for pw2"), dsn)
	assert.EqualError(t, err, "failed for [redacted]")
}
