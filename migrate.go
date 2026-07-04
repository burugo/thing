package thing

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/burugo/thing/drivers/schema"
	log "github.com/burugo/thing/internal/logging"
	internalSchema "github.com/burugo/thing/internal/schema"
)

// AllowDropColumn controls whether AutoMigrate will execute 'DROP COLUMN' statements.
// Defaults to false (columns will not be dropped).
var AllowDropColumn = false

// AutoMigrateOptions controls AutoMigrateWithOptions behavior.
type AutoMigrateOptions struct {
	// AllowDropColumn controls whether DROP COLUMN statements are executed.
	AllowDropColumn bool
}

// GenerateMigrationSQL 生成建表 SQL，但不执行，支持批量模型
func GenerateMigrationSQL(models ...interface{}) ([]string, error) {
	db := configuredDB()
	if db == nil {
		return nil, fmt.Errorf("GenerateMigrationSQL: globalDB is nil, please call thing.Configure(db, cache)")
	}
	dialect := db.DialectName()
	return internalSchema.AutoMigrateWithDialect(dialect, models...)
}

// IntrospectorFactory is a function that returns a schema.Introspector for a given DBAdapter.
type IntrospectorFactory func(DBAdapter) schema.Introspector

var (
	introspectorFactoryMu sync.RWMutex
	introspectorFactories = make(map[string]IntrospectorFactory)
)

// RegisterIntrospectorFactory registers a factory for a given dialect (e.g. "sqlite", "mysql", "postgres").
func RegisterIntrospectorFactory(dialect string, factory IntrospectorFactory) {
	introspectorFactoryMu.Lock()
	defer introspectorFactoryMu.Unlock()
	introspectorFactories[dialect] = factory
}

// getIntrospectorFactory returns the registered factory for a dialect, or nil if not found.
func getIntrospectorFactory(dialect string) IntrospectorFactory {
	introspectorFactoryMu.RLock()
	defer introspectorFactoryMu.RUnlock()
	return introspectorFactories[dialect]
}

func configuredDB() DBAdapter {
	configMutex.RLock()
	defer configMutex.RUnlock()
	return globalDB
}

// introspectTable returns the current schema.TableInfo for a table using the registered driver introspector.
func introspectTable(ctx context.Context, db DBAdapter, tableName string, dialect string) (*schema.TableInfo, error) {
	factory := getIntrospectorFactory(dialect)
	if factory == nil {
		return nil, fmt.Errorf("no introspector registered for dialect: %s", dialect)
	}
	introspector := factory(db)
	return introspector.GetTableInfo(ctx, tableName)
}

// AutoMigrate 生成并执行建表 SQL，支持批量建表和 schema diff
func AutoMigrate(models ...interface{}) error {
	return AutoMigrateWithOptions(context.Background(), AutoMigrateOptions{AllowDropColumn: AllowDropColumn}, models...)
}

// AutoMigrateWithOptions generates and executes schema migration SQL with an explicit context and options.
func AutoMigrateWithOptions(ctx context.Context, opts AutoMigrateOptions, models ...interface{}) error {
	if ctx == nil {
		return fmt.Errorf("AutoMigrateWithOptions: context must be non-nil")
	}
	db := configuredDB()
	if db == nil {
		return fmt.Errorf("AutoMigrate: globalDB is nil, please call thing.Configure(db, cache)")
	}
	dialect := db.DialectName()
	for _, model := range models {
		// 1. 获取模型元信息
		typeOf := reflect.TypeOf(model)
		if typeOf.Kind() == reflect.Pointer {
			typeOf = typeOf.Elem()
		}
		info, err := internalSchema.GetCachedModelInfo(typeOf)
		if err != nil {
			return fmt.Errorf("AutoMigrate: failed to get model info for %s: %w", typeOf.Name(), err)
		}
		tableName := info.TableName
		// 2. introspect table (returns nil, nil if not exists)
		dbTableInfo, err := introspectTable(ctx, db, tableName, dialect)
		if err != nil {
			return fmt.Errorf("AutoMigrate: failed to introspect table %s: %w", tableName, err)
		}
		if dbTableInfo == nil {
			// 表不存在，直接建表
			createSQL, err := internalSchema.GenerateCreateTableSQL(info, dialect)
			if err != nil {
				return fmt.Errorf("AutoMigrate: failed to generate CREATE TABLE SQL for %s: %w", tableName, err)
			}
			// --- LOGGING SQL ---
			// 使用 %+q 格式化字符串，可以更清晰地显示包含换行的 SQL
			log.Debugf("AutoMigrate executing CREATE TABLE SQL: %+q", createSQL)
			_, err = db.Exec(ctx, createSQL)
			if err != nil {
				return fmt.Errorf("AutoMigrate: failed to execute CREATE TABLE SQL: %w\nSQL: %s", err, createSQL)
			}
			continue
		}
		// 表已存在，做 schema diff
		alterSQLs, err := internalSchema.GenerateAlterTableSQL(info, internalSchema.ConvertTableInfo(dbTableInfo), dialect)
		if err != nil {
			return fmt.Errorf("AutoMigrate: failed to generate ALTER TABLE SQL for %s: %w", tableName, err)
		}
		for _, alterSQL := range alterSQLs {
			isDropColumnSQL := strings.Contains(strings.ToUpper(alterSQL), "DROP COLUMN") // 更通用的检查

			if isDropColumnSQL && !opts.AllowDropColumn {
				// 如果是 DROP COLUMN 语句，并且 AllowDropColumn 为 false，则跳过
				log.Infof("AutoMigrate skipping column drop because AllowDropColumn is false: %s", alterSQL)
				continue
			}
			// --- LOGGING SQL ---
			// 使用 %+q 格式化字符串
			log.Debugf("AutoMigrate executing ALTER TABLE SQL: %+q", alterSQL)
			_, err = db.Exec(ctx, alterSQL)
			if err != nil {
				return fmt.Errorf("AutoMigrate: failed to execute ALTER TABLE SQL: %w\nSQL: %s", err, alterSQL)
			}
		}
	}
	return nil
}
