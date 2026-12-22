package utils

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

func LookupHashOf(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func GenerateUUID() string {
	return uuid.New().String()
}

func GenerateSQLPlaceholders(begin, end int) string {
	if end < begin {
		return "()"
	}

	var b strings.Builder
	b.WriteString("(")
	for i := begin; i <= end; i++ {
		b.WriteString(fmt.Sprintf("$%d", i))
		if i < end {
			b.WriteString(", ")
		}
	}
	b.WriteString(")")
	return b.String()
}

func GenerateSQLSETClause(fields []string) string {

	var b strings.Builder
	for i, field := range fields {
		b.WriteString(fmt.Sprintf("%s = $%d", field, i+1))
		if i < len(fields)-1 {
			b.WriteString(", ")
		} else {
			b.WriteString(" ")
		}
	}

	return b.String()
}

var emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,}$`)

// IsValidEmail reports whether email looks like an address: a local part, an
// "@" and a domain with a top-level label. It checks the shape only, not that
// the mailbox exists. Plugins that accept an email use it as their default
// check (for example emailpassword.Options.ValidateEmail).
func IsValidEmail(email string) bool {
	return emailRegex.MatchString(email)
}

func MapToSlice[T comparable, U any](m map[T]U) ([]T, []U) {
	keys := make([]T, 0, len(m))
	values := make([]U, 0, len(m))

	for k, v := range m {
		keys = append(keys, k)
		values = append(values, v)
	}

	return keys, values
}
