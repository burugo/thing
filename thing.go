package thing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	log "github.com/burugo/thing/internal/logging"
	"github.com/burugo/thing/internal/schema"
	"github.com/burugo/thing/internal/sqlbuilder"
	"github.com/burugo/thing/internal/utils"
)

// --- Thing Core Struct ---

// Model is the base interface for all ORM models.
type Model interface {
	KeepItem() bool
	KeepItemFields() []string
	GetID() int64
}

// Thing is the central access point for ORM operations, analogous to gorm.DB.
// It holds database/cache clients and the context for operations.
type Thing[T Model] struct {
	db        DBAdapter
	cache     CacheClient
	ctx       context.Context
	info      *schema.ModelInfo // Pre-computed metadata for type T
	txSession *TxSession
}

// --- SQLBuilder Factory ---
func NewSQLBuilder(d Dialector) SQLBuilder {
	return sqlbuilder.NewSQLBuilder(d)
}

// --- Thing Constructors & Accessors ---

// New creates a new Thing instance with default context.Background().
// Accepts one or more CacheClient; if none provided, uses defaultLocalCache.
func New[T Model](db DBAdapter, cache CacheClient) (*Thing[T], error) {
	if db == nil {
		return nil, errors.New("dbAdapter must be non-nil")
	}
	if cache == nil {
		cache = DefaultLocalCache
	}
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	utils.RegisterTypeRecursive(modelType)
	info, err := schema.GetCachedModelInfo(modelType)
	if err != nil {
		return nil, fmt.Errorf("failed to get model info for type %s: %w", modelType.Name(), err)
	}
	if info.TableName == "" {
		log.Warnf("could not determine table name for type %s during New", modelType.Name())
	}
	if info.HasCustomKeepItem && !info.HasCustomKeepItemFields {
		return nil, fmt.Errorf(
			"model %s overrides KeepItem() but not KeepItemFields(); declare the "+
				"columns KeepItem() depends on (return nil if it depends on none) so "+
				"cache invalidation works", modelType.Name())
	}
	t := &Thing[T]{
		db:    db,
		cache: cache,
		ctx:   context.Background(),
		info:  info,
	}
	return t, nil
}

// Use returns a Thing instance for the specified type T, using the globally
// configured DBAdapter and CacheClient.
// The package MUST be configured using Configure() before calling Use[T].
func Use[T Model]() (*Thing[T], error) {
	configMutex.RLock()
	defer configMutex.RUnlock()
	if !isConfigured {
		return nil, errors.New("thing.Use[T] called before thing.Configure()")
	}
	// Create a new Thing instance using the global adapters
	return New[T](globalDB, globalCache)
}

// --- Thing Public Methods ---

// WithContext returns a shallow copy of Thing with the context replaced.
// This is used to set the context for a specific chain of operations.
func (t *Thing[T]) WithContext(ctx context.Context) *Thing[T] { // Returns *Thing
	if ctx == nil {
		log.Warnf("nil context passed to WithContext, using context.Background")
		ctx = context.Background()
	}
	// Create a shallow copy and replace the context
	newThing := *t     // Copy struct values (dbAdapter, cacheClient, old ctx)
	newThing.ctx = ctx // Set the new context
	return &newThing   // Return pointer to the copy
}

// Cache returns the globally configured CacheClient.
func Cache() CacheClient {
	configMutex.RLock()
	defer configMutex.RUnlock()
	return globalCache
}

// DB returns the underlying *sql.DB for advanced/raw SQL use cases.
func (t *Thing[T]) DB() *sql.DB {
	return t.db.DB()
}
