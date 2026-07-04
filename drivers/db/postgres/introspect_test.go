package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

var postgresIntrospectDriverSeq atomic.Int64

type postgresIntrospectDriver struct{}

func (postgresIntrospectDriver) Open(string) (driver.Conn, error) {
	return postgresIntrospectConn{}, nil
}

type postgresIntrospectConn struct{}

func (postgresIntrospectConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("prepare is not implemented")
}
func (postgresIntrospectConn) Close() error { return nil }
func (postgresIntrospectConn) Begin() (driver.Tx, error) {
	return nil, fmt.Errorf("begin is not implemented")
}

func (postgresIntrospectConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	upperQuery := strings.ToUpper(query)
	switch {
	case strings.Contains(upperQuery, "TO_REGCLASS"):
		return &postgresIntrospectRows{cols: []string{"oid", "relname"}, values: [][]driver.Value{{int64(42), "users"}}}, nil
	case strings.Contains(upperQuery, "INFORMATION_SCHEMA.COLUMNS"):
		return &postgresIntrospectRows{cols: []string{"column_name", "data_type", "is_nullable", "column_default"}}, nil
	case firstArgIsOID(args) && strings.Contains(upperQuery, "PG_ATTRIBUTE") && strings.Contains(upperQuery, "FORMAT_TYPE"):
		return &postgresIntrospectRows{
			cols: []string{"column_name", "data_type", "is_nullable", "column_default"},
			values: [][]driver.Value{
				{"id", "integer", "NO", nil},
				{"tenant_name", "text", "YES", nil},
			},
		}, nil
	case firstArgIsOID(args) && strings.Contains(upperQuery, "PG_GET_INDEXDEF"):
		return &postgresIntrospectRows{
			cols:   []string{"indexname", "indexdef"},
			values: [][]driver.Value{{"idx_tenant_users_name", "CREATE INDEX idx_tenant_users_name ON tenant.users USING btree (tenant_name)"}},
		}, nil
	case firstArgIsOID(args) && strings.Contains(upperQuery, "PG_INDEX") && strings.Contains(upperQuery, "INDISPRIMARY"):
		return &postgresIntrospectRows{cols: []string{"attname"}, values: [][]driver.Value{{"id"}}}, nil
	case firstArgIsOID(args) && strings.Contains(upperQuery, "PG_CONSTRAINT"):
		return &postgresIntrospectRows{cols: []string{"attname"}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s args=%v", query, args)
	}
}

func firstArgIsOID(args []driver.NamedValue) bool {
	return len(args) == 1 && args[0].Value == int64(42)
}

type postgresIntrospectRows struct {
	idx    int
	cols   []string
	values [][]driver.Value
}

func (r *postgresIntrospectRows) Columns() []string { return r.cols }
func (r *postgresIntrospectRows) Close() error      { return nil }
func (r *postgresIntrospectRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.idx])
	r.idx++
	return nil
}

func TestGetTableInfoScopesPostgresMetadataByResolvedOID(t *testing.T) {
	driverName := fmt.Sprintf("thing_postgres_introspect_%d", postgresIntrospectDriverSeq.Add(1))
	sql.Register(driverName, postgresIntrospectDriver{})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	info, err := (&PostgreSQLIntrospector{DB: db}).GetTableInfo(context.Background(), "tenant.users")
	if err != nil {
		t.Fatalf("GetTableInfo returned error: %v", err)
	}
	if info == nil {
		t.Fatal("expected table info")
	}
	if info.PrimaryKey != "id" {
		t.Fatalf("expected primary key id, got %q", info.PrimaryKey)
	}
	if len(info.Columns) != 2 || info.Columns[1].Name != "tenant_name" {
		t.Fatalf("expected tenant-scoped columns, got %#v", info.Columns)
	}
	if len(info.Indexes) != 1 || info.Indexes[0].Name != "idx_tenant_users_name" || !reflect.DeepEqual(info.Indexes[0].Columns, []string{"tenant_name"}) {
		t.Fatalf("expected tenant-scoped index, got %#v", info.Indexes)
	}
}
