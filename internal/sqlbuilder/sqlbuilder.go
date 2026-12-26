// Package sqlbuilder generates dialect-aware SQL statements (SELECT, INSERT,
// UPDATE, DELETE, COUNT) for the thing ORM.
package sqlbuilder

import (
	"fmt"
	"reflect"
	"strings"

	log "github.com/burugo/thing/internal/logging"
)

// Dialector defines how to quote identifiers and bind variables for a specific SQL dialect.
type Dialector interface {
	Quote(identifier string) string // Quote a SQL identifier (table/column name)
	Placeholder(index int) string   // Bind variable placeholder (e.g. ?, $1)
}

// SQLBuilder provides SQL generation with dialect-specific identifier quoting.
type SQLBuilder struct {
	Dialect Dialector
}

// NewSQLBuilder creates a new SQLBuilder with the given Dialector.
func NewSQLBuilder(dialect Dialector) *SQLBuilder {
	return &SQLBuilder{Dialect: dialect}
}

// BuildSelectSQL constructs a basic SELECT statement for all columns defined in ModelInfo.
func (b *SQLBuilder) BuildSelectSQL(tableName string, columns []string) string {
	if tableName == "" || len(columns) == 0 {
		log.Errorf("BuildSelectSQL called with incomplete info: TableName='%s', Columns=%d", tableName, len(columns))
		return ""
	}
	quotedColumns := make([]string, len(columns))
	for i, col := range columns {
		quotedColumns[i] = b.Dialect.Quote(col)
	}
	return fmt.Sprintf("SELECT %s FROM %s", strings.Join(quotedColumns, ", "), b.Dialect.Quote(tableName))
}

// BuildSelectIDsSQL constructs a SELECT statement to fetch only primary key IDs.
// The where argument should already include all conditions (including soft delete if needed).
func (b *SQLBuilder) BuildSelectIDsSQL(tableName string, pkName string, where string, args []interface{}, order string) (string, []interface{}) {
	var query strings.Builder
	if tableName == "" || pkName == "" {
		log.Errorf("BuildSelectIDsSQL called with incomplete info: TableName='%s', PkName='%s'", tableName, pkName)
		return "", nil
	}
	fmt.Fprintf(&query, "SELECT %s FROM %s", b.Dialect.Quote(pkName), b.Dialect.Quote(tableName))

	if where != "" {
		expandedWhere, expandedArgs := b.ExpandInClauses(where, args)
		query.WriteString(" WHERE ")
		query.WriteString(expandedWhere)
		args = expandedArgs
	}

	if order != "" {
		query.WriteString(" ORDER BY ")
		query.WriteString(order)
	}
	return query.String(), args
}

// ExpandInClauses replaces IN (?) with the correct number of placeholders and flattens slice args.
func (b *SQLBuilder) ExpandInClauses(where string, args []interface{}) (string, []interface{}) {
	return ExpandInClauses(b.Dialect, where, args)
}

// ExpandInClauses replaces IN (?) with the correct number of placeholders and flattens slice args.
func ExpandInClauses(_ Dialector, where string, args []interface{}) (string, []interface{}) {
	var newWhere strings.Builder
	newArgs := make([]interface{}, 0, len(args))
	argIdx := 0

	for i := 0; i < len(where); i++ {
		if where[i] != '?' {
			newWhere.WriteByte(where[i])
			continue
		}

		inClause := false
		left := i - 1
		for left >= 0 && (where[left] == ' ' || where[left] == '\t' || where[left] == '\n' || where[left] == '\r') {
			left--
		}
		right := i + 1
		for right < len(where) && (where[right] == ' ' || where[right] == '\t' || where[right] == '\n' || where[right] == '\r') {
			right++
		}
		if left >= 0 && where[left] == '(' && right < len(where) && where[right] == ')' {
			wordEnd := left - 1
			for wordEnd >= 0 && (where[wordEnd] == ' ' || where[wordEnd] == '\t' || where[wordEnd] == '\n' || where[wordEnd] == '\r') {
				wordEnd--
			}
			wordStart := wordEnd - 1
			if wordStart >= 0 && strings.EqualFold(where[wordStart:wordEnd+1], "IN") {
				beforeWord := wordStart - 1
				inClause = beforeWord < 0 || (where[beforeWord] != '_' && (where[beforeWord] < '0' || where[beforeWord] > '9') && (where[beforeWord] < 'A' || where[beforeWord] > 'Z') && (where[beforeWord] < 'a' || where[beforeWord] > 'z'))
			}
		}

		if inClause && argIdx < len(args) {
			arg := args[argIdx]
			sliceVal := reflect.ValueOf(arg)
			if sliceVal.Kind() == reflect.Slice || sliceVal.Kind() == reflect.Array {
				n := sliceVal.Len()
				if n == 0 {
					newWhere.WriteString("NULL")
				} else {
					placeholders := make([]string, n)
					for j := 0; j < n; j++ {
						placeholders[j] = "?"
						newArgs = append(newArgs, sliceVal.Index(j).Interface())
					}
					newWhere.WriteString(strings.Join(placeholders, ", "))
				}
				argIdx++
				continue
			}
		}

		newWhere.WriteByte('?')
		if argIdx < len(args) {
			newArgs = append(newArgs, args[argIdx])
			argIdx++
		}
	}
	return newWhere.String(), newArgs
}

// BuildInsertSQL constructs an INSERT statement for the given table and columns.
func (b *SQLBuilder) BuildInsertSQL(tableName string, columns []string) string {
	return b.BuildBatchInsertSQL(tableName, columns, 1)
}

// BuildBatchInsertSQL constructs a multi-row INSERT statement for rowCount rows
// using dialect-specific identifier quoting and bind placeholders.
func (b *SQLBuilder) BuildBatchInsertSQL(tableName string, columns []string, rowCount int) string {
	if tableName == "" || len(columns) == 0 || rowCount <= 0 {
		log.Errorf("BuildBatchInsertSQL called with incomplete info: TableName='%s', Columns=%d, RowCount=%d", tableName, len(columns), rowCount)
		return ""
	}
	quotedCols := make([]string, len(columns))
	for i, c := range columns {
		quotedCols[i] = b.Dialect.Quote(c)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "INSERT INTO %s (%s) VALUES ", b.Dialect.Quote(tableName), strings.Join(quotedCols, ", "))
	paramIdx := 1
	for r := 0; r < rowCount; r++ {
		if r > 0 {
			sb.WriteString(", ")
		}
		sb.WriteByte('(')
		for c := range columns {
			if c > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(b.Dialect.Placeholder(paramIdx))
			paramIdx++
		}
		sb.WriteByte(')')
	}
	return sb.String()
}

// BuildUpdateSQL constructs an UPDATE statement for the given table, set clauses, and primary key.
func (b *SQLBuilder) BuildUpdateSQL(tableName string, setClauses []string, pkName string) string {
	if tableName == "" || len(setClauses) == 0 || pkName == "" {
		log.Errorf("BuildUpdateSQL called with incomplete info: TableName='%s', SetClauses=%d, PkName='%s'", tableName, len(setClauses), pkName)
		return ""
	}
	// Generate set clauses with incrementing placeholders
	setParts := make([]string, len(setClauses))
	for i, clause := range setClauses {
		// clause is like "col = ?", replace ? with correct placeholder
		setParts[i] = strings.Replace(clause, "?", b.Dialect.Placeholder(i+1), 1)
	}
	// WHERE uses next placeholder
	wherePlaceholder := b.Dialect.Placeholder(len(setClauses) + 1)
	return fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s",
		b.Dialect.Quote(tableName),
		strings.Join(setParts, ", "),
		b.Dialect.Quote(pkName),
		wherePlaceholder)
}

// BuildDeleteSQL constructs a DELETE statement for the given table and primary key.
func (b *SQLBuilder) BuildDeleteSQL(tableName, pkName string) string {
	if tableName == "" || pkName == "" {
		log.Errorf("BuildDeleteSQL called with incomplete info: TableName='%s', PkName='%s'", tableName, pkName)
		return ""
	}
	return fmt.Sprintf("DELETE FROM %s WHERE %s = %s",
		b.Dialect.Quote(tableName),
		b.Dialect.Quote(pkName),
		b.Dialect.Placeholder(1))
}

// BuildCountSQL constructs a SELECT COUNT(*) statement for the given table and optional WHERE clause.
func (b *SQLBuilder) BuildCountSQL(tableName string, whereClause string) string {
	if tableName == "" {
		log.Errorf("BuildCountSQL called with incomplete info: TableName='%s'", tableName)
		return ""
	}
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", b.Dialect.Quote(tableName))
	if whereClause != "" {
		query = fmt.Sprintf("%s WHERE %s", query, whereClause)
	}
	return query
}

// Rebind transforms SQL prepared statements using ? placeholders to the dialect's specific placeholders.
// For example: PostgreSQL uses $1, $2, etc.
func (b *SQLBuilder) Rebind(query string) string {
	// For MySQL and SQLite, ? placeholders are already correct

	// Replace ? with $1, $2, etc. (must increment index for each ?)
	var (
		result strings.Builder
		idx    = 1
	)
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			result.WriteString(b.Dialect.Placeholder(idx))
			idx++
		} else {
			result.WriteByte(query[i])
		}
	}
	return result.String()
}
