// Package mongo provides MongoAdapter, a behemoth.Database backed by MongoDB.
// It lives in its own module, like the gorm and bun adapters, so the core
// module does not depend on the MongoDB driver.
package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/storage/adapters"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsoncodec"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoAdapter implements behemoth.Database for MongoDB.
//
// Models are addressed by canonical names; collection names and document
// field names go through Resolver first. Unlike the SQL adapters — which read
// rows back by column position — stored documents come back keyed by their
// physical field names, so reads map those keys back to canonical ones before
// FromMap. A nil Resolver maps every name to itself.
//
// There is no "missing table" condition: querying a collection that doesn't
// exist simply returns no documents. A missing index is silent in the same
// way, and without a unique index MongoDB stores duplicates. No migration
// driver exists for MongoDB, so the application creates the declared indexes
// with EnsureIndexes before Boot, and Boot refuses to start without the
// unique ones (CheckIndexes); see indexes.go.
//
// The adapter needs a replica set or a sharded cluster. Transaction uses
// MongoDB transactions, which a standalone server does not have, and the
// store runs every write to a table with data hooks (users) in one. A
// single-node replica set is enough. CheckTransactions reports a standalone
// server, and Boot calls it.
type MongoAdapter struct {
	db       *mongo.Database
	Resolver behemoth.SchemaResolver
}

// NewMongoAdapter returns an adapter for the dbName database of client.
// resolver maps canonical names to physical ones; nil uses them as-is.
//
// The adapter opens its own handle on the database with the registry from
// newRegistry. A registry set on client is not used for the adapter's reads
// and writes; the application's own use of client is not affected.
func NewMongoAdapter(client *mongo.Client, dbName string, resolver behemoth.SchemaResolver) *MongoAdapter {
	return &MongoAdapter{
		db:       client.Database(dbName, options.Database().SetRegistry(newRegistry())),
		Resolver: resolver,
	}
}

// newRegistry returns the BSON registry the adapter decodes with. It is the
// driver's default plus two rules for values read into an untyped value: a
// BSON date becomes a time.Time, in UTC, and a 32-bit integer becomes an
// int64.
//
// Reads decode a document into a map[string]any and hand it to the model's
// FromMap, which asserts Go types. By default the driver puts its own types
// into such a map, and a primitive.DateTime fails the time.Time assertion, so
// every timestamp read back as zero. Integers have the same problem: the
// driver stores a Go int as a 32-bit integer when the value fits and reads
// it back as int32, while models assert int64, the type the SQL adapters
// hand them. A session's key version read back as zero that way. The rules
// apply wherever the driver decodes, nested documents and arrays included,
// so no read path converts values itself.
//
// Other BSON types still arrive as driver types: a nested document as
// primitive.M (declared as a named type, so a "case map[string]any" does not
// match it), an array as primitive.A, binary data as primitive.Binary, an
// ObjectID as primitive.ObjectID. Behemoth's models store none of them. A
// model that does needs another RegisterTypeMapEntry here; see
// docs/internal/database/adapters/mongo.md.
func newRegistry() *bsoncodec.Registry {
	registry := bson.NewRegistry()
	registry.RegisterTypeMapEntry(bson.TypeDateTime, reflect.TypeFor[time.Time]())
	registry.RegisterTypeMapEntry(bson.TypeInt32, reflect.TypeFor[int64]())
	return registry
}

var _ behemoth.TransactionChecker = (*MongoAdapter)(nil)

// CheckTransactions implements behemoth.TransactionChecker. It asks the
// server what it is (the hello command) and returns a configuration error
// for a standalone server. A replica set member reports its set name and a
// sharded cluster's router (mongos) reports msg "isdbgrid"; both have
// transactions. An error reaching the server is returned as it is.
func (mdb *MongoAdapter) CheckTransactions(ctx context.Context) error {
	var hello struct {
		SetName string `bson:"setName"`
		Msg     string `bson:"msg"`
	}
	if err := mdb.db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return fmt.Errorf("MongoAdapter.CheckTransactions: hello command failed: %w", err)
	}
	if hello.SetName == "" && hello.Msg != "isdbgrid" {
		return errs.NewConfigurationError("MongoAdapter.CheckTransactions",
			"the MongoDB server is a standalone instance, which has no transactions; "+
				"run it as a replica set (a single node is enough: start mongod with --replSet and run rs.initiate()) or use a sharded cluster", nil)
	}
	return nil
}

func (mdb *MongoAdapter) names() behemoth.SchemaResolver {
	return adapters.ResolverOrIdentity(mdb.Resolver)
}

func (mdb *MongoAdapter) collection(m behemoth.Model) *mongo.Collection {
	return mdb.db.Collection(adapters.PhysicalTable(mdb.names(), m))
}

// filter renders expr with its fields resolved to physical field names.
func (mdb *MongoAdapter) filter(m behemoth.Model, expr *clause.Expression) bson.M {
	return BuildMongoFilter(adapters.PhysicalExpression(mdb.names(), m, expr))
}

// byPrimaryKey matches m's own document.
func (mdb *MongoAdapter) byPrimaryKey(m behemoth.Model) bson.M {
	return bson.M{adapters.PhysicalColumn(mdb.names(), m, m.PrimaryKeyName()): m.PrimaryKeyField()}
}

// decode turns a stored document into a new model, mapping physical keys back
// to the canonical ones FromMap expects.
func (mdb *MongoAdapter) decode(m behemoth.Model, canonical map[string]string, raw map[string]any) (behemoth.Model, error) {
	model := m.New()
	if err := model.(behemoth.Serializable).FromMap(adapters.CanonicalDocument(canonical, raw)); err != nil {
		return nil, err
	}
	return model, nil
}

func (mdb *MongoAdapter) Create(ctx context.Context, m behemoth.Model) error {
	ser, ok := m.(behemoth.Serializable)
	if !ok {
		return errs.SerializableNotImplemented()
	}

	doc, err := ser.ToMap()
	if err != nil {
		return err
	}

	_, err = mdb.collection(m).InsertOne(ctx, adapters.PhysicalDocument(mdb.names(), m, doc))
	return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
}

func (mdb *MongoAdapter) FindOne(ctx context.Context, m behemoth.Model, expr clause.Expression) (behemoth.Model, error) {

	_, ok := m.(behemoth.Serializable)
	if !ok {
		return nil, errors.New("model must implement Serializable")
	}

	result := mdb.collection(m).FindOne(ctx, mdb.filter(m, &expr))
	if result.Err() != nil {
		return nil, adapters.WrapWithCaller(result.Err(), m.SchemaName(), mdb.mapErrors)
	}

	var raw map[string]any
	if err := result.Decode(&raw); err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}

	return mdb.decode(m, adapters.CanonicalFields(mdb.names(), m), raw)
}

func (mdb *MongoAdapter) FindMany(
	ctx context.Context,
	m behemoth.Model,
	expr clause.Expression,
	options *behemoth.QueryOptions,
) ([]behemoth.Model, error) {
	_, ok := m.(behemoth.Serializable)
	if !ok {
		return nil, errors.New("model must implement Serializable")
	}
	var cursor *mongo.Cursor
	var err error
	filter := mdb.filter(m, &expr)
	collection := mdb.collection(m)
	physicalOptions := mdb.physicalQueryOptions(m, options)

	if options != nil && options.Distinct {
		pipeline := buildDistinctPipeline(filter, physicalOptions)
		cursor, err = collection.Aggregate(ctx, pipeline)

	} else {
		mongoOpts := optionsToMongoFindOptions(physicalOptions)
		cursor, err = collection.Find(ctx, filter, mongoOpts)
	}

	if err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	defer cursor.Close(ctx) // only once cursor is known to be non-nil

	canonical := adapters.CanonicalFields(mdb.names(), m)
	var results []behemoth.Model
	for cursor.Next(ctx) {
		var raw map[string]any
		if err := cursor.Decode(&raw); err != nil {
			return nil, adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
		}
		model, err := mdb.decode(m, canonical, raw)
		if err != nil {
			return nil, err
		}
		results = append(results, model)
	}
	if err := cursor.Err(); err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}

	return results, nil

}

// physicalQueryOptions returns a copy of options with the sort field and the
// selected fields resolved to physical names.
func (mdb *MongoAdapter) physicalQueryOptions(m behemoth.Model, options *behemoth.QueryOptions) *behemoth.QueryOptions {
	if options == nil {
		return nil
	}
	out := *options
	if out.OrderBy.Field != "" {
		out.OrderBy.Field = adapters.PhysicalColumn(mdb.names(), m, out.OrderBy.Field)
	}
	if len(out.Select) > 0 {
		out.Select = adapters.PhysicalColumns(mdb.names(), m, out.Select)
	}
	return &out
}

func (mdb *MongoAdapter) Update(ctx context.Context, m behemoth.Model) error {
	ser, ok := m.(behemoth.Serializable)
	if !ok {
		return errs.SerializableNotImplemented()
	}

	doc, err := ser.ToMap()
	if err != nil {
		return err
	}

	update := bson.M{
		"$set": adapters.PhysicalDocument(mdb.names(), m, doc),
	}

	res, err := mdb.collection(m).UpdateOne(ctx, mdb.byPrimaryKey(m), update)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	return adapters.ExpectOneRow("Update", m, res.MatchedCount, nil)
}

func (mdb *MongoAdapter) UpdateOne(
	ctx context.Context,
	m behemoth.Model,
	expr clause.Expression,
	updates behemoth.M,
) error {
	if len(updates) == 0 {
		return nil
	}

	update := bson.M{
		"$set": adapters.PhysicalDocument(mdb.names(), m, updates),
	}

	// The filter is evaluated atomically per document, so it holds for the
	// document as written; MatchedCount gives the UpdateOne convention.
	res, err := mdb.collection(m).UpdateOne(ctx, mdb.filter(m, &expr), update)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	return adapters.ExpectOneRow("UpdateOne", m, res.MatchedCount, nil)
}

func (mdb *MongoAdapter) UpdateMany(
	ctx context.Context,
	m behemoth.Model,
	expr clause.Expression,
	updates behemoth.M,
) error {

	if len(updates) == 0 {
		return nil
	}

	_, err := mdb.collection(m).UpdateMany(
		ctx,
		mdb.filter(m, &expr),
		bson.M{
			"$set": adapters.PhysicalDocument(mdb.names(), m, updates),
		},
	)
	return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
}

func (mdb *MongoAdapter) Delete(ctx context.Context, m behemoth.Model) error {
	res, err := mdb.collection(m).DeleteOne(ctx, mdb.byPrimaryKey(m))
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	return adapters.ExpectOneRow("Delete", m, res.DeletedCount, nil)
}

func (mdb *MongoAdapter) DeleteOne(ctx context.Context, m behemoth.Model, expr clause.Expression) error {
	filter := mdb.filter(m, &expr)

	if len(filter) == 0 {
		return errs.NewValidationError(adapters.OpDeleteOne, "clause", nil)
	}
	// The filter is evaluated atomically per document.
	res, err := mdb.collection(m).DeleteOne(ctx, filter)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	return adapters.ExpectOneRow("DeleteOne", m, res.DeletedCount, nil)
}

func (mdb *MongoAdapter) DeleteMany(ctx context.Context, m behemoth.Model, expr clause.Expression) error {
	filter := mdb.filter(m, &expr)

	if len(filter) == 0 {
		return errs.NewValidationError(adapters.OpDeleteMany, "clause", nil)
	}
	_, err := mdb.collection(m).DeleteMany(ctx, filter)
	return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
}

func (mdb *MongoAdapter) DeleteAll(ctx context.Context, m behemoth.Model) error {
	_, err := mdb.collection(m).DeleteMany(ctx, bson.M{})
	return adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
}

func (mdb *MongoAdapter) Count(ctx context.Context, m behemoth.Model, expr clause.Expression) (int64, error) {
	count, err := mdb.collection(m).CountDocuments(ctx, mdb.filter(m, &expr))
	if err != nil {
		return 0, adapters.WrapWithCaller(err, m.SchemaName(), mdb.mapErrors)
	}
	return count, nil
}

// Transaction runs fn in one MongoDB transaction. The transaction travels in
// the context handed to fn, not in the adapter: fn must pass that context to
// every operation that should be part of it. The driver may run fn more than
// once, when it retries the transaction after a transient error.
//
// Called with a context that already carries a transaction (inside another
// Transaction's fn), it runs fn in that same transaction instead of starting
// an independent one, and returns fn's error for the outer call to abort on.
func (mdb *MongoAdapter) Transaction(ctx context.Context, fn behemoth.TransactionFunc) error {
	if mongo.SessionFromContext(ctx) != nil {
		_, err := fn(ctx, mdb)
		return err
	}

	// Create a new session using the Mongo Client that the database was created from
	session, err := mdb.db.Client().StartSession()
	if err != nil {
		return err
	}

	defer session.EndSession(ctx)

	_, err = session.WithTransaction(ctx, func(ctx mongo.SessionContext) (any, error) {
		return fn(ctx, mdb)
	})

	if err != nil {
		return err
	}

	return nil
}

// BuildMongoFilter renders expr as a MongoDB filter document. A nil or empty
// expression gives an empty filter, which matches every document.
func BuildMongoFilter(expr *clause.Expression) bson.M {
	if expr == nil {
		return bson.M{}
	}

	var conditions []bson.M
	if len(expr.Children) > 0 {
		for _, child := range expr.Children {
			conditions = append(conditions, BuildMongoFilter(child))
		}
	}
	for _, cond := range expr.Conditions {
		conditions = append(conditions, buildMongoCondition(cond))
	}

	if len(conditions) == 1 {
		return conditions[0]
	} else if len(conditions) > 1 {
		return bson.M{
			mapLogicalOperator(expr.Logic): conditions,
		}
	}

	return bson.M{}
}

// quoteRegex returns the value of a match operator (value) as a regular
// expression that matches it literally. regexp.QuoteMeta puts a backslash
// before each character that is special in a pattern, and MongoDB's PCRE
// reads a backslash before any of them as that character. A value that
// isn't a string is formatted with fmt.Sprint first.
func quoteRegex(value any) string {
	return regexp.QuoteMeta(fmt.Sprint(value))
}

func buildMongoCondition(cond clause.Condition) bson.M {
	switch cond.Operator {
	case clause.OpEqual:
		return bson.M{cond.Field: cond.Value}
	case clause.OpNotEqual:
		return bson.M{cond.Field: bson.M{"$ne": cond.Value}}

	case clause.OpGreaterThan:
		return bson.M{cond.Field: bson.M{"$gt": cond.Value}}

	case clause.OpGreaterEq:
		return bson.M{cond.Field: bson.M{"$gte": cond.Value}}

	case clause.OpLessThan:
		return bson.M{cond.Field: bson.M{"$lt": cond.Value}}

	case clause.OpLessEq:
		return bson.M{cond.Field: bson.M{"$lte": cond.Value}}

	// MongoDB requires the value for $in and $nin to be an array, so we use the adapters.ToSlice helper to ensure it's always a slice, even if a single value is provided.
	case clause.OpIn:
		valueSlice := adapters.ToSlice(cond.Value)
		return bson.M{cond.Field: bson.M{"$in": valueSlice}}

	case clause.OpNotIn:
		valueSlice := adapters.ToSlice(cond.Value)
		return bson.M{cond.Field: bson.M{"$nin": valueSlice}}

	// The match operators take their value literally, so it is quoted
	// before it goes into the regular expression. OpEndsWith ends at \z:
	// $ also matches before a newline at the end of the string.
	case clause.OpStartsWith:
		return bson.M{cond.Field: bson.M{"$regex": "^" + quoteRegex(cond.Value)}}

	case clause.OpEndsWith:
		return bson.M{cond.Field: bson.M{"$regex": quoteRegex(cond.Value) + `\z`}}

	case clause.OpContains:
		return bson.M{cond.Field: bson.M{"$regex": quoteRegex(cond.Value)}}

	case clause.OpIsNull:
		return bson.M{cond.Field: nil}

	case clause.OpNotNull:
		return bson.M{cond.Field: bson.M{"$ne": nil}}
	}

	return bson.M{}
}

func mapLogicalOperator(logic clause.Logic) string {
	switch logic {
	case clause.OpAnd:
		return "$and"
	case clause.OpOr:
		return "$or"
	default:
		return "$and"
	}
}

func (mdb *MongoAdapter) mapErrors(op, entity string, err error) error {
	if err == nil {
		return nil
	}

	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return adapters.Classify(op, entity, adapters.SentinelNotFound, err)
	case mongo.IsDuplicateKeyError(err): // E11000, from a unique index
		return errs.NewDuplicateKeyOn(op, entity, mdb.keyColumns(entity, err), err)
	case errors.Is(err, mongo.ErrEmptySlice) || errors.Is(err, mongo.ErrNilValue) || errors.Is(err, mongo.ErrNilDocument):
		return errs.NewValidationError(op, entity, err)
	default:
		return adapters.Classify(op, entity, adapters.SentinelUnknown, err)
	}
}

// optionsToMongoFindOptions converts query options whose field names are
// already physical (see MongoAdapter.physicalQueryOptions).
func optionsToMongoFindOptions(queryOptions *behemoth.QueryOptions) *options.FindOptions {
	if queryOptions == nil {
		return nil
	}

	findOptions := &options.FindOptions{}

	if queryOptions.OrderBy.Field != "" {
		dir := 1
		if queryOptions.OrderBy.Direction == behemoth.Desc {
			dir = -1
		}
		findOptions.SetSort(bson.D{{Key: queryOptions.OrderBy.Field, Value: dir}})
	}
	if queryOptions.Limit != 0 {
		findOptions.SetLimit(int64(queryOptions.Limit))
	}
	if queryOptions.Offset != 0 {
		findOptions.SetSkip(int64(queryOptions.Offset))
	}
	if len(queryOptions.Select) > 0 {
		projection := bson.M{"_id": 0} // Suppress the default _id field unless it's explicitly included in the select fields
		for _, field := range queryOptions.Select {
			projection[field] = 1
		}
		findOptions.SetProjection(projection)
	}

	return findOptions
}

// buildDistinctPipeline builds a DISTINCT aggregation from a physical filter
// and query options whose field names are already physical.
func buildDistinctPipeline(filter bson.M, options *behemoth.QueryOptions) mongo.Pipeline {
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: filter}},
	}

	// Group by all selected fields to achieve DISTINCT
	groupID := bson.M{}
	if len(options.Select) > 0 {
		for _, field := range options.Select {
			groupID[field] = "$" + field
		}
	} else {
		// If no select fields, group by the whole document (using _id as fallback)
		groupID["_id"] = "$_id"
	}

	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.M{
		"_id": groupID,
		"doc": bson.M{"$first": "$$ROOT"},
	}}})

	pipeline = append(pipeline, bson.D{{Key: "$replaceRoot", Value: bson.M{"newRoot": "$doc"}}})

	// Apply sorting, limit, skip after distinct
	if options.OrderBy.Field != "" {
		sortDir := 1
		if options.OrderBy.Direction == behemoth.Desc {
			sortDir = -1
		}
		pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.M{options.OrderBy.Field: sortDir}}})
	}
	if options.Offset != 0 {
		pipeline = append(pipeline, bson.D{{Key: "$skip", Value: options.Offset}})
	}
	if options.Limit != 0 {
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: options.Limit}})
	}
	return pipeline
}

// keyColumns returns the canonical columns of the unique index a duplicate
// key error of table broke. The server reports the index's key pattern with
// the error, physical field names in the index's order. Without it, the
// index's name is read from the message and matched against the names
// DeclaredIndexes gives: "uq_<table>_<column>" for a column declared unique,
// and the declared name for a unique index.
func (mdb *MongoAdapter) keyColumns(table string, err error) []string {
	if fields := keyPattern(err); len(fields) > 0 {
		return adapters.CanonicalColumns(mdb.names(), table, fields)
	}
	_, rest, ok := strings.Cut(err.Error(), " index: ")
	if !ok {
		return nil
	}
	name, _, _ := strings.Cut(rest, " ")
	keys, ok := mdb.names().(behemoth.UniqueKeyResolver)
	if !ok {
		return nil
	}
	for _, key := range keys.UniqueKeys(table) {
		if key.Index == name || (key.Index == "" && len(key.Columns) == 1 && "uq_"+table+"_"+key.Columns[0] == name) {
			return slices.Clone(key.Columns)
		}
	}
	return nil
}

// keyPattern returns the fields of the key pattern a duplicate key error
// carries: in a write error of an insert or an update, or in a command's
// error.
func keyPattern(err error) []string {
	var raws []bson.Raw
	var we mongo.WriteException
	var bwe mongo.BulkWriteException
	var ce mongo.CommandError
	switch {
	case errors.As(err, &we):
		for _, e := range we.WriteErrors {
			raws = append(raws, e.Raw)
		}
	case errors.As(err, &bwe):
		for _, e := range bwe.WriteErrors {
			raws = append(raws, e.Raw)
		}
	case errors.As(err, &ce):
		raws = append(raws, ce.Raw)
	}
	for _, raw := range raws {
		pattern, ok := raw.Lookup("keyPattern").DocumentOK()
		if !ok {
			continue
		}
		elements, err := pattern.Elements()
		if err != nil {
			continue
		}
		fields := make([]string, len(elements))
		for i, e := range elements {
			fields[i] = e.Key()
		}
		return fields
	}
	return nil
}
