package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
)

// The values of -secrets: where a replica reads the master secrets, in a
// scenario that passes RotatesSecrets. In any other, they are among the replica's
// settings and never change.
const (
	secretsManager = "manager" // from a fake secret manager, over HTTP
	secretsFiles   = "files"   // from files, as Kubernetes mounts them
)

// secretsURL is the address of the fake secret manager. The path is the number of
// the replica that asks.
const secretsURL = "https://secrets.lab.test"

// secretsInterval is how often a replica reads the master secrets again.
const secretsInterval = 100 * time.Millisecond

// managerLimit is how long a replica waits for the secret manager.
const managerLimit = 2 * time.Second

// RotatesSecrets makes each replica read the master secrets from what -secrets
// names, at its start and ten times a second. A scenario that calls Secrets passes
// it to Run.
func RotatesSecrets(c *combination) { c.rotates = true }

// NeedsSecretManager is RotatesSecrets with the fake secret manager, whatever
// -secrets says. A scenario that calls SecretManager passes it to Run.
func NeedsSecretManager(c *combination) { c.rotates, c.secrets = true, secretsManager }

// masterSecrets is what a source of the master secrets holds at one moment.
type masterSecrets struct {
	Secrets map[int]string `json:"secrets"` // by version
	Current int            `json:"current"`
}

// secretKeeper holds the master secrets of a run, and gives them to the replicas
// through the fake secret manager or through files.
type secretKeeper struct {
	folder string // which holds a folder of files for each replica, or empty for the manager

	mu     sync.Mutex
	now    masterSecrets
	given  []masterSecrets // what each replica reads
	behind map[int]bool    // the replicas that get no changes, from HoldBack until CatchUp
}

func newSecretKeeper(first masterSecrets, replicas int, folder string) (*secretKeeper, error) {
	k := &secretKeeper{folder: folder, now: first, given: make([]masterSecrets, replicas), behind: map[int]bool{}}
	for n := range replicas {
		if folder != "" {
			if err := os.Mkdir(k.at(n+1), 0o755); err != nil {
				return nil, err
			}
		}
	}
	return k, k.change(func(*masterSecrets) {})
}

// at returns where replica n reads the master secrets: a folder, or a URL of the
// secret manager.
func (k *secretKeeper) at(n int) string {
	if k.folder != "" {
		return filepath.Join(k.folder, strconv.Itoa(n))
	}
	return secretsURL + "/" + strconv.Itoa(n)
}

// change changes the master secrets, and gives them to each replica that isn't
// behind.
func (k *secretKeeper) change(do func(now *masterSecrets)) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	next := masterSecrets{Secrets: maps.Clone(k.now.Secrets), Current: k.now.Current}
	do(&next)
	k.now = next
	for i := range k.given {
		if k.behind[i+1] {
			continue
		}
		k.given[i] = next
		if k.folder != "" {
			if err := mount(k.at(i+1), next); err != nil {
				return err
			}
		}
	}
	return nil
}

// lacks reports whether HoldBack has kept version from replica n.
func (k *secretKeeper) lacks(n, version int) bool {
	return k.givenTo(n).Secrets[version] == ""
}

// givenTo returns what replica n reads.
func (k *secretKeeper) givenTo(n int) masterSecrets {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.given[n-1]
}

// serve answers a request to the secret manager.
func (k *secretKeeper) serve(w http.ResponseWriter, r *http.Request) error {
	n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
	if err != nil || n < 1 || n > len(k.given) {
		return errors.New("the secret manager knows no such replica")
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(k.givenTo(n))
}

// currentFile is the name of the file with the current version, which
// secretsource.Dir reads.
const currentFile = "current"

// mount writes held to folder as the kubelet writes a Secret. The files are in a
// new folder. ..data is a link to it, which moves in one step, and each name is a
// link into ..data.
func mount(folder string, held masterSecrets) error {
	files := map[string]string{currentFile: strconv.Itoa(held.Current)}
	for version, secret := range held.Secrets {
		files[strconv.Itoa(version)] = secret
	}
	data, err := os.MkdirTemp(folder, "..mounted-")
	if err != nil {
		return err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(data, name), []byte(content), 0o440); err != nil {
			return err
		}
	}
	link, moving := filepath.Join(folder, "..data"), filepath.Join(folder, "..data_tmp")
	before, _ := os.Readlink(link) // nothing the first time
	if err := os.Symlink(filepath.Base(data), moving); err != nil {
		return err
	}
	if err := os.Rename(moving, link); err != nil {
		return err
	}
	for name := range files {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(folder, name)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasPrefix(name, "..") && files[name] == "" {
			if err := os.Remove(filepath.Join(folder, name)); err != nil {
				return err
			}
		}
	}
	if before == "" {
		return nil
	}
	return os.RemoveAll(filepath.Join(folder, before))
}

// secretSource returns the source that a replica reads the master secrets from. at
// is a folder or a URL, as in secretKeeper.at, and send carries a request.
func secretSource(at string, send http.RoundTripper) crypto.SecretSource {
	if strings.HasPrefix(at, "https://") {
		return crypto.NewPollingWatcher(managerClient{at, &http.Client{Transport: send, Timeout: managerLimit}}, secretsInterval, nil)
	}
	return secretsource.Dir{Path: at, Interval: secretsInterval}
}

// managerClient reads the master secrets from the fake secret manager, as an
// application's own source reads them from a real one.
type managerClient struct {
	url  string
	http *http.Client
}

// Load implements crypto.SecretSource.
func (m managerClient) Load(ctx context.Context) (map[int]string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		return nil, 0, err
	}
	res, err := m.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil, 0, fmt.Errorf("the secret manager answered %d", res.StatusCode)
	}
	var held masterSecrets
	if err := json.NewDecoder(res.Body).Decode(&held); err != nil {
		return nil, 0, errors.New("the secret manager's answer is no JSON") // the error could quote it
	}
	return held.Secrets, held.Current, nil
}

// SecretManager returns the fake secret manager, to make it fail. At("/2") limits a
// fault to the requests of replica 2. Pass NeedsSecretManager to Run.
func (l *Lab) SecretManager() Service {
	l.Helper()
	if l.secrets == nil || l.secrets.folder != "" {
		l.Fatal("lab: there is no secret manager: pass NeedsSecretManager to Run")
	}
	return Service{l, "the secret manager", placeOf(secretsURL)}
}

// Secrets rotates the master secret of the system. docs/api/secrets.md describes
// the steps: Add a version, Await it on every replica, Use it, and Await that.
type Secrets struct{ l *Lab }

// Secrets returns the master secrets of the system, which start with version 1.
// Pass RotatesSecrets to Run.
func (l *Lab) Secrets() Secrets {
	l.Helper()
	if l.secrets == nil {
		l.Fatal("lab: the master secrets don't change: pass RotatesSecrets to Run")
	}
	return Secrets{l}
}

// Add adds a version with a new secret, and returns its number. The current
// version stays.
func (s Secrets) Add() (version int) {
	s.l.Helper()
	secret := masterSecret()
	s.change("gets another version", func(now *masterSecrets) {
		version = slices.Max(slices.Collect(maps.Keys(now.Secrets))) + 1
		now.Secrets[version] = secret
	})
	s.l.record.secret(secret, fmt.Sprintf("version %d of the master secret", version))
	return version
}

// Use makes version the current one. When HoldBack has kept that version from a
// replica, the replica can't check what the others make with it. This is a fault,
// so requests to the replica may fail until Restore.
func (s Secrets) Use(version int) {
	s.l.Helper()
	s.mustExist(version)
	for i := range s.l.replicas {
		if s.l.secrets.lacks(i+1, version) {
			s.l.breaks(fmt.Sprintf("replica %d lacks version %d of the master secret", i+1, version))
		}
	}
	s.change(fmt.Sprintf("has version %d as the current one", version), func(now *masterSecrets) { now.Current = version })
}

// Remove removes version, and returns a function that puts it back. A replica that
// runs keeps the version until Restart.
func (s Secrets) Remove(version int) (putBack func()) {
	s.l.Helper()
	s.mustExist(version)
	var secret string
	s.change(fmt.Sprintf("loses version %d", version), func(now *masterSecrets) {
		secret = now.Secrets[version]
		delete(now.Secrets, version)
	})
	return func() {
		s.l.Helper()
		s.change(fmt.Sprintf("gets version %d back", version), func(now *masterSecrets) { now.Secrets[version] = secret })
	}
}

// HoldBack keeps later changes from replica n, until CatchUp or Restore. In a
// deployment, the replicas don't learn of a change at the same time either.
func (s Secrets) HoldBack(n int) {
	s.l.Helper()
	s.l.replica(n)
	s.l.secrets.mu.Lock()
	s.l.secrets.behind[n] = true
	s.l.secrets.mu.Unlock()
	s.l.timeline.note("replica %d gets no changes of the master secret", n)
}

// CatchUp gives every replica the newest state.
func (s Secrets) CatchUp() {
	s.l.Helper()
	s.l.secrets.mu.Lock()
	clear(s.l.secrets.behind)
	s.l.secrets.mu.Unlock()
	s.change("reaches every replica", func(*masterSecrets) {})
}

// mustExist ends the test unless there is such a version. A replica refuses a
// current version that it has no secret for.
func (s Secrets) mustExist(version int) {
	s.l.Helper()
	s.l.secrets.mu.Lock()
	defer s.l.secrets.mu.Unlock()
	if s.l.secrets.now.Secrets[version] == "" {
		s.l.Fatalf("lab: there is no version %d of the master secret", version)
	}
}

func (s Secrets) change(what string, do func(now *masterSecrets)) {
	s.l.Helper()
	s.l.timeline.note("the master secret %s", what)
	if err := s.l.secrets.change(do); err != nil {
		s.l.Fatal(err)
	}
}

// Await waits until each replica holds the versions that it is given, and uses the
// current one. Replicas that HoldBack names are given older ones. The test ends when
// that takes longer than 10 seconds.
func (s Secrets) Await() {
	s.l.Helper()
	for i, replica := range s.l.replicas {
		if replica.away.Load() {
			continue
		}
		given := s.l.secrets.givenTo(i + 1)
		err := succeeds(time.Now(), s.l.recoveryLimit, func() error {
			held, err := replica.call(s.l.Context(), controlSecrets, controlRequest{})
			if err != nil {
				return err
			}
			for version := range given.Secrets {
				if !slices.Contains(held.Versions, version) {
					return fmt.Errorf("it holds the versions %v of the master secret, and version %d is missing", held.Versions, version)
				}
			}
			if held.Current != given.Current {
				return fmt.Errorf("it uses version %d of the master secret, and version %d is the current one", held.Current, given.Current)
			}
			return nil
		})
		if err != nil {
			s.l.Fatalf("%s: %v", replica.name, err)
		}
	}
}
