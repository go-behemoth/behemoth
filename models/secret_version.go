package models

import (
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/schema"
)

// Canonical names of the secret_versions table and its columns.
const (
	SecretVersionTable = "secret_versions"

	SecretVersionVersion    = "version"
	SecretVersionRecordedAt = "recorded_at"
	SecretVersionRetiredAt  = "retired_at"
)

var secretVersionColumns = columnSet(SecretVersionVersion, SecretVersionRecordedAt, SecretVersionRetiredAt)

// SecretVersion records a version of the master secret that a process of
// the application held. Values sealed, hashed, or signed under a version
// depend on it until it retires (ADR-0016), so a version without RetiredAt
// has to stay in the secret source. The table is on unless
// PrepareConfig.SkipSecretVersions is set.
type SecretVersion struct {
	Version int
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
		SecretVersionVersion:    v.Version,
		SecretVersionRecordedAt: v.RecordedAt,
		SecretVersionRetiredAt:  nullIfNil(v.RetiredAt),
	}, nil
}

func (v *SecretVersion) FromMap(m map[string]any) error {
	v.Version = intOf(m[SecretVersionVersion])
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
			{Name: SecretVersionRecordedAt, Type: schema.ColTypeTimestamp},
			{Name: SecretVersionRetiredAt, Type: schema.ColTypeTimestamp, Nullable: true},
		},
	}
}
