// Package postgres provides a Thing DBAdapter implementation backed by
// PostgreSQL via the lib/pq driver.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	log "github.com/burugo/thing/internal/logging"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	driversSchema "github.com/burugo/thing/drivers/schema"
	"github.com/burugo/thing/internal/dbscan"
	"github.com/burugo/thing/internal/sqlbuilder"

	_ "github.com/lib/pq" // PostgreSQL driver
)

// PostgresDialector implements the sqlbuilder.Dialector interface for PostgreSQL.
type Dialector struct{}

func (d Dialector) Quote(identifier string) string {
	return `"` + identifier + `"`
}

func (d Dialector) Placeholder(index int) string {
	return fmt.Sprintf("$%d", index)
}

// adapter implements the DBAdapter interface for PostgreSQL.
type adapter struct {
	db      *sql.DB
	builder thing.SQLBuilder
}

// tx implements the Tx interface for PostgreSQL.
type tx struct {
	tx      *sql.Tx
	builder thing.SQLBuilder
}

// Compile-time checks to ensure interfaces are implemented.
var (
	_ thing.DBAdapter = (*adapter)(nil)
	_ thing.Tx        = (*tx)(nil)
)

// --- Constructor ---

// NewPostgreSQLAdapter creates a new PostgreSQL adapter instance.
func NewPostgreSQLAdapter(dsn string) (thing.DBAdapter, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres connection: %w", err)
	}

	// Verify the connection
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	// Set reasonable default connection pool settings
	const (
		defaultMaxOpenConns = 25
		defaultMaxIdleConns = 10
	)
	db.SetMaxOpenConns(defaultMaxOpenConns)
	db.SetMaxIdleConns(defaultMaxIdleConns)
	db.SetConnMaxLifetime(time.Hour)

	// Create a SQLBuilder with PostgreSQL dialect
	builder := thing.NewSQLBuilder(Dialector{})

	log.Infof("PostgreSQL adapter initialized successfully")
	return &adapter{
		db:      db,
		builder: builder,
	}, nil
}

// --- DBAdapter Methods ---

func (a *adapter) Close() error {
	log.Infof("PostgreSQL adapter closing connection")
	if a.db != nil {
		err := a.db.Close()
		if err != nil {
			log.Errorf("error closing PostgreSQL adapter: %v", err)
			return fmt.Errorf("error closing postgres connection: %w", err)
		}
		log.Infof("PostgreSQL adapter closed")
		return nil
	}
	return errors.New("postgres adapter is nil or already closed")
}

// Get retrieves a single row and scans it into the destination struct.
// Uses QueryContext and prepares scan destinations based on returned columns.
// PostgreSQL uses '$N' placeholders.
func (a *adapter) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	reboundQuery := a.builder.Rebind(query)
	log.Debugf("DB Get (PostgreSQL): %s arg_count=%d", reboundQuery, len(args))
	start := time.Now()

	rows, err := a.db.QueryContext(ctx, reboundQuery, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Query - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Get query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Columns - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Get failed fetching columns: %w", err)
	}

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() || destVal.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("get: destination must be a non-nil pointer to a struct, got %T", dest)
	}
	structVal := destVal.Elem()
	scanDest, err := dbscan.PrepareScanDest(structVal, cols) // Reusable helper
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Prepare Scan - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Get setup error: %w", err)
	}

	rowCount := 0
	for rows.Next() {
		rowCount++
		if rowCount > 1 {
			duration := time.Since(start)
			log.Errorf("DB Get Error (Multiple Rows - PostgreSQL) (%s)", duration)
			return fmt.Errorf("postgres Get error: expected 1 row, got multiple")
		}
		err = rows.Scan(scanDest...)
		if err != nil {
			duration := time.Since(start)
			log.Errorf("DB Get Error (Scan - PostgreSQL) (%s): %v", duration, err)
			return fmt.Errorf("postgres Get scan error: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Rows Iteration - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Get rows error: %w", err)
	}

	if rowCount == 0 {
		duration := time.Since(start)
		log.Debugf("DB Get no rows (PostgreSQL): %s arg_count=%d (%s)", reboundQuery, len(args), duration)
		return common.ErrNotFound
	}

	duration := time.Since(start)
	log.Debugf("DB Get success (PostgreSQL): %s arg_count=%d (%s)", reboundQuery, len(args), duration)
	return nil
}

// Select executes a query and scans the results into a slice.
// PostgreSQL uses '$N' placeholders.
func (a *adapter) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	reboundQuery := a.builder.Rebind(query)
	log.Debugf("DB Select (PostgreSQL): %s arg_count=%d", reboundQuery, len(args))
	start := time.Now()

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("select: destination must be a pointer to a slice, got %T", dest)
	}
	sliceVal := destVal.Elem()
	elemType := sliceVal.Type().Elem()

	rows, err := a.db.QueryContext(ctx, reboundQuery, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Select Query Error (PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Select query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		log.Errorf("DB Select Error (Fetching Columns - PostgreSQL): %v", err)
		return fmt.Errorf("postgres Select failed fetching columns: %w", err)
	}

	isBasicTypeSlice := dbscan.IsBasicType(elemType)
	isPtrElem := elemType.Kind() == reflect.Pointer
	baseElemType := elemType
	if isPtrElem {
		baseElemType = elemType.Elem()
	}

	if !isBasicTypeSlice && baseElemType.Kind() != reflect.Struct {
		return fmt.Errorf("select: destination slice element type must be struct, pointer to struct, or basic type, got %s", elemType.String())
	}

	rowCount := 0
	for rows.Next() {
		var elemToScan reflect.Value
		var scanDest []interface{}
		var setupErr error

		if isBasicTypeSlice {
			elemPtr := reflect.New(elemType)
			elemToScan = elemPtr
			scanDest = []interface{}{elemToScan.Interface()}
		} else {
			newElemPtrVal := reflect.New(baseElemType)
			elemToScan = newElemPtrVal
			scanDest, setupErr = dbscan.PrepareScanDest(newElemPtrVal.Elem(), cols)
			if setupErr != nil {
				duration := time.Since(start)
				log.Errorf("DB Select Error (Prepare Scan - PostgreSQL) (%s): %v", duration, setupErr)
				return fmt.Errorf("postgres Select row setup error: %w", setupErr)
			}
		}

		if err := rows.Scan(scanDest...); err != nil {
			duration := time.Since(start)
			log.Errorf("DB Select Scan Error (PostgreSQL) (%s): %v", duration, err)
			return fmt.Errorf("postgres Select scan error: %w", err)
		}

		var valToAppend reflect.Value
		if isBasicTypeSlice {
			valToAppend = elemToScan.Elem()
		} else {
			if isPtrElem {
				valToAppend = elemToScan
			} else {
				valToAppend = elemToScan.Elem()
			}
		}
		sliceVal.Set(reflect.Append(sliceVal, valToAppend))
		rowCount++
	}

	if err = rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Select Rows Error (PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Select rows error: %w", err)
	}

	duration := time.Since(start)
	log.Debugf("DB Select OK (PostgreSQL): %s arg_count=%d (%d rows, %s)", reboundQuery, len(args), rowCount, duration)
	return nil
}

// Exec executes a query that doesn't return rows.
// PostgreSQL uses '$N' placeholders.
func (a *adapter) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	reboundQuery := a.builder.Rebind(query)
	start := time.Now()

	result, err := a.db.ExecContext(ctx, reboundQuery, args...)
	duration := time.Since(start)
	if err != nil {
		log.Errorf("DB Exec Error (PostgreSQL) (%s): %v", duration, err)
		return nil, fmt.Errorf("postgres ExecContext error: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	log.Debugf("DB Exec (PostgreSQL): %s arg_count=%d (Affected: %d) (%s)", reboundQuery, len(args), rowsAffected, duration)
	return result, nil
}

// GetCount executes a SELECT COUNT(*) query.
// PostgreSQL uses '$N' placeholders.
func (a *adapter) GetCount(ctx context.Context, tableName string, where string, args []interface{}) (int64, error) {
	if tableName == "" {
		return 0, errors.New("getCount: table name is missing")
	}
	if where != "" {
		where, args = sqlbuilder.ExpandInClauses(Dialector{}, where, args)
	}
	query := a.builder.BuildCountSQL(tableName, where)
	reboundQuery := a.builder.Rebind(query)
	log.Debugf("DB GetCount (Postgres): %s arg_count=%d", reboundQuery, len(args))
	row := a.db.QueryRowContext(ctx, reboundQuery, args...)
	var count int64
	err := row.Scan(&count)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("postgres GetCount scan error: %w", err)
	}
	return count, nil
}

// BeginTx starts a transaction.
func (a *adapter) BeginTx(ctx context.Context, opts *sql.TxOptions) (thing.Tx, error) {
	log.Debugf("DB Transaction Started (PostgreSQL)")
	sqlTx, err := a.db.BeginTx(ctx, opts)
	if err != nil {
		log.Errorf("DB BeginTx Error (PostgreSQL): %v", err)
		return nil, fmt.Errorf("postgres BeginTx error: %w", err)
	}
	return &tx{tx: sqlTx, builder: a.builder}, nil
}

// DB returns the underlying *sql.DB for advanced use cases.
func (a *adapter) DB() *sql.DB {
	return a.db
}

// Builder returns the SQLBuilder associated with the PostgreSQLAdapter.
func (a *adapter) Builder() thing.SQLBuilder {
	return a.builder
}

// DialectName returns the name of the database dialect.
func (a *adapter) DialectName() string {
	return "postgres"
}

// --- Tx Methods ---

// Commit commits the transaction.
func (tx *tx) Commit() error {
	log.Debugf("DB Transaction Committing (PostgreSQL)")
	err := tx.tx.Commit()
	if err != nil {
		log.Errorf("DB Tx Commit Error (PostgreSQL): %v", err)
		return fmt.Errorf("postgres Tx Commit error: %w", err)
	}
	log.Debugf("DB Transaction Committed (PostgreSQL)")
	return nil
}

// Rollback rolls back the transaction.
func (tx *tx) Rollback() error {
	log.Debugf("DB Transaction Rolling Back (PostgreSQL)")
	err := tx.tx.Rollback()
	if err != nil && !errors.Is(err, sql.ErrTxDone) {
		log.Errorf("DB Tx Rollback Error (PostgreSQL): %v", err)
		return fmt.Errorf("postgres Tx Rollback error: %w", err)
	}
	log.Debugf("DB Transaction Rolled Back (PostgreSQL)")
	return nil
}

// Get executes a query within the transaction.
func (tx *tx) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	reboundQuery := tx.builder.Rebind(query)
	log.Debugf("DB Tx Get (PostgreSQL): %s arg_count=%d", reboundQuery, len(args))
	start := time.Now()

	rows, err := tx.tx.QueryContext(ctx, reboundQuery, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Query - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Get query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Columns - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Get failed fetching columns: %w", err)
	}

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() || destVal.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("tx get: destination must be a non-nil pointer to a struct, got %T", dest)
	}
	structVal := destVal.Elem()
	scanDest, err := dbscan.PrepareScanDest(structVal, cols)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Prepare Scan - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Get setup error: %w", err)
	}

	rowCount := 0
	for rows.Next() {
		rowCount++
		if rowCount > 1 {
			duration := time.Since(start)
			log.Errorf("DB Tx Get Error (Multiple Rows - PostgreSQL) (%s)", duration)
			return fmt.Errorf("postgres Tx Get error: expected 1 row, got multiple")
		}
		err = rows.Scan(scanDest...)
		if err != nil {
			duration := time.Since(start)
			log.Errorf("DB Tx Get Error (Scan - PostgreSQL) (%s): %v", duration, err)
			return fmt.Errorf("postgres Tx Get scan error: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Rows Iteration - PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Get rows error: %w", err)
	}

	if rowCount == 0 {
		duration := time.Since(start)
		log.Debugf("DB Tx Get no rows (PostgreSQL): %s arg_count=%d (%s)", reboundQuery, len(args), duration)
		return common.ErrNotFound
	}

	duration := time.Since(start)
	log.Debugf("DB Tx Get success (PostgreSQL): %s arg_count=%d (%s)", reboundQuery, len(args), duration)
	return nil
}

// Select executes a query within the transaction.
func (tx *tx) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	reboundQuery := tx.builder.Rebind(query)
	log.Debugf("DB Tx Select (PostgreSQL): %s arg_count=%d", reboundQuery, len(args))
	start := time.Now()

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("tx select: destination must be a pointer to a slice, got %T", dest)
	}
	sliceVal := destVal.Elem()
	elemType := sliceVal.Type().Elem()

	rows, err := tx.tx.QueryContext(ctx, reboundQuery, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Select Query Error (PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Select query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		log.Errorf("DB Tx Select Error (Fetching Columns - PostgreSQL): %v", err)
		return fmt.Errorf("postgres Tx Select failed fetching columns: %w", err)
	}

	isBasicTypeSlice := dbscan.IsBasicType(elemType)
	isPtrElem := elemType.Kind() == reflect.Pointer
	baseElemType := elemType
	if isPtrElem {
		baseElemType = elemType.Elem()
	}

	if !isBasicTypeSlice && baseElemType.Kind() != reflect.Struct {
		return fmt.Errorf("tx select: destination slice element type must be struct, pointer to struct, or basic type, got %s", elemType.String())
	}

	rowCount := 0
	for rows.Next() {
		var elemToScan reflect.Value
		var scanDest []interface{}
		var setupErr error

		if isBasicTypeSlice {
			elemPtr := reflect.New(elemType)
			elemToScan = elemPtr
			scanDest = []interface{}{elemToScan.Interface()}
		} else {
			newElemPtrVal := reflect.New(baseElemType)
			elemToScan = newElemPtrVal
			scanDest, setupErr = dbscan.PrepareScanDest(newElemPtrVal.Elem(), cols)
			if setupErr != nil {
				duration := time.Since(start)
				log.Errorf("DB Tx Select Error (Prepare Scan - PostgreSQL) (%s): %v", duration, setupErr)
				return fmt.Errorf("postgres Tx Select row setup error: %w", setupErr)
			}
		}

		if err := rows.Scan(scanDest...); err != nil {
			duration := time.Since(start)
			log.Errorf("DB Tx Select Scan Error (PostgreSQL) (%s): %v", duration, err)
			return fmt.Errorf("postgres Tx Select scan error: %w", err)
		}

		var valToAppend reflect.Value
		if isBasicTypeSlice {
			valToAppend = elemToScan.Elem()
		} else {
			if isPtrElem {
				valToAppend = elemToScan
			} else {
				valToAppend = elemToScan.Elem()
			}
		}
		sliceVal.Set(reflect.Append(sliceVal, valToAppend))
		rowCount++
	}

	if err = rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Select Rows Error (PostgreSQL) (%s): %v", duration, err)
		return fmt.Errorf("postgres Tx Select rows error: %w", err)
	}

	duration := time.Since(start)
	log.Debugf("DB Tx Select OK (PostgreSQL): %s arg_count=%d (%d rows, %s)", reboundQuery, len(args), rowCount, duration)
	return nil
}

// Exec executes a query within the transaction.
func (tx *tx) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	reboundQuery := tx.builder.Rebind(query)
	start := time.Now()

	result, err := tx.tx.ExecContext(ctx, reboundQuery, args...)
	duration := time.Since(start)
	if err != nil {
		log.Errorf("DB Tx Exec Error (PostgreSQL) (%s): %v", duration, err)
		return nil, fmt.Errorf("postgres Tx ExecContext error: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	log.Debugf("DB Tx Exec (PostgreSQL): %s arg_count=%d (Affected: %d) (%s)", reboundQuery, len(args), rowsAffected, duration)
	return result, nil
}

// PrepareInsertReturningID prepares an INSERT ... RETURNING <pk> statement on
// this transaction and returns a function that executes it for one row and
// scans the exact generated primary key.
func (tx *tx) PrepareInsertReturningID(ctx context.Context, query string) (func(context.Context, ...interface{}) (int64, error), func() error, error) {
	reboundQuery := tx.builder.Rebind(query)
	stmt, err := tx.tx.PrepareContext(ctx, reboundQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("postgres Tx PrepareContext error: %w", err)
	}
	execFn := func(execCtx context.Context, args ...interface{}) (int64, error) {
		var id int64
		if err := stmt.QueryRowContext(execCtx, args...).Scan(&id); err != nil {
			return 0, fmt.Errorf("postgres Tx stmt insert returning error: %w", err)
		}
		return id, nil
	}
	return execFn, stmt.Close, nil
}

// Register the PostgreSQL introspector factory at init time to avoid import cycles.
func init() {
	thing.RegisterIntrospectorFactory("postgres", func(adapter thing.DBAdapter) driversSchema.Introspector {
		db := adapter.DB()
		return &introspector{DB: db}
	})
}
