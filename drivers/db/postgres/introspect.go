package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	driversSchema "github.com/burugo/thing/drivers/schema"
)

// PostgreSQLIntrospector implements schema.Introspector for PostgreSQL.
type PostgreSQLIntrospector struct {
	DB *sql.DB
}

// GetTableInfo introspects the given table and returns its schema info (PostgreSQL).
func (pi *PostgreSQLIntrospector) GetTableInfo(ctx context.Context, tableName string) (*driversSchema.TableInfo, error) {
	if pi.DB == nil {
		return nil, fmt.Errorf("PostgreSQLIntrospector: DB is nil")
	}

	var tableOID int64
	var resolvedTableName string
	oidQuery := `SELECT c.oid::bigint, c.relname
		FROM pg_class c
		WHERE c.oid = to_regclass($1)`
	if err := pi.DB.QueryRowContext(ctx, oidQuery, tableName).Scan(&tableOID, &resolvedTableName); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve postgres table %q: %w", tableName, err)
	}

	// 1. 获取字段信息
	colQuery := `SELECT a.attname,
			format_type(a.atttypid, a.atttypmod),
			CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END,
			pg_get_expr(ad.adbin, ad.adrelid)
		FROM pg_attribute a
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`
	colRows, err := pi.DB.QueryContext(ctx, colQuery, tableOID)
	if err != nil {
		return nil, fmt.Errorf("pg_attribute columns failed: %w", err)
	}
	defer colRows.Close()

	var columns []driversSchema.ColumnInfo
	rowCount := 0
	for colRows.Next() {
		rowCount++
		var name, dataType, isNullable string
		var defaultVal sql.NullString
		if err := colRows.Scan(&name, &dataType, &isNullable, &defaultVal); err != nil {
			return nil, fmt.Errorf("scan columns: %w", err)
		}
		nullable := isNullable == "YES"
		var defPtr *string
		if defaultVal.Valid {
			defPtr = &defaultVal.String
		}
		columns = append(columns, driversSchema.ColumnInfo{
			Name:       name,
			DataType:   dataType,
			IsNullable: nullable,
			Default:    defPtr,
		})
	}
	if err := colRows.Err(); err != nil {
		return nil, fmt.Errorf("columns rows: %w", err)
	}
	if rowCount == 0 {
		// Table does not exist
		return nil, nil
	}

	// 2. 主键信息
	pkQuery := `SELECT a.attname
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = $1 AND i.indisprimary`
	pkRows, err := pi.DB.QueryContext(ctx, pkQuery, tableOID)
	if err != nil {
		return nil, fmt.Errorf("pg_index primary key: %w", err)
	}
	defer pkRows.Close()
	var pkCol string
	if pkRows.Next() {
		if err := pkRows.Scan(&pkCol); err != nil {
			return nil, fmt.Errorf("scan pk: %w", err)
		}
	}
	if err := pkRows.Err(); err != nil {
		return nil, fmt.Errorf("pk rows: %w", err)
	}

	// 标记主键字段
	for i := range columns {
		if columns[i].Name == pkCol {
			columns[i].IsPrimary = true
		}
	}

	// 3. 唯一约束（列级）
	uniqQuery := `SELECT a.attname
		FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
		WHERE c.contype = 'u' AND c.conrelid = $1`
	uniqRows, err := pi.DB.QueryContext(ctx, uniqQuery, tableOID)
	if err != nil {
		return nil, fmt.Errorf("pg_constraint unique: %w", err)
	}
	defer uniqRows.Close()
	uniqCols := make(map[string]bool)
	for uniqRows.Next() {
		var col string
		if err := uniqRows.Scan(&col); err != nil {
			return nil, fmt.Errorf("scan unique: %w", err)
		}
		uniqCols[col] = true
	}
	if err := uniqRows.Err(); err != nil {
		return nil, fmt.Errorf("unique rows: %w", err)
	}
	for i := range columns {
		if uniqCols[columns[i].Name] {
			columns[i].IsUnique = true
		}
	}

	// 4. 索引信息
	idxQuery := `SELECT ic.relname, pg_get_indexdef(i.indexrelid)
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1 AND NOT i.indisprimary
		ORDER BY ic.relname`
	idxRows, err := pi.DB.QueryContext(ctx, idxQuery, tableOID)
	if err != nil {
		return nil, fmt.Errorf("pg_indexes: %w", err)
	}
	defer idxRows.Close()
	var indexes []driversSchema.IndexInfo
	for idxRows.Next() {
		var name, def string
		if err := idxRows.Scan(&name, &def); err != nil {
			return nil, fmt.Errorf("scan index: %w", err)
		}
		// 解析列名
		cols := parsePgIndexColumns(def)
		upperDef := strings.ToUpper(def)
		unique := strings.Contains(upperDef, "UNIQUE INDEX") || strings.Contains(upperDef, "UNIQUE CONSTRAINT")
		if name == "" || len(cols) == 0 {
			continue
		}
		// 跳过主键索引
		if name == "" || name == resolvedTableName+"_pkey" {
			continue
		}
		indexes = append(indexes, driversSchema.IndexInfo{
			Name:    name,
			Columns: cols,
			Unique:  unique,
			Where:   parsePgIndexWhere(def),
		})
	}
	if err := idxRows.Err(); err != nil {
		return nil, fmt.Errorf("index rows: %w", err)
	}

	return &driversSchema.TableInfo{
		Name:       tableName,
		Columns:    columns,
		Indexes:    indexes,
		PrimaryKey: pkCol,
	}, nil
}

// parsePgIndexColumns 解析 pg_indexes.indexdef 字符串中的列名
func parsePgIndexColumns(def string) []string {
	// 例: CREATE UNIQUE INDEX idx_users_email ON public.users USING btree (email)
	start := strings.Index(def, "(")
	end := strings.Index(def, ")")
	if start == -1 || end == -1 || end <= start+1 {
		return nil
	}
	cols := strings.Split(def[start+1:end], ",")
	for i := range cols {
		cols[i] = strings.TrimSpace(cols[i])
	}
	return cols
}

func parsePgIndexWhere(def string) string {
	upperDef := strings.ToUpper(def)
	whereIndex := strings.LastIndex(upperDef, " WHERE ")
	if whereIndex == -1 {
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(def[whereIndex+len(" WHERE "):], ";"))
}
