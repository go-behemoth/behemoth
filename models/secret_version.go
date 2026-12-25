package models

import (
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/schema"
)

// Canonical names of the secret_versions table and its columns.
const (
	SecretVersionTable = "secret_versions"

	SecretVersionVersion     = "version"
	SecretVersionFingerprint = "fingerprint"
	SecretVersionRecordedAt  = "recorded_at"
	SecretVersionRetiredAt   = "retired_at"
)

var secretVersionColumns = columnSet(SecretVersionVersion, SecretVersionFingerprint, SecretVersionRecordedAt,
	SecretVersionRetiredAt)

// SecretVersion records a version of the master secret that a process of
// the application held. Values sealed, hashed, or signed under a version
// depend on it until it retires (ADR-0016), so a version without RetiredAt
// has to stay in the secret source. The table is on unless
// PrepareConfig.SkipSecretVersions is set.
type SecretVersion struct {
	Version int
	// Fingerprint identifies the version's secret without revealing it
	// (crypto.SecretFingerprint), so that Boot can refuse to start with a
	// different secret under the same number. It is empty, stored as NULL, for a version
	// recorded by a process that didn't hold it, such as one retired after
	// its secret was lost.
	Fingerprint string
	// RecordedAt is when a process first recorded the version.
	RecordedAt time.Time
	// RetiredAt is when the version retired, or nil.
	RetiredAt *time.Time
}

func (v *SecretVersion) SchemaName() string     { return SecretVersionTable }
func (v *SecretVersion) PrimaryKeyName() string { return SecretVersionVersion }
func (v *SecretVersion) PrimaryKeyField() any   { return v.Version }
func (v *SecretVersion) New() behemoth.Model    { return &SecretVersion{} }

func (v *SecretVersion) ToMap() (map[string]any, error) {
	return map[string]any{
		SecretVersionVersion:     v.Version,
		SecretVersionFingerprint: nullIfEmpty(v.Fingerprint),
		SecretVersionRecordedAt:  v.RecordedAt,
		SecretVersionRetiredAt:   nullIfNil(v.RetiredAt),
	}, nil
}

func (v *SecretVersion) FromMap(m map[string]any) error {
	v.Version = intOf(m[SecretVersionVersion])
	v.Fingerprint, _ = m[SecretVersionFingerprint].(string)
	v.RecordedAt, _ = m[SecretVersionRecordedAt].(time.Time)
	v.RetiredAt = nil
	if t, ok := m[SecretVersionRetiredAt].(time.Time); ok {
		v.RetiredAt = &t
	}
	return nil
}

// SecretVersionTableSchema declares secret_versions, with a row per version
// of the master secret. The version is the primary key, and isn't generated:
// it is the number the secret source gives the version.
func SecretVersionTableSchema() schema.Table {
	return schema.Table{
		Name: SecretVersionTable,
		Columns: []schema.Column{
			{Name: SecretVersionVersion, Type: schema.ColTypeInteger, PrimaryKey: true},
			{Name: SecretVersionFingerprint, Type: schema.ColTypeString, Length: 64, Nullable: true},
			{Name: SecretVersionRecordedAt, Type: schema.ColTypeTimestamp},
			{Name: SecretVersionRetiredAt, Type: schema.ColTypeTimestamp, Nullable: true},
		},
	}
}
