package thing_test

import (
	"context"
	"database/sql"

	"github.com/burugo/thing"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/thingtest"
)

type mockCacheClient = thingtest.MockCache

type mockDBAdapter struct {
	*sqlite.SQLiteAdapter
	SelectCount   int
	GetCountCalls int
	ExecCount     int
}

func (m *mockDBAdapter) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	return m.SQLiteAdapter.Get(ctx, dest, query, args...)
}

func (m *mockDBAdapter) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	m.SelectCount++
	return m.SQLiteAdapter.Select(ctx, dest, query, args...)
}

func (m *mockDBAdapter) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	m.ExecCount++
	return m.SQLiteAdapter.Exec(ctx, query, args...)
}

func (m *mockDBAdapter) GetCount(ctx context.Context, tableName string, where string, args []interface{}) (int64, error) {
	m.GetCountCalls++
	return m.SQLiteAdapter.GetCount(ctx, tableName, where, args)
}

func (m *mockDBAdapter) BeginTx(ctx context.Context, opts *sql.TxOptions) (thing.Tx, error) {
	return m.SQLiteAdapter.BeginTx(ctx, opts)
}

func (m *mockDBAdapter) Close() error {
	return m.SQLiteAdapter.Close()
}

func (m *mockDBAdapter) ResetCounts() {
	m.SelectCount = 0
	m.GetCountCalls = 0
	m.ExecCount = 0
}
