// Package schema holds the definitions every part of behemoth shares when it
// talks about database tables: the shapes plugins and applications declare,
// and the Registry they declare them into.
//
// It sits below the types package so PluginInitContext can carry a Registry.
// It must never import github.com/go-behemoth/behemoth/core — that would
// reintroduce the cycle this package exists to break. Migration planning,
// operations and running stay in migration.
package schema

type ColumnType string

const (
	ColTypeString    ColumnType = "string"
	ColTypeInteger   ColumnType = "int"
	ColTypeReal      ColumnType = "real"
	ColTypeNumeric   ColumnType = "numeric"
	ColTypeBigInt    ColumnType = "bigint"
	ColTypeText      ColumnType = "text"
	ColTypeUuid      ColumnType = "uuid"
	ColTypeBlob      ColumnType = "blob"
	ColTypeJson      ColumnType = "json"
	ColTypeDateTime  ColumnType = "datetime"
	ColTypeTimestamp ColumnType = "timestamp"
	ColTypeBoolean   ColumnType = "bool"
	ColTypeBytes     ColumnType = "bytes"
)

type Table struct {
	Name         string
	PhysicalName string
	Columns      []Column
	Indexes      []Index
	ForeignKeys  []ForeignKey
	Owner        string // plugin name: injected by the owner-scoped registry each declarer receives
}

type Column struct {
	Name         string
	PhysicalName string
	Type         ColumnType
	Length       int
	Nullable     bool
	Unique       bool
	PrimaryKey   bool

	Default any
	AutoInc bool

	// Public says the column may be sent to a client: a route that returns
	// the row includes it ([PublicView]). The default is private, for a
	// table's own columns and for columns contributed to it alike, so a
	// column reaches a client only because its declarer said so.
	//
	// It is about responses only. Hook handlers, the store and the plugin
	// that owns the column see every column. It is not a property of the
	// database either, so it is left out of schema snapshots and migration
	// files, and changing it plans no migration.
	Public bool `json:"-"`

	// ConflictCode is, for a column declared Unique, the code of the
	// conflict error (409) a write gets when another row holds the value:
	// "username_taken". Empty means the column's name followed by
	// "_taken". The store answers with it whichever flow wrote the row, so
	// a value taken by a concurrent write gets the same code as one a
	// flow's check found taken. Like Public, it is not a property of the
	// database, and changing it plans no migration.
	ConflictCode string `json:"-"`

	// optional per-db overrides
	Overrides map[string]ColumnOverride
}

type Index struct {
	Name    string
	Columns []string
	Unique  bool
}

// ForeignKeyAction says what happens to a row when the row it refers to is
// deleted.
type ForeignKeyAction string

const (
	// FKCascade deletes the row too.
	FKCascade ForeignKeyAction = "cascade"
	// FKRestrict refuses the delete. An empty ForeignKeyAction means the same.
	FKRestrict ForeignKeyAction = "restrict"
	// FKSetNull sets the row's foreign key columns to NULL.
	FKSetNull ForeignKeyAction = "set_null"
)

type ForeignKey struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
	OnDelete   ForeignKeyAction // empty = FKRestrict
}

// ColumnOverride is used to override the default column property interpretations for a specific database.
//
// For eg. If a column has UUID type, the SQLite interpretation can be overriden to have type Text instead of the default BLOB,
//
//	ColumnOverride{
//		Type: Text,
//	}
type ColumnOverride struct {
	Type    ColumnType
	Default string
	AutoInc *bool
}

type ColumnContribution struct {
	Table  string
	Column Column
	Owner  string // injected
}

type IndexContribution struct {
	Table string
	Index Index
	Owner string
}

type ForeignKeyContribution struct {
	Table      string
	ForeignKey ForeignKey
	Owner      string
}
