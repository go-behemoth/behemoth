package service

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validateOn runs config validate with the flags against db, with the
// configuration file content. It returns the file's path too. The tests in
// tests/service run it on PostgreSQL and MySQL.
func validateOn(t *testing.T, db *testDatabase, content string, flags ...string) (path string, code int, stdout, stderr string) {
	t.Helper()
	db.events = &events{}
	path = writeFile(t, content)
	var out, errOut bytes.Buffer
	args := append([]string{"config", "validate", "-config", path}, flags...)
	code = run(t.Context(), args, nil, noCgroup, nil, &out, &errOut, db.parts())
	return path, code, out.String(), errOut.String()
}

// With -database, the command opens the database, does the checks of a start,
// and closes the database. Boot's warnings about the settings show.
func TestValidateWithTheDatabase(t *testing.T) {
	db := &testDatabase{}
	file := startFile(secretFiles(t), "https://m.example.com", nil)
	path, code, stdout, stderr := validateOn(t, db, file, "-database")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, path+": no problem found, and the service can start. Plugins: emailpassword.\n", stdout)
	assert.Contains(t, stderr, "RateLimitConfig.Timeout is not set")
	assert.Equal(t, "the-dsn", db.dsn)
	assert.Equal(t, []string{"database closed"}, db.events.all())

	// Without it, neither is read.
	db = &testDatabase{openErr: errors.New("the database was opened")}
	_, code, stdout, stderr = validateOn(t, db, file)
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "Not checked: the secrets, the database, the key-value storage,")
	assert.Contains(t, stdout, "Add -database to check them.")
}

// With -database, the command opens the key-value storage of the file too.
func TestValidateWithTheDatabaseOpensTheKeyValueStorage(t *testing.T) {
	dir := secretFiles(t)
	file := startFile(dir, "https://m.example.com", map[string]string{"key_value": keyValueSection(dir)})
	db := &testDatabase{}
	_, code, _, stderr := validateOn(t, db, file, "-database")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, []string{"key-value storage closed", "database closed"}, db.events.all())

	db = &testDatabase{keyValue: testKeyValue{openErr: errors.New("connection refused for the-url")}}
	path, code, stdout, stderr := validateOn(t, db, file, "-database")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, path+": the file has no problem, and the service can't start with it: keyvalue.Open: open the test storage: connection refused")
	assert.NotContains(t, stderr, "the-url")

	// Without the flag, it isn't opened.
	_, code, _, stderr = validateOn(t, db, file)
	require.Equal(t, 0, code, stderr)
}

// With -database, the command loads the certificate of server.tls too.
func TestValidateWithTheDatabaseLoadsTheCertificate(t *testing.T) {
	first := newPair(t, time.Now().Add(time.Hour))
	m := newMount(t, first.certPEM, first.keyPEM)
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": tlsSection(m.settings(0))})
	_, code, stdout, stderr := validateOn(t, &testDatabase{}, file, "-database")
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "no problem found, and the service can start")
	assert.NotContains(t, stderr, logCertificateLoaded, "a line at Info")
	assert.NotContains(t, stderr, logCertificateExpiresSoon)

	// The service starts with an expired certificate, so the command succeeds.
	expired := newPairValid(t, "localhost", time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
	m.put(t, expired.certPEM, expired.keyPEM, 0o600)
	_, code, stdout, stderr = validateOn(t, &testDatabase{}, file, "-database")
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "no problem found, and the service can start")
	assert.Contains(t, stderr, logCertificateExpired)

	m.put(t, first.certPEM, first.keyPEM, 0o644)
	db := &testDatabase{}
	path, code, stdout, stderr := validateOn(t, db, file, "-database")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, path+": the file has no problem, and the service can't start with it: server.tls.key_file: ")
	assert.Contains(t, stderr, "which lets other users read it")
	assert.Empty(t, db.dsn, "the database was opened")
}

func TestValidateReportsAServiceThatCantStart(t *testing.T) {
	dir := secretFiles(t)
	writeServiceKey(t, dir, "bhsvc_"+masterSecret[1:])
	for name, tc := range map[string]struct {
		db      testDatabase
		changes map[string]string
		want    string
	}{
		"no database":       {testDatabase{openErr: errors.New("connection refused for the-dsn")}, nil, "connection refused"},
		"no tables":         {testDatabase{empty: true}, nil, `the database needs a migration. It lacks: table `},
		"no master secret":  {testDatabase{}, map[string]string{"secrets": "{dir: " + dir + "/nowhere}"}, "nowhere"},
		"a service's key":   {testDatabase{}, map[string]string{"services": servicesSection(dir)}, `BootConfig.Services["orders"]: `},
		"no mail sender":    {testDatabase{}, map[string]string{"mail": ""}, "no mail sender is configured"},
		"it fails to close": {testDatabase{closeErr: errors.New("the pool is stuck")}, nil, "close the database: the pool is stuck"},
	} {
		t.Run(name, func(t *testing.T) {
			path, code, stdout, stderr := validateOn(t, &tc.db, startFile(dir, "https://m.example.com", tc.changes), "-database")
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, path+": the file has no problem, and the service can't start with it: ")
			assert.Contains(t, stderr, tc.want)
			assert.NotContains(t, stderr, "the-dsn")
			assert.NotContains(t, stderr, masterSecret[1:])
		})
	}
}
