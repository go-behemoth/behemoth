package testutils

import (
	"fmt"
	"strconv"
	"time"

	"github.com/go-behemoth/behemoth"
)

type TestUser struct {
	ID       string
	Email    string
	Username string
}

var TestUserSchema = `
CREATE TABLE users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL,
	username TEXT UNIQUE NOT NULL
);
`

var TestMySQLUserSchema = `
CREATE TABLE users (
    id CHAR(36) PRIMARY KEY,
    email VARCHAR(255) NOT NULL,
    username VARCHAR(255) NOT NULL UNIQUE
);
`

var TestMSSQLServerUserSchema = `
CREATE TABLE users (
    id VARCHAR(36) PRIMARY KEY,
    email VARCHAR(255) NOT NULL,
    username VARCHAR(255) NOT NULL UNIQUE
);
`

func (u *TestUser) SchemaName() string {
	return "users"
}

func (u *TestUser) PrimaryKeyField() any {
	return u.ID
}

func (u *TestUser) PrimaryKeyName() string {
	return "id"
}

func (u *TestUser) GetID() string {
	return u.ID
}

func (u *TestUser) GetEmail() string {
	return u.Email
}

func (u *TestUser) GetUsername() string {
	return u.Username
}

func (u *TestUser) GetPasswordHash() string {
	return ""
}

func (u *TestUser) New() behemoth.Model {
	return &TestUser{}
}

func (u *TestUser) ToMap() (map[string]any, error) {
	return map[string]any{
		"id":       u.ID,
		"email":    u.Email,
		"username": u.Username,
	}, nil
}

func (u *TestUser) FromMap(data map[string]any) error {
	toString := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case []byte:
			return string(x)
		default:
			return ""
		}
	}

	u.ID = toString(data["id"])
	u.Email = toString(data["email"])
	u.Username = toString(data["username"])

	return nil
}

func NewTestUser(id string) *TestUser {
	t := strconv.FormatInt(time.Now().UnixNano(), 10)

	return &TestUser{
		ID:       id,
		Email:    fmt.Sprintf("user%s@example.com", id),
		Username: t,
	}
}

func NewTestUserMap(id int) behemoth.M {
	return behemoth.M{
		"id":       strconv.Itoa(id),
		"email":    fmt.Sprintf("user%d@example.com", id),
		"username": fmt.Sprintf("user%d", id),
	}
}

type GormTestUser struct {
	// bun.BaseModel `bun:"table:users"`

	ID       string // `gorm:"primaryKey" bun:",pk,unique"`
	Email    string // `gorm:"not null" bun:",notnull"`
	Username string // `gorm:"unique;not null" bun:",unique,notnull"`
}

func (u *GormTestUser) SchemaName() string {
	return "users"
}

func (u *GormTestUser) TableName() string {
	return "users"
}

func (u *GormTestUser) PrimaryKeyField() any {
	return u.ID
}

func (u *GormTestUser) PrimaryKeyName() string {
	return "id"
}

func (u *GormTestUser) GetID() string {
	return u.ID
}

func (u *GormTestUser) GetEmail() string {
	return u.Email
}

func (u *GormTestUser) GetUsername() string {
	return u.Username
}

func (u *GormTestUser) GetPasswordHash() string {
	return ""
}

func (u *GormTestUser) New() behemoth.Model {
	return &GormTestUser{}
}

func (u *GormTestUser) ToMap() (map[string]any, error) {
	return map[string]any{
		"id":       u.ID,
		"email":    u.Email,
		"username": u.Username,
	}, nil
}

func (u *GormTestUser) FromMap(data map[string]any) error {
	// Lenient like TestUser: a partial select (QueryOptions.Select) leaves
	// the other fields empty.
	toString := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case []byte:
			return string(x)
		default:
			return ""
		}
	}
	u.ID = toString(data["id"])
	u.Email = toString(data["email"])
	u.Username = toString(data["username"])
	return nil
}

func NewGormTestUser(id string) *GormTestUser {
	return &GormTestUser{
		ID:       id,
		Email:    fmt.Sprintf("user%s@example.com", id),
		Username: fmt.Sprintf("user%s", id),
	}
}

// AuditLogSQLiteSchema is the audit_log table models.AuditLog maps to, for
// tests that create their tables by hand. Boot records audit events to it
// by default, and writes to users fail without it.
var AuditLogSQLiteSchema = `
CREATE TABLE audit_log (
	id TEXT PRIMARY KEY, event_type TEXT NOT NULL, outcome TEXT NOT NULL, actor_type TEXT NOT NULL,
	actor_id TEXT, delegate_type TEXT, delegate_id TEXT, subject_type TEXT, subject_id TEXT, session_id TEXT, request_id TEXT,
	ip_address TEXT, user_agent TEXT, metadata TEXT, created_at TIMESTAMP NOT NULL);`

// SecretVersionsSQLiteSchema is the secret_versions table
// models.SecretVersion maps to, for tests that create their tables by hand
// and boot over them. Boot records the versions of the master secret to it,
// and fails without it unless PrepareConfig.SkipSecretVersions is set.
var SecretVersionsSQLiteSchema = `
CREATE TABLE secret_versions (version INTEGER PRIMARY KEY, fingerprint VARCHAR(64), recorded_at TIMESTAMP NOT NULL, retired_at TIMESTAMP);`
