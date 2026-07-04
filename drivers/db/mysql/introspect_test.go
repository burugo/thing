package mysql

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

var mysqlIntrospectDriverSeq atomic.Int64

type mysqlIntrospectDriver struct{}

func (mysqlIntrospectDriver) Open(string) (driver.Conn, error) {
	return mysqlIntrospectConn{}, nil
}

type mysqlIntrospectConn struct{}

func (mysqlIntrospectConn) Prepare(string) (driver.Stmt, error) {
	return nil, fmt.Errorf("prepare is not implemented")
}
func (mysqlIntrospectConn) Close() error { return nil }
func (mysqlIntrospectConn) Begin() (driver.Tx, error) {
	return nil, fmt.Errorf("begin is not implemented")
}

func (mysqlIntrospectConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	upperQuery := strings.ToUpper(query)
	switch {
	case strings.HasPrefix(upperQuery, "SHOW COLUMNS"):
		return &mysqlIntrospectRows{
			cols: []string{"Field", "Type", "Null", "Key", "Default", "Extra"},
			values: [][]driver.Value{
				{"id", "bigint", "NO", "PRI", nil, ""},
				{"first", "varchar(255)", "YES", "", nil, ""},
				{"second", "varchar(255)", "YES", "", nil, ""},
			},
		}, nil
	case strings.Contains(upperQuery, "INFORMATION_SCHEMA.STATISTICS"):
		if strings.Contains(upperQuery, "SEQ_IN_INDEX") && strings.Contains(upperQuery, "ORDER BY INDEX_NAME, SEQ_IN_INDEX") {
			return &mysqlIntrospectRows{
				cols: []string{"INDEX_NAME", "Non_unique", "Column_name", "SEQ_IN_INDEX"},
				values: [][]driver.Value{
					{"PRIMARY", int64(0), "id", int64(1)},
					{"idx_widgets_pair", int64(1), "first", int64(1)},
					{"idx_widgets_pair", int64(1), "second", int64(2)},
				},
			}, nil
		}
		return &mysqlIntrospectRows{
			cols: []string{"INDEX_NAME", "Non_unique", "Column_name"},
			values: [][]driver.Value{
				{"PRIMARY", int64(0), "id"},
				{"idx_widgets_pair", int64(1), "second"},
				{"idx_widgets_pair", int64(1), "first"},
			},
		}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type mysqlIntrospectRows struct {
	idx    int
	cols   []string
	values [][]driver.Value
}

func (r *mysqlIntrospectRows) Columns() []string { return r.cols }
func (r *mysqlIntrospectRows) Close() error      { return nil }
func (r *mysqlIntrospectRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.idx])
	r.idx++
	return nil
}

func TestGetTableInfoOrdersCompositeIndexColumnsBySequence(t *testing.T) {
	driverName := fmt.Sprintf("thing_mysql_introspect_%d", mysqlIntrospectDriverSeq.Add(1))
	sql.Register(driverName, mysqlIntrospectDriver{})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	info, err := (&MySQLIntrospector{DB: db}).GetTableInfo(context.Background(), "widgets")
	if err != nil {
		t.Fatalf("GetTableInfo returned error: %v", err)
	}
	if info == nil {
		t.Fatal("expected table info")
	}

	for _, idx := range info.Indexes {
		if idx.Name == "idx_widgets_pair" {
			if !reflect.DeepEqual(idx.Columns, []string{"first", "second"}) {
				t.Fatalf("expected composite index columns in sequence order, got %#v", idx.Columns)
			}
			return
		}
	}
	t.Fatalf("expected idx_widgets_pair in indexes: %#v", info.Indexes)
}
