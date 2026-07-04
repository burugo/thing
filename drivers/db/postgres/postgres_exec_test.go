package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/burugo/thing"
)

var captureDriverSeq atomic.Int64

type captureState struct {
	mu           sync.Mutex
	execQueries  []string
	queryQueries []string
}

func (s *captureState) recordExec(query string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execQueries = append(s.execQueries, query)
}

func (s *captureState) recordQuery(query string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryQueries = append(s.queryQueries, query)
}

func (s *captureState) snapshot() (execQueries []string, queryQueries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.execQueries...), append([]string(nil), s.queryQueries...)
}

type captureDriver struct{ state *captureState }

func (d captureDriver) Open(string) (driver.Conn, error) {
	return &captureConn{state: d.state}, nil
}

type captureConn struct{ state *captureState }

func (c *captureConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("prepare is not implemented")
}
func (c *captureConn) Close() error              { return nil }
func (c *captureConn) Begin() (driver.Tx, error) { return &captureTx{}, nil }

func (c *captureConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &captureTx{}, nil
}

func (c *captureConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.recordExec(query)
	return driver.RowsAffected(1), nil
}

func (c *captureConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.recordQuery(query)
	return &captureRows{values: [][]driver.Value{{int64(1)}}}, nil
}

type captureTx struct{}

func (captureTx) Commit() error   { return nil }
func (captureTx) Rollback() error { return nil }

type captureRows struct {
	idx    int
	values [][]driver.Value
}

func (r *captureRows) Columns() []string { return []string{"id"} }
func (r *captureRows) Close() error      { return nil }
func (r *captureRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.idx])
	r.idx++
	return nil
}

func newCaptureAdapter(t *testing.T) (*adapter, *captureState, func()) {
	t.Helper()
	state := &captureState{}
	driverName := fmt.Sprintf("thing_postgres_capture_%d", captureDriverSeq.Add(1))
	sql.Register(driverName, captureDriver{state: state})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("open capture db: %v", err)
	}
	adapter := &adapter{db: db, builder: thing.NewSQLBuilder(Dialector{})}
	return adapter, state, func() { _ = db.Close() }
}

func TestExecDoesNotAppendReturningToGenericInsert(t *testing.T) {
	adapter, state, cleanup := newCaptureAdapter(t)
	defer cleanup()

	_, err := adapter.Exec(context.Background(), "INSERT INTO audit_events (event_name) VALUES (?)", "created")
	if err != nil {
		t.Fatalf("Exec returned error: %v", err)
	}

	execQueries, queryQueries := state.snapshot()
	if len(execQueries) != 1 || len(queryQueries) != 0 {
		t.Fatalf("expected generic Exec to use ExecContext once, got exec=%v query=%v", execQueries, queryQueries)
	}
	if strings.Contains(strings.ToUpper(execQueries[0]), "RETURNING") {
		t.Fatalf("generic Exec must not append RETURNING, got %q", execQueries[0])
	}
}

func TestTxExecDoesNotAppendReturningToGenericInsert(t *testing.T) {
	adapter, state, cleanup := newCaptureAdapter(t)
	defer cleanup()

	tx, err := adapter.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx returned error: %v", err)
	}
	_, err = tx.Exec(context.Background(), "INSERT INTO audit_events (event_name) VALUES (?)", "created")
	if err != nil {
		t.Fatalf("Tx Exec returned error: %v", err)
	}

	execQueries, queryQueries := state.snapshot()
	if len(execQueries) != 1 || len(queryQueries) != 0 {
		t.Fatalf("expected generic Tx Exec to use ExecContext once, got exec=%v query=%v", execQueries, queryQueries)
	}
	if strings.Contains(strings.ToUpper(execQueries[0]), "RETURNING") {
		t.Fatalf("generic Tx Exec must not append RETURNING, got %q", execQueries[0])
	}
}
