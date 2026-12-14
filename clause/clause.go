package clause

type Operator string

const (
	OpEqual       Operator = "eq"
	OpNotEqual    Operator = "ne"
	OpGreaterThan Operator = "gt"
	OpGreaterEq   Operator = "ge"
	OpLessThan    Operator = "lt"
	OpLessEq      Operator = "le"
	OpIn          Operator = "in"
	OpNotIn       Operator = "nin"

	// OpContains, OpStartsWith, and OpEndsWith are the match operators.
	// They match a string field that contains Value, starts with it, or ends
	// with it. Every adapter takes Value literally: no character in it is a
	// wildcard or pattern syntax, so a "%" or a "$" matches only itself.
	// Whether letter case counts depends on the database and the column's
	// collation.
	OpContains   Operator = "contains"
	OpStartsWith Operator = "starts_with"
	OpEndsWith   Operator = "ends_with"

	OpIsNull  Operator = "null"
	OpNotNull Operator = "not_null"
)

type Condition struct {
	Field    string
	Operator Operator
	Value    any
}

type Logic string

const (
	OpAnd Logic = "AND"
	OpOr  Logic = "OR"
)

type Expression struct {
	Logic      Logic
	Conditions []Condition
	Children   []*Expression
}
