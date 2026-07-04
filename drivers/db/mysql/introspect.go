package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	driversSchema "github.com/burugo/thing/drivers/schema"
)

// validMySQLIdentifier rejects identifiers that contain anything other than
// letters, digits, and underscores. SHOW COLUMNS FROM does not support
// parameterized table names, so this is a defense-in-depth measure.
var validMySQLIdentifierRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// MySQLIntrospector implements schema.Introspector for MySQL.
type MySQLIntrospector struct {
	DB *sql.DB
}

// GetTableInfo introspects the given table and returns its schema info (MySQL).
func (mi *MySQLIntrospector) GetTableInfo(ctx context.Context, tableName string) (*driversSchema.TableInfo, error) {
	if mi.DB == nil {
		return nil, fmt.Errorf("MySQLIntrospector: DB is nil")
	}
	if !validMySQLIdentifierRe.MatchString(tableName) {
		return nil, fmt.Errorf("MySQLIntrospector: invalid table name %q", tableName)
	}

	// 1. 获取字段信息
	colRows, err := mi.DB.QueryContext(ctx, "SHOW COLUMNS FROM "+tableName) //nolint:gosec // tableName validated above
	if err != nil {
		// MySQL: Error 1146 (42S02): Table 'xxx' doesn't exist
		if err.Error() == "Error 1146: Table '"+tableName+"' doesn't exist" ||
			strings.Contains(err.Error(), "doesn't exist") {
			return nil, nil
		}
		return nil, fmt.Errorf("SHOW COLUMNS failed: %w", err)
	}
	defer colRows.Close()

	var columns []driversSchema.ColumnInfo
	var pkCol string
	for colRows.Next() {
		var field, colType, nullStr, key, extra string
		var def sql.NullString
		if err := colRows.Scan(&field, &colType, &nullStr, &key, &def, &extra); err != nil {
			return nil, fmt.Errorf("scan SHOW COLUMNS: %w", err)
		}
		isNullable := nullStr == "YES"
		isPrimary := key == "PRI"
		isUnique := key == "UNI"
		var defPtr *string
		if def.Valid {
			defPtr = &def.String
		}
		if isPrimary {
			pkCol = field
		}
		columns = append(columns, driversSchema.ColumnInfo{
			Name:       field,
			DataType:   colType,
			IsNullable: isNullable,
			IsPrimary:  isPrimary,
			IsUnique:   isUnique,
			Default:    defPtr,
		})
	}
	if err := colRows.Err(); err != nil {
		return nil, fmt.Errorf("SHOW COLUMNS rows: %w", err)
	}

	// 2. 获取索引信息
	idxRows, err := mi.DB.QueryContext(ctx, "SELECT INDEX_NAME, Non_unique, Column_name, SEQ_IN_INDEX FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? ORDER BY INDEX_NAME, SEQ_IN_INDEX", tableName)
	if err != nil {
		return nil, fmt.Errorf("SHOW INDEX failed: %w", err)
	}
	defer idxRows.Close()

	type indexColumn struct {
		name string
		seq  int
	}
	idxMap := make(map[string]struct {
		unique  bool
		columns []indexColumn
	})
	for idxRows.Next() {
		var keyName string
		var nonUnique int
		var colName string
		var seqInIndex int
		if err := idxRows.Scan(&keyName, &nonUnique, &colName, &seqInIndex); err != nil {
			return nil, fmt.Errorf("scan SHOW INDEX: %w", err)
		}
		if keyName == "" || colName == "" {
			continue
		}
		uniq := nonUnique == 0
		ent := idxMap[keyName]
		ent.unique = uniq
		ent.columns = append(ent.columns, indexColumn{name: colName, seq: seqInIndex})
		idxMap[keyName] = ent
	}
	if err := idxRows.Err(); err != nil {
		return nil, fmt.Errorf("SHOW INDEX rows: %w", err)
	}

	var indexes []driversSchema.IndexInfo
	for name, ent := range idxMap {
		// 跳过主键索引（通常名为 PRIMARY）
		if name == "PRIMARY" {
			continue
		}
		sort.SliceStable(ent.columns, func(i, j int) bool {
			return ent.columns[i].seq < ent.columns[j].seq
		})
		columns := make([]string, len(ent.columns))
		for i, col := range ent.columns {
			columns[i] = col.name
		}
		indexes = append(indexes, driversSchema.IndexInfo{
			Name:    name,
			Columns: columns,
			Unique:  ent.unique,
		})
	}

	return &driversSchema.TableInfo{
		Name:       tableName,
		Columns:    columns,
		Indexes:    indexes,
		PrimaryKey: pkCol,
	}, nil
}
