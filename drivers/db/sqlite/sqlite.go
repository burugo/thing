// Package sqlite provides a Thing DBAdapter implementation backed by SQLite
// via the mattn/go-sqlite3 driver.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	"github.com/burugo/thing/drivers/schema"
	"github.com/burugo/thing/internal/dbscan"
	log "github.com/burugo/thing/internal/logging"
	"github.com/burugo/thing/internal/sqlbuilder"

	_ "github.com/mattn/go-sqlite3" // SQLite driver
)

const (
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 5
	defaultConnMaxLifetime = 5 * time.Minute
)

// SQLiteDialector implements the sqlbuilder.Dialector interface for SQLite.
type SQLiteDialector struct{}

func (d SQLiteDialector) Quote(identifier string) string {
	return `"` + identifier + `"`
}

func (d SQLiteDialector) Placeholder(_ int) string {
	return "?"
}

// adapter implements the thing.DBAdapter interface for SQLite.
type adapter struct {
	db      *sql.DB
	dsn     string
	closeMx sync.Mutex
	closed  bool
	builder thing.SQLBuilder
}

var _ thing.DBAdapter = (*adapter)(nil)

// NewSQLiteAdapter creates a new SQLite database adapter.
func NewSQLiteAdapter(dsn string) (thing.DBAdapter, error) {
	log.Debugf("initializing SQLite adapter")
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite connection: %w", err)
	}

	db.SetMaxOpenConns(defaultMaxOpenConns)
	db.SetMaxIdleConns(defaultMaxIdleConns)
	db.SetConnMaxLifetime(defaultConnMaxLifetime)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close() // Close the pool if ping fails
		return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
	}

	builder := thing.NewSQLBuilder(SQLiteDialector{})

	log.Infof("SQLite adapter initialized successfully")
	return &adapter{
		db:      db,
		dsn:     dsn,
		builder: builder,
	}, nil
}

// Get retrieves a single row and scans it into the destination struct.
// Uses QueryContext and prepares scan destinations based on returned columns.
func (a *adapter) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	if a.isClosed() {
		return fmt.Errorf("adapter is closed")
	}
	log.Debugf("DB Get: %s arg_count=%d", query, len(args))
	start := time.Now()

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Query) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Get query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Columns) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Get failed fetching columns: %w", err)
	}

	// Prepare scan destinations based on destination struct type
	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() || destVal.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("get: destination must be a non-nil pointer to a struct, got %T", dest)
	}
	structVal := destVal.Elem() // The actual struct value

	scanDest, err := dbscan.PrepareScanDest(structVal, cols) // Pass struct value
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Prepare Scan) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Get setup error: %w", err)
	}

	// Expect exactly one row
	rowCount := 0
	for rows.Next() {
		rowCount++
		if rowCount > 1 {
			duration := time.Since(start)
			log.Errorf("DB Get Error (Multiple Rows) (%s)", duration)
			return fmt.Errorf("sqlite Get error: expected 1 row, got multiple")
		}
		err = rows.Scan(scanDest...)
		if err != nil {
			duration := time.Since(start)
			log.Errorf("DB Get Error (Scan) (%s): %v", duration, err)
			return fmt.Errorf("sqlite Get scan error: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Get Error (Rows Iteration) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Get rows error: %w", err)
	}

	// Check if any row was found
	if rowCount == 0 {
		duration := time.Since(start)
		log.Debugf("DB Get no rows: %s arg_count=%d (%s)", query, len(args), duration)
		return common.ErrNotFound // Use common.ErrNotFound
	}

	duration := time.Since(start)
	log.Debugf("DB Get success: %s arg_count=%d (%s)", query, len(args), duration)
	return nil
}

// Select executes a query and scans the results into a slice.
// Dynamically creates scan destinations based on query columns.
func (a *adapter) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	if a.isClosed() {
		return fmt.Errorf("adapter is closed")
	}

	log.Debugf("DB Select: %s arg_count=%d", query, len(args))
	start := time.Now()

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("select: destination must be a pointer to a slice, got %T", dest)
	}
	sliceVal := destVal.Elem()
	elemType := sliceVal.Type().Elem()

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Select Query Error (%s): %v", duration, err)
		return fmt.Errorf("sqlite Select query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		log.Errorf("DB Select Error (Fetching Columns): %v", err)
		return fmt.Errorf("sqlite Select failed fetching columns: %w", err)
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
			// Use the dynamic scanner preparation for structs
			scanDest, setupErr = dbscan.PrepareScanDest(newElemPtrVal.Elem(), cols) // Pass struct value
			if setupErr != nil {
				duration := time.Since(start)
				log.Errorf("DB Select Error (Prepare Scan) (%s): %v", duration, setupErr)
				return fmt.Errorf("sqlite Select row setup error: %w", setupErr)
			}
		}

		if err := rows.Scan(scanDest...); err != nil {
			duration := time.Since(start)
			log.Errorf("DB Select Scan Error (%s): %v", duration, err)
			return fmt.Errorf("sqlite Select scan error: %w", err)
		}

		var valToAppend reflect.Value
		if isBasicTypeSlice {
			valToAppend = elemToScan.Elem()
		} else {
			if isPtrElem {
				valToAppend = elemToScan // Append the pointer (*User)
			} else {
				valToAppend = elemToScan.Elem() // Append the value (User)
			}
		}
		sliceVal.Set(reflect.Append(sliceVal, valToAppend))
		rowCount++
	}

	if err = rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Select Rows Error (%s): %v", duration, err)
		return fmt.Errorf("sqlite Select rows error: %w", err)
	}

	duration := time.Since(start)
	log.Debugf("DB Select OK: %s arg_count=%d (%d rows, %s)", query, len(args), rowCount, duration)
	return nil
}

// Exec executes a query that doesn't return rows (INSERT, UPDATE, DELETE).
// Uses standard sql.DB.ExecContext
func (a *adapter) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	if a.isClosed() {
		return nil, fmt.Errorf("adapter is closed")
	}
	start := time.Now()
	result, err := a.db.ExecContext(ctx, query, args...)
	duration := time.Since(start)
	if err != nil {
		log.Errorf("DB Exec Error (%s): %v", duration, err)
		return nil, fmt.Errorf("sqlite ExecContext error: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	lastInsertID, _ := result.LastInsertId()
	log.Debugf("DB Exec: %s arg_count=%d (Affected: %d, LastInsertID: %d) (%s)", query, len(args), rowsAffected, lastInsertID, duration)
	return result, nil
}

// GetCount executes a SELECT COUNT(*) query based on the provided parameters.
func (a *adapter) GetCount(ctx context.Context, tableName string, where string, args []interface{}) (int64, error) {
	if a.isClosed() {
		return 0, fmt.Errorf("adapter is closed")
	}
	if where != "" {
		where, args = sqlbuilder.ExpandInClauses(SQLiteDialector{}, where, args)
	}
	query := a.builder.BuildCountSQL(tableName, where)
	row := a.db.QueryRowContext(ctx, query, args...)
	var count int64
	err := row.Scan(&count)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("sqlite GetCount scan error: %w", err)
	}
	return count, nil
}

// BeginTx starts a new database transaction.
func (a *adapter) BeginTx(ctx context.Context, opts *sql.TxOptions) (thing.Tx, error) {
	if a.isClosed() {
		return nil, fmt.Errorf("adapter is closed")
	}
	log.Debugf("DB Transaction Started")
	sqlTx, err := a.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to begin sqlite transaction: %w", err)
	}
	return &tx{tx: sqlTx}, nil
}

// Close closes the database connection pool.
func (a *adapter) Close() error {
	a.closeMx.Lock()
	defer a.closeMx.Unlock()
	if a.closed {
		return nil
	}
	log.Infof("SQLite adapter closed")
	a.closed = true
	return a.db.Close()
}

func (a *adapter) isClosed() bool {
	a.closeMx.Lock()
	defer a.closeMx.Unlock()
	return a.closed
}

// --- Transaction Wrapper ---

// tx wraps a standard sql.Tx.
type tx struct {
	tx *sql.Tx
}

// Get retrieves a single row within the transaction.
// Uses QueryContext and prepares scan destinations based on returned columns.
func (t *tx) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	log.Debugf("DB Tx Get: %s arg_count=%d", query, len(args))
	start := time.Now()

	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Query) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Get query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Columns) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Get failed fetching columns: %w", err)
	}

	// Prepare scan destinations based on destination struct type
	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() || destVal.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("tx get: destination must be a non-nil pointer to a struct, got %T", dest)
	}
	structVal := destVal.Elem() // The actual struct value

	scanDest, err := dbscan.PrepareScanDest(structVal, cols) // Pass struct value
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Prepare Scan) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Get setup error: %w", err)
	}

	// Expect exactly one row
	rowCount := 0
	for rows.Next() {
		rowCount++
		if rowCount > 1 {
			duration := time.Since(start)
			log.Errorf("DB Tx Get Error (Multiple Rows) (%s)", duration)
			return fmt.Errorf("sqlite Tx Get error: expected 1 row, got multiple")
		}
		err = rows.Scan(scanDest...)
		if err != nil {
			duration := time.Since(start)
			log.Errorf("DB Tx Get Error (Scan) (%s): %v", duration, err)
			return fmt.Errorf("sqlite Tx Get scan error: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Get Error (Rows Iteration) (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Get rows error: %w", err)
	}

	// Check if any row was found
	if rowCount == 0 {
		duration := time.Since(start)
		log.Debugf("DB Tx Get no rows: %s arg_count=%d (%s)", query, len(args), duration)
		return common.ErrNotFound // Use common.ErrNotFound
	}

	duration := time.Since(start)
	log.Debugf("DB Tx Get success: %s arg_count=%d (%s)", query, len(args), duration)
	return nil
}

// Select executes a query within the transaction and scans results into a slice.
// Dynamically creates scan destinations based on query columns.
func (t *tx) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	log.Debugf("DB Tx Select: %s arg_count=%d", query, len(args))
	start := time.Now()

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.Elem().Kind() != reflect.Slice {
		return fmt.Errorf("tx select: destination must be a pointer to a slice, got %T", dest)
	}
	sliceVal := destVal.Elem()
	elemType := sliceVal.Type().Elem()

	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		duration := time.Since(start)
		log.Errorf("DB Tx Select Query Error (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Select query error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		log.Errorf("DB Tx Select Error (Fetching Columns): %v", err)
		return fmt.Errorf("sqlite Tx Select failed fetching columns: %w", err)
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
			// Use the dynamic scanner preparation for structs
			scanDest, setupErr = dbscan.PrepareScanDest(newElemPtrVal.Elem(), cols) // Pass struct value
			if setupErr != nil {
				duration := time.Since(start)
				log.Errorf("DB Tx Select Error (Prepare Scan) (%s): %v", duration, setupErr)
				return fmt.Errorf("sqlite Tx Select row setup error: %w", setupErr)
			}
		}

		if err := rows.Scan(scanDest...); err != nil {
			duration := time.Since(start)
			log.Errorf("DB Tx Select Scan Error (%s): %v", duration, err)
			return fmt.Errorf("sqlite Tx Select scan error: %w", err)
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
		log.Errorf("DB Tx Select Rows Error (%s): %v", duration, err)
		return fmt.Errorf("sqlite Tx Select rows error: %w", err)
	}

	duration := time.Since(start)
	log.Debugf("DB Tx Select OK: %s arg_count=%d (%d rows, %s)", query, len(args), rowCount, duration)
	return nil
}

// Exec executes a query within the transaction that doesn't return rows.
func (t *tx) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	start := time.Now()
	result, err := t.tx.ExecContext(ctx, query, args...)
	duration := time.Since(start)
	if err != nil {
		log.Errorf("DB Tx Exec Error (%s): %v", duration, err)
		return nil, fmt.Errorf("sqlite Tx ExecContext error: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	lastInsertID, _ := result.LastInsertId()
	log.Debugf("DB Tx Exec: %s arg_count=%d (Affected: %d, LastInsertID: %d) (%s)", query, len(args), rowsAffected, lastInsertID, duration)
	return result, nil
}

// PrepareExec prepares a statement on this transaction for repeated execution.
func (t *tx) PrepareExec(ctx context.Context, query string) (func(context.Context, ...interface{}) (sql.Result, error), func() error, error) {
	stmt, err := t.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite Tx PrepareContext error: %w", err)
	}
	execFn := func(execCtx context.Context, args ...interface{}) (sql.Result, error) {
		res, err := stmt.ExecContext(execCtx, args...)
		if err != nil {
			return nil, fmt.Errorf("sqlite Tx stmt ExecContext error: %w", err)
		}
		return res, nil
	}
	return execFn, stmt.Close, nil
}

// Commit commits the transaction.
func (t *tx) Commit() error {
	err := t.tx.Commit()
	if err != nil {
		log.Errorf("DB Transaction Commit Error: %v", err)
		return fmt.Errorf("sqlite commit error: %w", err)
	}
	log.Debugf("DB Transaction Committed")
	return nil
}

// Rollback rolls back the transaction.
func (t *tx) Rollback() error {
	err := t.tx.Rollback()
	if err != nil {
		// It's conventional not to wrap sql.ErrTxDone
		if errors.Is(err, sql.ErrTxDone) {
			log.Warnf("DB Transaction Rollback Warning: %v", err)
			return err // Return original error
		}
		log.Errorf("DB Transaction Rollback Error: %v", err)
		return fmt.Errorf("sqlite rollback error: %w", err)
	}
	log.Debugf("DB Transaction Rolled Back")
	return nil
}

// DB returns the underlying *sql.DB for advanced use cases.
func (a *adapter) DB() *sql.DB {
	return a.db
}

func (a *adapter) Builder() thing.SQLBuilder {
	return a.builder
}

func (a *adapter) DialectName() string {
	return "sqlite"
}

// Register the SQLite introspector factory at init time to avoid import cycles.
func init() {
	thing.RegisterIntrospectorFactory("sqlite", func(adapter thing.DBAdapter) schema.Introspector {
		db := adapter.DB()
		return &introspector{DB: db}
	})
}
