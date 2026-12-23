package auth

import (
	"strings"
	"sync"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testKey returns a value in the form of a service key, with digit repeated
// after the prefix. It is a valid key when digit is a lowercase hex digit.
func testKey(digit string) string {
	return core.ServiceKeyPrefix + strings.Repeat(digit, 64)
}

// setKeys gives a service its keys through k.Set, which has to accept them, and
// returns whether they changed.
func setKeys(t *testing.T, k *ServiceKeys, name string, permissions []core.Permission, keys []string) (changed bool) {
	t.Helper()
	changed, err := k.Set(name, permissions, keys)
	require.NoError(t, err)
	return changed
}

// A service is found by each of its keys, and Set replaces what it had.
func TestServiceKeysSet(t *testing.T) {
	k := NewServiceKeys()
	setKeys(t, k, "orders", []core.Permission{"user:read"}, []string{testKey("a"), testKey("b")})
	setKeys(t, k, "billing", []core.Permission{"user:delete"}, []string{testKey("c")})

	for _, digit := range []string{"a", "b"} {
		s, ok := k.lookup(testKey(digit))
		require.True(t, ok, digit)
		assert.Equal(t, service{name: "orders", permissions: []string{"user:read"}}, s)
	}
	_, ok := k.lookup(testKey("d"))
	assert.False(t, ok, "a key of no service")

	setKeys(t, k, "orders", []core.Permission{"user:create"}, []string{testKey("b"), testKey("d")})
	_, ok = k.lookup(testKey("a"))
	assert.False(t, ok, "the key that was left out stops working")
	for _, digit := range []string{"b", "d"} {
		s, ok := k.lookup(testKey(digit))
		require.True(t, ok, digit)
		assert.Equal(t, []string{"user:create"}, s.permissions, digit)
	}
	s, ok := k.lookup(testKey("c"))
	require.True(t, ok, "the other service keeps its key")
	assert.Equal(t, "billing", s.name)

	_, ok = (*ServiceKeys)(nil).lookup(testKey("a"))
	assert.False(t, ok, "a nil set has no key")
}

// Set reports a change of the keys or of the permissions. The same keys again,
// in any order and with one twice, are no change.
func TestServiceKeysSetReportsAChange(t *testing.T) {
	k := NewServiceKeys()
	read, write := []core.Permission{"user:read"}, []core.Permission{"user:write"}
	a, b, c := testKey("a"), testKey("b"), testKey("c")
	for _, step := range []struct {
		name        string
		permissions []core.Permission
		keys        []string
		want        bool
	}{
		{"the first keys", read, []string{a, b}, true},
		{"the same again", read, []string{b, a, a}, false},
		{"one added", read, []string{a, b, c}, true},
		{"one removed", read, []string{b, c}, true},
		{"one replaced", read, []string{b, a}, true},
		{"other permissions", write, []string{a, b}, true},
	} {
		assert.Equal(t, step.want, setKeys(t, k, "orders", step.permissions, step.keys), step.name)
	}
	assert.True(t, setKeys(t, k, "billing", nil, []string{c}), "another service's first key")
	assert.False(t, setKeys(t, k, "orders", write, []string{a, b}), "another service's keys are no change")
}

// A refused Set changes nothing, and its error holds no key.
func TestServiceKeysSetRefuses(t *testing.T) {
	k := NewServiceKeys()
	setKeys(t, k, "orders", nil, []string{testKey("a")})
	setKeys(t, k, "billing", nil, []string{testKey("c")})

	for name, tc := range map[string]struct {
		keys []string
		want string
	}{
		"no key":                 {nil, `service "orders" has no key`},
		"a key without a prefix": {[]string{strings.Repeat("e", 70)}, `a key of service "orders"`},
		"a key that isn't hex":   {[]string{testKey("b"), testKey("z")}, `a key of service "orders"`},
		"a key in capitals":      {[]string{testKey("E")}, `a key of service "orders"`},
		"a truncated key":        {[]string{testKey("e")[:69]}, `a key of service "orders"`},
		"a key with a newline":   {[]string{testKey("e") + "\n"}, `a key of service "orders"`},
		"another service's key":  {[]string{testKey("b"), testKey("c")}, `services "billing" and "orders" have the same key`},
	} {
		t.Run(name, func(t *testing.T) {
			changed, err := k.Set("orders", nil, tc.keys)
			assert.False(t, changed)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			for _, key := range tc.keys {
				assert.NotContains(t, err.Error(), strings.TrimPrefix(strings.TrimSpace(key), core.ServiceKeyPrefix))
			}
			s, ok := k.lookup(testKey("a"))
			assert.True(t, ok && s.name == "orders", "the service keeps the key it had")
			_, ok = k.lookup(testKey("b"))
			assert.False(t, ok, "no key of a refused Set works")
			s, _ = k.lookup(testKey("c"))
			assert.Equal(t, "billing", s.name)
		})
	}
}

// Keys are replaced while calls look them up. The key that stays works
// throughout. The race detector checks the rest.
func TestServiceKeysAreSafeForConcurrentUse(t *testing.T) {
	k := NewServiceKeys()
	setKeys(t, k, "orders", nil, []string{testKey("a")})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				_, ok := k.lookup(testKey("a"))
				assert.True(t, ok)
			}
		})
	}
	for range 200 {
		setKeys(t, k, "orders", nil, []string{testKey("a"), testKey("b")})
		setKeys(t, k, "orders", nil, []string{testKey("a")})
	}
	wg.Wait()
}
