package sqlbuilder

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

type testDialector struct {
	quote string
	pg    bool
}

func (d testDialector) Quote(ident string) string { return d.quote + ident + d.quote }
func (d testDialector) Placeholder(index int) string {
	if d.pg {
		return fmt.Sprintf("$%d", index)
	}
	return "?"
}

func TestBuildBatchInsertSQL(t *testing.T) {
	t.Run("sqlite quoting and placeholders", func(t *testing.T) {
		b := NewSQLBuilder(testDialector{quote: `"`})
		sql := b.BuildBatchInsertSQL("users", []string{"name", "email"}, 3)
		assert.Equal(t, `INSERT INTO "users" ("name", "email") VALUES (?, ?), (?, ?), (?, ?)`, sql)
	})

	t.Run("postgres incrementing placeholders", func(t *testing.T) {
		b := NewSQLBuilder(testDialector{quote: `"`, pg: true})
		sql := b.BuildBatchInsertSQL("users", []string{"name", "email"}, 2)
		assert.Equal(t, `INSERT INTO "users" ("name", "email") VALUES ($1, $2), ($3, $4)`, sql)
	})

	t.Run("mysql backtick quoting", func(t *testing.T) {
		b := NewSQLBuilder(testDialector{quote: "`"})
		sql := b.BuildBatchInsertSQL("users", []string{"name", "email"}, 2)
		assert.Equal(t, "INSERT INTO `users` (`name`, `email`) VALUES (?, ?), (?, ?)", sql)
	})

	t.Run("single row matches BuildInsertSQL", func(t *testing.T) {
		b := NewSQLBuilder(testDialector{quote: `"`})
		assert.Equal(t, b.BuildInsertSQL("users", []string{"name"}), b.BuildBatchInsertSQL("users", []string{"name"}, 1))
	})

	t.Run("invalid arguments return empty string", func(t *testing.T) {
		b := NewSQLBuilder(testDialector{quote: `"`})
		assert.Empty(t, b.BuildBatchInsertSQL("", []string{"name"}, 2))
		assert.Empty(t, b.BuildBatchInsertSQL("users", nil, 2))
		assert.Empty(t, b.BuildBatchInsertSQL("users", []string{"name"}, 0))
	})
}
