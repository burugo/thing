package thing

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/burugo/thing/common" // Added import for common errors/constants
	"github.com/burugo/thing/internal/cache"
	log "github.com/burugo/thing/internal/logging"
	"github.com/burugo/thing/internal/schema" // Import internal cache package
	"github.com/burugo/thing/internal/utils"
)

func init() {
	gob.Register(time.Time{})
}

// Lock duration constants for cache locking
const (
	LockDuration   = 5 * time.Second
	LockRetryDelay = 50 * time.Millisecond
	LockMaxRetries = 5
)

// --- Cache Helpers ---

// WithLock acquires a lock, executes the action, and releases the lock.
func WithLock(ctx context.Context, cache CacheClient, lockKey string, action func(ctx context.Context) error) error {
	if cache == nil {
		log.Warnf("Proceeding without lock for key '%s', cache client is nil", lockKey)
		return action(ctx)
	}
	var acquired bool
	var err error
	for i := 0; i < LockMaxRetries; i++ {
		acquired, err = cache.AcquireLock(ctx, lockKey, LockDuration)
		if err != nil {
			return fmt.Errorf("failed to attempt lock acquisition for key '%s': %w", lockKey, err)
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			log.Warnf("context canceled while waiting for lock: %s", lockKey)
			return ctx.Err()
		case <-time.After(LockRetryDelay):
			// Retry
		}
	}
	if !acquired {
		return fmt.Errorf("failed to acquire lock for key '%s' after %d retries: %w", lockKey, LockMaxRetries, common.ErrLockNotAcquired)
	}
	defer func() {
		releaseErr := cache.ReleaseLock(ctx, lockKey)
		if releaseErr != nil {
			log.Warnf("Failed to release lock '%s': %v", lockKey, releaseErr)
		}
	}()
	return action(ctx)
}

// GenerateQueryHash generates a unique hash for a given query.
func GenerateQueryHash(params QueryParams) string {
	paramsJson, err := json.Marshal(params)
	if err != nil {
		log.Errorf("Failed to marshal query params for hash: %v", err)
		return fmt.Sprintf("error_hash_%d", time.Now().UnixNano())
	}
	hasher := fnv.New64a()
	hasher.Write(paramsJson)
	return strconv.FormatUint(hasher.Sum64(), 16)
}

// GenerateCacheKey generates a cache key for list or count queries with normalized arguments.
// Includes cache version to isolate keys across application restarts.
func GenerateCacheKey(prefix, tableName string, params QueryParams) string {
	normalizedParams := params
	normalizedArgs := make([]interface{}, len(params.Args))
	for i, arg := range params.Args {
		normalizedArgs[i] = utils.NormalizeValue(arg)
	}
	normalizedParams.Args = normalizedArgs

	hash := GenerateQueryHash(normalizedParams)
	version := GetCacheVersion()
	return fmt.Sprintf("%s:v%d:%s:%s", prefix, version, tableName, hash)
}

// ClearCacheByID removes the cache entry for a specific model instance by its ID.
// Note: This is now a Thing[T] method.
func (t *Thing[T]) ClearCacheByID(ctx context.Context, id int64) error {
	cacheKey := generateCacheKey(t.info.TableName, id) // Use the helper function
	log.Debugf("CACHE DEL MODEL: Key: %s", cacheKey)
	globalModelCacheGuard.bumpKey(cacheKey, func() {
		err := t.cache.DeleteModel(ctx, cacheKey)
		if err != nil {
			log.Warnf("Failed to delete model cache for key %s: %v", cacheKey, err)
		}
	})
	return nil
}

// InvalidateQueryCaches removes all registered list/count query cache entries
// for this model's table. Call this after raw SQL bulk writes that bypass
// Thing's Save/Delete methods.
func (t *Thing[T]) InvalidateQueryCaches(ctx context.Context) error {
	if t.cache == nil {
		return nil
	}
	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	keys := cache.GlobalCacheIndex.GetQueryKeysForTable(t.info.TableName)
	locker := cache.GlobalCacheKeyLocker
	var firstErr error
	for _, key := range keys {
		locker.Lock(key)
		err := t.cache.Delete(ctx, key)
		if err == nil || errors.Is(err, common.ErrNotFound) {
			cache.GlobalCacheIndex.DeregisterQuery(key)
		} else {
			log.Warnf("Failed to delete query cache key %s: %v", key, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		locker.Unlock(key)
	}
	return firstErr
}

// --- Helper structs for cache update tasks (moved out of generic function for Go 1.18 compatibility) ---
type cacheTask struct {
	cacheKey    string
	isListKey   bool
	isCountKey  bool
	needsAdd    bool
	needsRemove bool
}

// --- Incremental Cache Update Methods ---

// invalidateAffectedQueryCaches handles both Save/Update and Delete cache invalidation in a unified way.
// If isDelete is true, only removal logic is performed; otherwise, add/remove is determined by model state.
func (t *Thing[T]) invalidateAffectedQueryCaches(ctx context.Context, model T, originalModel T, isCreate bool, isDelete bool) {
	if t.cache == nil {
		return // No cache configured
	}
	id := model.GetID()
	if id == 0 {
		log.Warnf("invalidateAffectedQueryCaches skipped for model with zero ID")
		return
	}
	tableName := t.info.TableName

	// --- Use valueIndex/fieldIndex for more precise cache invalidation ---
	modelVal := reflect.ValueOf(model)
	if modelVal.Kind() == reflect.Pointer {
		modelVal = modelVal.Elem()
	}
	modelType := modelVal.Type()
	info, err := schema.GetCachedModelInfo(modelType)
	if err != nil {
		log.Errorf("Failed to get model metadata for cache invalidation: %v", err)
		return
	}
	changedColumns := changedModelColumns(info, model, originalModel)
	kiFieldChanged := keepItemFieldChanged(model, changedColumns)
	softDeleteFieldChanged := changedColumns["deleted"]
	visibilityChanged := kiFieldChanged || softDeleteFieldChanged

	// Collect all field values for this model
	fieldValues := make(map[string]interface{})
	for _, f := range info.CompareFields {
		if f.IgnoreInDiff {
			continue
		}
		if modelVal.Kind() != reflect.Struct || len(f.Index) == 0 {
			continue
		}
		if f.Index[0] >= modelVal.NumField() {
			continue
		}

		v := modelVal.FieldByIndex(f.Index)
		fieldValues[f.DBColumn] = v.Interface()
	}
	candidateColumns := cacheCandidateColumns(fieldValues, changedColumns, isCreate, isDelete, !model.KeepItem() || visibilityChanged)

	// Gather all invalidation data in a single lock acquisition
	invCtx := cache.GlobalCacheIndex.GetInvalidationContext(tableName, fieldValues, candidateColumns)
	queryCacheKeys := invCtx.CacheKeys

	if len(queryCacheKeys) == 0 {
		return
	}

	// --- Phase 1: Gather Tasks ---
	tasks := make([]cacheTask, 0, len(queryCacheKeys))

	for _, cacheKey := range queryCacheKeys {
		isListKey := strings.HasPrefix(cacheKey, "list:")
		isCountKey := strings.HasPrefix(cacheKey, "count:") || strings.HasPrefix(cacheKey, "count_precise:")
		if !isListKey && !isCountKey {
			log.Debugf("Skipping unknown cache key format in index: %s", cacheKey)
			continue
		}

		paramsInternal, found := invCtx.KeyToParams[cacheKey]
		if !found {
			log.Debugf("QueryParams not found for registered cache key '%s'. Cannot perform cache update.", cacheKey)
			continue
		}
		paramsRoot := QueryParams{
			Where:    paramsInternal.Where,
			Args:     paramsInternal.Args,
			Order:    paramsInternal.Order,
			Preloads: paramsInternal.Preloads,
		}
		queryDeps := invCtx.KeyToDeps[cacheKey]
		cachedPred := invCtx.KeyToPredicate[cacheKey]

		if isDelete {
			// Only check if the model would have matched before deletion
			matches, err := cache.CheckQueryMatchWithPredicate(model, t.info.TableName, t.info.ColumnToFieldMap, toInternalQueryParams(paramsRoot), cachedPred)
			if err != nil {
				log.Debugf("query match check failed for deleted model, cache key '%s'; deleting this cache entry: %v", cacheKey, err)
				t.deleteAndDeregisterQueryKey(ctx, cacheKey, "CheckQueryMatch error")
				continue
			}
			if matches {
				tasks = append(tasks, cacheTask{
					cacheKey:    cacheKey,
					isListKey:   isListKey,
					isCountKey:  isCountKey,
					needsAdd:    false,
					needsRemove: true,
				})
			}
		} else {
			// Save/Update: check both current and original model
			matchesCurrent, err := cache.CheckQueryMatchWithPredicate(model, t.info.TableName, t.info.ColumnToFieldMap, toInternalQueryParams(paramsRoot), cachedPred)
			if err != nil {
				log.Debugf("query match check failed for cache key '%s'; deleting this cache entry: %v", cacheKey, err)
				t.deleteAndDeregisterQueryKey(ctx, cacheKey, "CheckQueryMatch error")
				continue
			}
			matchesOriginal := false
			originalReflect := reflect.ValueOf(originalModel)
			if !isCreate && originalReflect.Kind() == reflect.Pointer && !originalReflect.IsNil() {
				matchesOriginal, err = cache.CheckQueryMatchWithPredicate(originalModel, t.info.TableName, t.info.ColumnToFieldMap, toInternalQueryParams(paramsRoot), cachedPred)
				if err != nil {
					log.Debugf("query match check failed for original model, cache key '%s'; deleting this cache entry: %v", cacheKey, err)
					t.deleteAndDeregisterQueryKey(ctx, cacheKey, "CheckQueryMatch error")
					continue
				}
			}
			needsAdd, needsRemove := determineCacheAction(isCreate, matchesOriginal, matchesCurrent, model.KeepItem())
			if isListKey && !isCreate && matchesOriginal && matchesCurrent && orderDependencyChanged(queryDeps, changedColumns) {
				needsRemove = true
			}
			// A change to deleted or a declared KeepItem field can flip the row's
			// visibility without changing whether it matches the WHERE clause.
			// Invalidate so the cache is rebuilt with correct KeepItem filtering.
			if visibilityChanged && matchesCurrent {
				needsRemove = true
			}
			if needsAdd || needsRemove {
				tasks = append(tasks, cacheTask{
					cacheKey:    cacheKey,
					isListKey:   isListKey,
					isCountKey:  isCountKey,
					needsAdd:    needsAdd,
					needsRemove: needsRemove,
				})
			}
		}
	}

	if len(tasks) == 0 {
		return
	}

	// --- Phase 2: Simulated Batch Read ---
	initialListValues := make(map[string][]int64)
	readErrors := make(map[string]error)

	for _, task := range tasks {
		if !task.needsAdd && !task.needsRemove {
			continue
		}
		if task.isListKey {
			if _, exists := initialListValues[task.cacheKey]; !exists && readErrors[task.cacheKey] == nil {
				cachedIDs, err := t.cache.GetQueryIDs(ctx, task.cacheKey)
				if err != nil && !errors.Is(err, common.ErrNotFound) {
					log.Errorf("Failed to read initial list cache for key %s: %v", task.cacheKey, err)
					readErrors[task.cacheKey] = err
					initialListValues[task.cacheKey] = nil
				} else {
					switch {
					case errors.Is(err, common.ErrNotFound):
						initialListValues[task.cacheKey] = []int64{}
					case cachedIDs == nil:
						initialListValues[task.cacheKey] = []int64{}
					default:
						initialListValues[task.cacheKey] = cachedIDs
					}
				}
			}
		}
	}

	// --- Phase 3: Compute Updates & Identify Changes ---
	writesNeeded := make(map[string]struct{})

	for _, task := range tasks {
		if readErrors[task.cacheKey] != nil {
			continue
		}
		if task.isListKey {
			initialIDs := initialListValues[task.cacheKey]
			if initialIDs == nil {
				continue
			}
			changed := false
			if task.needsAdd {
				if !slices.Contains(initialIDs, id) {
					changed = true
				}
			} else if task.needsRemove {
				changed = true
			}
			if changed {
				writesNeeded[task.cacheKey] = struct{}{}
			}
		} else if task.isCountKey {
			if task.needsAdd || task.needsRemove {
				writesNeeded[task.cacheKey] = struct{}{}
			}
		}
	}

	// --- Phase 4: Conditional Batch Write (with Locking) ---
	if len(writesNeeded) == 0 {
		return
	}

	locker := cache.GlobalCacheKeyLocker

	for key := range writesNeeded {
		locker.Lock(key)

		var writeErr error
		// List and count query caches are both invalidated instead of patched in place.
		writeErr = t.cache.Delete(ctx, key)
		if writeErr == nil || errors.Is(writeErr, common.ErrNotFound) {
			cache.GlobalCacheIndex.DeregisterQuery(key)
			writeErr = nil
		}

		locker.Unlock(key)

		if writeErr != nil {
			log.Errorf("Failed cache write for key %s: %v", key, writeErr)
			t.deleteAndDeregisterQueryKey(ctx, key, "write error")
		}
	}
}

func (t *Thing[T]) deleteAndDeregisterQueryKey(ctx context.Context, key, reason string) {
	locker := cache.GlobalCacheKeyLocker
	locker.Lock(key)
	delErr := t.cache.Delete(ctx, key)
	if delErr == nil || errors.Is(delErr, common.ErrNotFound) {
		cache.GlobalCacheIndex.DeregisterQuery(key)
	} else {
		log.Errorf("failed to delete cache key '%s' after %s: %v", key, reason, delErr)
	}
	locker.Unlock(key)
}

func isQueryCacheKey(key string) bool {
	return strings.HasPrefix(key, "list:") || strings.HasPrefix(key, "count:") || strings.HasPrefix(key, "count_precise:")
}

// --- Helper functions for list/count cache ---

func changedModelColumns[T Model](info *schema.ModelInfo, model T, originalModel T) map[string]bool {
	changed := make(map[string]bool)
	currentVal := reflect.ValueOf(model)
	if currentVal.Kind() == reflect.Pointer {
		if currentVal.IsNil() {
			return changed
		}
		currentVal = currentVal.Elem()
	}
	originalVal := reflect.ValueOf(originalModel)
	if originalVal.Kind() == reflect.Pointer {
		if originalVal.IsNil() {
			for _, f := range info.CompareFields {
				if !f.IgnoreInDiff {
					changed[f.DBColumn] = true
				}
			}
			return changed
		}
		originalVal = originalVal.Elem()
	}
	if currentVal.Kind() != reflect.Struct || originalVal.Kind() != reflect.Struct {
		return changed
	}

	for _, f := range info.CompareFields {
		if f.IgnoreInDiff || len(f.Index) == 0 {
			continue
		}
		if f.Index[0] >= currentVal.NumField() || f.Index[0] >= originalVal.NumField() {
			continue
		}
		currentField := currentVal.FieldByIndex(f.Index)
		originalField := originalVal.FieldByIndex(f.Index)
		if !reflect.DeepEqual(currentField.Interface(), originalField.Interface()) {
			changed[f.DBColumn] = true
		}
	}
	return changed
}

func orderDependencyChanged(deps cache.QueryDependencies, changedColumns map[string]bool) bool {
	if len(changedColumns) == 0 {
		return false
	}
	if deps.HasUncertainOrder {
		return true
	}
	for field := range deps.OrderFields {
		if changedColumns[field] {
			return true
		}
	}
	return false
}

func cacheCandidateColumns(fieldValues map[string]interface{}, changedColumns map[string]bool, isCreate bool, isDelete bool, forceAll bool) map[string]bool {
	if !isCreate && !isDelete && !forceAll {
		return changedColumns
	}
	columns := make(map[string]bool, len(fieldValues))
	for col := range fieldValues {
		columns[col] = true
	}
	return columns
}

// keepItemFieldChanged reports whether any column declared by the model's
// KeepItemFields() is among the changed columns. When true, the framework
// forces full-candidate invalidation so list/count caches are refreshed even
// when the KeepItem-dependency column is absent from their WHERE clauses.
func keepItemFieldChanged[T Model](model T, changedColumns map[string]bool) bool {
	if len(changedColumns) == 0 {
		return false
	}
	for _, col := range model.KeepItemFields() {
		if changedColumns[col] {
			return true
		}
	}
	return false
}

// determineCacheAction determines cache add/remove actions.
// REMAINS in root package as it doesn't directly depend on internal types
func determineCacheAction(isCreate, matchesOriginal, matchesCurrent bool, isKept bool) (bool, bool) {
	needsAdd := false
	needsRemove := false

	switch {
	case !isKept:
		// If item is soft-deleted, it always needs removal from standard caches.
		needsRemove = true
		needsAdd = false
		// Return early, soft-delete removal takes precedence
		return needsAdd, needsRemove
	case isCreate:
		if matchesCurrent {
			needsAdd = true
		}
	default:
		// Update
		if matchesCurrent && !matchesOriginal {
			needsAdd = true
		} else if !matchesCurrent && matchesOriginal {
			needsRemove = true
		}
		// If match status didn't change (both true or both false), neither add nor remove is needed.
	}

	// If it needs adding, it cannot simultaneously need removing based on match status change.
	// This check is now redundant because the !isKept case returns early.
	// if needsAdd {
	// 	needsRemove = false
	// }

	return needsAdd, needsRemove
}

// CacheStats returns cache operation statistics for monitoring and hit/miss analysis.
func (t *Thing[T]) CacheStats(ctx context.Context) CacheStats {
	return t.cache.GetCacheStats(ctx)
}

// --- Default Local Cache Implementation ---

// channelLock implements a mutex using channel semantics.
type channelLock struct {
	ch chan struct{}
}

// newChannelLock creates a new channel-based lock.
func newChannelLock() *channelLock {
	return &channelLock{ch: make(chan struct{}, 1)}
}

// cacheCounters holds one atomic.Int64 per operation counter. Using named
// fields instead of a sync.Map keyed by string turns each increment into a
// single atomic add — no hashing, interface boxing, or LoadOrStore. The zero
// value is ready to use, matching localCache's `&localCache{}` construction.
type cacheCounters struct {
	get, getMiss, getExpired, getHit                            atomic.Int64
	set, setNoneResult, delete                                  atomic.Int64
	getModel, getModelMiss, getModelExpired, getModelNoneResult atomic.Int64
	getModelError, getModelHit, setModel                        atomic.Int64
	deleteModel, deleteByPrefix                                 atomic.Int64
	getQueryIDs, getQueryIDsMiss, getQueryIDsExpired            atomic.Int64
	getQueryIDsError, getQueryIDsHit, getQueryIDsNoneResult     atomic.Int64
	setQueryIDs, deleteQueryIDs                                 atomic.Int64
	acquireLock, releaseLock, incr, expire                      atomic.Int64
}

// localCache implements CacheClient using in-memory sync.Map.
type localCache struct {
	store       sync.Map // map[string]string
	lockPool    sync.Map // map[string]*channelLock
	counters    cacheCounters
	expiryStore sync.Map  // map[string]time.Time, stores expiration times
	cleanupOnce sync.Once // ensures cleanup goroutine starts only once
	stopCleanup chan struct{}
}

// DefaultLocalCache is the default in-memory cache client for Thing ORM.
var DefaultLocalCache CacheClient = &localCache{}

// typeFieldIndex memoizes, per struct type, the index path of each field name
// (as reflect.Type.FieldByName would resolve it, including promoted fields from
// embedded structs like BaseModel). It lets the model cache hot path use the
// cheap FieldByIndex walk instead of FieldByName's per-call linear scan.
var typeFieldIndex sync.Map // map[reflect.Type]*sync.Map[string][]int

// fieldIndexByName returns the cached index path for a field name on t,
// resolving and memoizing it on first use. The second result is false when
// the field does not exist (also memoized, to avoid repeated failed scans).
func fieldIndexByName(t reflect.Type, name string) ([]int, bool) {
	c, _ := typeFieldIndex.LoadOrStore(t, &sync.Map{})
	fc := c.(*sync.Map)
	if v, ok := fc.Load(name); ok {
		idx, _ := v.([]int)
		return idx, idx != nil
	}
	sf, ok := t.FieldByName(name)
	if !ok {
		fc.Store(name, []int(nil))
		return nil, false
	}
	idx := append([]int(nil), sf.Index...)
	fc.Store(name, idx)
	return idx, true
}

func (m *localCache) Get(ctx context.Context, key string) (string, error) {
	m.counters.get.Add(1)

	// Check if key exists
	v, ok := m.store.Load(key)
	if !ok {
		m.counters.getMiss.Add(1)
		return "", common.ErrNotFound
	}

	// Check if key has expired
	if m.isExpired(key) {
		m.deleteIfExpired(key)
		m.counters.getExpired.Add(1)
		return "", common.ErrNotFound
	}

	if s, ok := v.(string); ok {
		m.counters.getHit.Add(1)
		return s, nil
	}

	m.counters.getMiss.Add(1)
	return "", common.ErrNotFound
}

func (m *localCache) Set(ctx context.Context, key, value string, expiration time.Duration) error {
	m.counters.set.Add(1)
	if value == common.NoneResult {
		if v, ok := m.store.Load(key); ok {
			if s, ok := v.(string); ok && s == common.NoneResult {
				return nil
			}
		}
		m.counters.setNoneResult.Add(1)
	}

	m.store.Store(key, value)

	// Set expiration if specified
	if expiration > 0 {
		expiryTime := time.Now().Add(expiration)
		m.expiryStore.Store(key, expiryTime)
		// Start cleanup goroutine if not already started
		m.startCleanupGoroutine()
	} else {
		// Remove any existing expiration
		m.expiryStore.Delete(key)
	}

	return nil
}

func (m *localCache) Delete(ctx context.Context, key string) error {
	m.counters.delete.Add(1)
	m.store.Delete(key)
	m.expiryStore.Delete(key) // Also remove expiration
	return nil
}

// isExpired checks if a key has expired
func (m *localCache) isExpired(key string) bool {
	expiry, ok := m.expiryStore.Load(key)
	if !ok {
		// No expiration set
		return false
	}

	expiryTime, ok := expiry.(time.Time)
	if !ok {
		// Invalid expiry data, consider it expired and clean up
		m.expiryStore.Delete(key)
		return true
	}

	return time.Now().After(expiryTime)
}

// startCleanupGoroutine starts a background goroutine to clean up expired keys
func (m *localCache) startCleanupGoroutine() {
	m.cleanupOnce.Do(func() {
		m.stopCleanup = make(chan struct{})
		go m.cleanupExpiredKeys()
	})
}

// cleanupExpiredKeys runs in background to periodically clean up expired keys
func (m *localCache) cleanupExpiredKeys() {
	ticker := time.NewTicker(1 * time.Minute) // Clean up every minute
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCleanup:
			return
		case <-ticker.C:
		}

		now := time.Now()
		keysToDelete := make([]string, 0)

		// Collect expired keys
		m.expiryStore.Range(func(key, value interface{}) bool {
			k, ok1 := key.(string)
			expiryTime, ok2 := value.(time.Time)
			if ok1 && ok2 && now.After(expiryTime) {
				keysToDelete = append(keysToDelete, k)
			}
			return true
		})

		// Delete expired keys
		for _, key := range keysToDelete {
			m.deleteIfExpired(key)
		}

		// GC stale CacheIndex entries: deregister keys that are no longer in the cache.
		// Coordinate with GlobalCacheKeyLocker and re-check absence so a concurrent
		// reader storing+registering the same key cannot lose its registration.
		registeredKeys := cache.GlobalCacheIndex.GetAllRegisteredKeys()
		locker := cache.GlobalCacheKeyLocker
		for _, key := range registeredKeys {
			if _, ok := m.store.Load(key); !ok {
				locker.Lock(key)
				if _, stillAbsent := m.store.Load(key); !stillAbsent {
					cache.GlobalCacheIndex.DeregisterQuery(key)
				}
				locker.Unlock(key)
			}
		}
	}
}

func (m *localCache) deleteIfExpired(key string) {
	if !isQueryCacheKey(key) {
		m.store.Delete(key)
		m.expiryStore.Delete(key)
		return
	}
	locker := cache.GlobalCacheKeyLocker
	locker.Lock(key)
	if m.isExpired(key) {
		m.store.Delete(key)
		m.expiryStore.Delete(key)
		cache.GlobalCacheIndex.DeregisterQuery(key)
	}
	locker.Unlock(key)
}

func (m *localCache) GetModel(ctx context.Context, key string, dest interface{}) error {
	m.counters.getModel.Add(1)

	raw, ok := m.store.Load(key)
	if !ok {
		m.counters.getModelMiss.Add(1)
		return common.ErrNotFound
	}

	// Check if key has expired
	if m.isExpired(key) {
		// Remove expired key
		m.store.Delete(key)
		m.expiryStore.Delete(key)
		m.counters.getModelExpired.Add(1)
		return common.ErrNotFound
	}

	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() {
		return fmt.Errorf("localCache.GetModel: dest must be a non-nil pointer, got %T", dest)
	}
	destElem := destVal.Elem()

	if marker, ok := raw.(string); ok && marker == common.NoneResult {
		m.counters.getModelNoneResult.Add(1)
		return common.ErrCacheNoneResult
	}

	dataMap, mapOK := localCacheModelMap(raw)
	if !mapOK {
		if err := setCachedValue(destVal.Elem(), raw); err != nil {
			m.counters.getModelError.Add(1)
			return fmt.Errorf("localCache.GetModel: failed to assign direct value for key '%s': %w", key, err)
		}
		m.counters.getModelHit.Add(1)
		return nil
	}

	if destElem.Kind() == reflect.Struct {
		destType := destElem.Type()
		for k, v := range dataMap {
			idx, ok := fieldIndexByName(destType, k)
			if !ok {
				continue
			}
			field := destElem.FieldByIndex(idx)
			if field.IsValid() && field.CanSet() {
				if err := setCachedValue(field, v); err != nil {
					log.Warnf("localCache.GetModel: Unhandled type mismatch for field %s: map type %T, struct field type %s: %v", k, v, field.Type(), err)
				}
			}
		}
	} else {
		// Decoded to map, but dest is not a struct - this case should ideally not happen if GetModel is for structs.
		// But if it was a simple type that somehow got wrapped in a map by SetModel, this is an issue.
		log.Warnf("localCache.GetModel: decoded Gob to map, but dest is %s, not a struct. Key: %s", destElem.Kind(), key)
		// We might need to return an error here or try to extract a single value if map has one key.
		// For now, if map decode succeeded but dest isn't struct, it's a state mismatch.
		return fmt.Errorf("localCache.GetModel: inconsistent state for key '%s', decoded to map but dest is not struct", key)
	}

	m.counters.getModelHit.Add(1)
	return nil
}

// MGetModel retrieves multiple models by key using sequential GetModel calls.
func (m *localCache) MGetModel(ctx context.Context, keys []string, dests []interface{}) []error {
	errs := make([]error, len(keys))
	if len(keys) != len(dests) {
		err := fmt.Errorf("mget model: keys and dests length mismatch: %d keys, %d dests", len(keys), len(dests))
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	for i, key := range keys {
		errs[i] = m.GetModel(ctx, key, dests[i])
	}
	return errs
}

func (m *localCache) SetModel(ctx context.Context, key string, model interface{}, fieldsToCache []string, expiration time.Duration) error {
	m.counters.setModel.Add(1)

	val := reflect.ValueOf(model)
	if val.Kind() == reflect.Pointer {
		val = val.Elem()
	}

	if val.Kind() == reflect.Struct {
		valType := val.Type()
		dataMap := make(map[string]interface{}, len(fieldsToCache))
		for _, fieldName := range fieldsToCache {
			idx, ok := fieldIndexByName(valType, fieldName)
			if !ok {
				log.Warnf("localCache.SetModel: Field '%s' not found or not exportable in type %s for key '%s'", fieldName, valType.Name(), key)
				continue
			}
			fieldVal := val.FieldByIndex(idx)
			if fieldVal.IsValid() && fieldVal.CanInterface() {
				cloned, err := utils.CloneForCache(fieldVal.Interface())
				if err != nil {
					return m.setModelWithGobFallback(key, model, fieldsToCache, expiration, err)
				}
				dataMap[fieldName] = cloned
			} else {
				log.Warnf("localCache.SetModel: Field '%s' not found or not exportable in type %s for key '%s'", fieldName, valType.Name(), key)
			}
		}
		m.store.Store(key, dataMap)
	} else {
		cloned, err := utils.CloneForCache(model)
		if err != nil {
			return m.setModelWithGobFallback(key, model, fieldsToCache, expiration, err)
		}
		m.store.Store(key, cloned)
	}

	// Set expiration if specified
	if expiration > 0 {
		expiryTime := time.Now().Add(expiration)
		m.expiryStore.Store(key, expiryTime)
		// Start cleanup goroutine if not already started
		m.startCleanupGoroutine()
	} else {
		// Remove any existing expiration
		m.expiryStore.Delete(key)
	}

	return nil
}

func (m *localCache) setModelWithGobFallback(key string, model interface{}, fieldsToCache []string, expiration time.Duration, cloneErr error) error {
	log.Warnf("localCache.SetModel: falling back to Gob clone for key '%s': %v", key, cloneErr)
	val := reflect.ValueOf(model)
	if val.Kind() == reflect.Pointer {
		val = val.Elem()
	}
	var buf bytes.Buffer
	encoder := gob.NewEncoder(&buf)
	if val.Kind() == reflect.Struct {
		dataMap := make(map[string]interface{})
		for _, fieldName := range fieldsToCache {
			fieldVal := val.FieldByName(fieldName)
			if fieldVal.IsValid() && fieldVal.CanInterface() {
				dataMap[fieldName] = fieldVal.Interface()
			}
		}
		if err := encoder.Encode(dataMap); err != nil {
			return fmt.Errorf("localCache: Gob map encode error for key '%s': %w", key, err)
		}
	} else if err := encoder.Encode(model); err != nil {
		return fmt.Errorf("localCache: Gob direct encode error for key '%s': %w", key, err)
	}
	m.store.Store(key, buf.Bytes())
	if expiration > 0 {
		m.expiryStore.Store(key, time.Now().Add(expiration))
		m.startCleanupGoroutine()
	} else {
		m.expiryStore.Delete(key)
	}
	return nil
}

func localCacheModelMap(raw interface{}) (map[string]interface{}, bool) {
	if dataMap, ok := raw.(map[string]interface{}); ok {
		return dataMap, true
	}
	b, ok := raw.([]byte)
	if !ok {
		return nil, false
	}
	var dataMap map[string]interface{}
	buf := bytes.NewBuffer(b)
	decoder := gob.NewDecoder(buf)
	if err := decoder.Decode(&dataMap); err != nil {
		return nil, false
	}
	return dataMap, true
}

func setCachedValue(dest reflect.Value, value interface{}) error {
	cloned, err := utils.CloneForCache(value)
	if err != nil {
		return err
	}
	if cloned == nil {
		return nil
	}
	valueToSet := reflect.ValueOf(cloned)
	switch {
	case valueToSet.Type().AssignableTo(dest.Type()):
		dest.Set(valueToSet)
		return nil
	case valueToSet.Type().ConvertibleTo(dest.Type()):
		dest.Set(valueToSet.Convert(dest.Type()))
		return nil
	default:
		if (valueToSet.Kind() == reflect.Float64 || valueToSet.Kind() == reflect.Int64) && (dest.Kind() >= reflect.Int && dest.Kind() <= reflect.Uint64) {
			var numericVal int64
			if valueToSet.Kind() == reflect.Float64 {
				numericVal = int64(valueToSet.Float())
			} else {
				numericVal = valueToSet.Int()
			}
			switch dest.Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				dest.SetInt(numericVal)
				return nil
			case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				if numericVal < 0 {
					return fmt.Errorf("cannot set negative value %d to unsigned field", numericVal)
				}
				dest.SetUint(uint64(numericVal))
				return nil
			}
		}
	}
	return fmt.Errorf("cached type %T is not assignable to %s", cloned, dest.Type())
}

func (m *localCache) DeleteModel(ctx context.Context, key string) error {
	m.counters.deleteModel.Add(1)
	m.store.Delete(key)
	m.expiryStore.Delete(key) // Also remove expiration
	return nil
}

// DeleteByPrefix removes every local cache entry whose key starts with prefix.
// It is used by table-level invalidation after raw SQL escape hatches.
func (m *localCache) DeleteByPrefix(ctx context.Context, prefix string) error {
	m.counters.deleteByPrefix.Add(1)
	m.store.Range(func(key, value interface{}) bool {
		keyStr, ok := key.(string)
		if ok && strings.HasPrefix(keyStr, prefix) {
			m.store.Delete(keyStr)
			m.expiryStore.Delete(keyStr)
		}
		return true
	})
	return nil
}

func (m *localCache) GetQueryIDs(ctx context.Context, queryKey string) ([]int64, error) {
	m.counters.getQueryIDs.Add(1)

	raw, ok := m.store.Load(queryKey)
	if !ok {
		m.counters.getQueryIDsMiss.Add(1)
		return nil, common.ErrNotFound
	}

	// Check if key has expired
	if m.isExpired(queryKey) {
		m.deleteIfExpired(queryKey)
		m.counters.getQueryIDsExpired.Add(1)
		return nil, common.ErrNotFound
	}

	// The preload path negatively caches an empty related-ID set by writing
	// the NoneResult marker via Set (relationships.go). Report it like the
	// Redis driver and MockCache do, so callers can skip the DB round-trip.
	if marker, isStr := raw.(string); isStr && marker == common.NoneResult {
		m.counters.getQueryIDsNoneResult.Add(1)
		return nil, common.ErrQueryCacheNoneResult
	}

	ids, ok := raw.([]int64)
	if !ok {
		m.counters.getQueryIDsError.Add(1)
		return nil, fmt.Errorf("localCache: cached query IDs for key '%s' is not []int64 (%T)", queryKey, raw)
	}
	m.counters.getQueryIDsHit.Add(1)
	// Return a copy so callers can mutate the slice without corrupting the
	// cached value (the store holds the canonical slice).
	return slices.Clone(ids), nil
}

func (m *localCache) SetQueryIDs(ctx context.Context, queryKey string, ids []int64, expiration time.Duration) error {
	m.counters.setQueryIDs.Add(1)

	// Store a private copy so later mutations of the caller's slice cannot
	// alter the cached value. []int64 has no reference-typed elements, so a
	// shallow clone is a complete deep copy — no gob round-trip needed.
	// Normalize nil to a non-nil empty slice so a cached empty result stays
	// distinguishable from an absent key on read.
	stored := slices.Clone(ids)
	if stored == nil {
		stored = []int64{}
	}
	m.store.Store(queryKey, stored)

	// Set expiration if specified
	if expiration > 0 {
		expiryTime := time.Now().Add(expiration)
		m.expiryStore.Store(queryKey, expiryTime)
		// Start cleanup goroutine if not already started
		m.startCleanupGoroutine()
	} else {
		// Remove any existing expiration
		m.expiryStore.Delete(queryKey)
	}

	return nil
}

func (m *localCache) DeleteQueryIDs(ctx context.Context, queryKey string) error {
	m.counters.deleteQueryIDs.Add(1)
	m.store.Delete(queryKey)
	m.expiryStore.Delete(queryKey) // Also remove expiration
	return nil
}

// getLock retrieves or creates a channel lock for the given key
func (m *localCache) getLock(key string) *channelLock {
	actual, _ := m.lockPool.LoadOrStore(key, newChannelLock())
	return actual.(*channelLock)
}

func (m *localCache) AcquireLock(ctx context.Context, lockKey string, expiration time.Duration) (bool, error) {
	m.counters.acquireLock.Add(1)
	lock := m.getLock(lockKey)

	// Create a timeout context based on expiration
	timeoutCtx := ctx
	if expiration > 0 {
		var cancel context.CancelFunc
		timeoutCtx, cancel = context.WithTimeout(ctx, expiration)
		defer cancel()
	}

	select {
	case lock.ch <- struct{}{}:
		// Successfully acquired the lock
		return true, nil
	case <-timeoutCtx.Done():
		// Context canceled or timeout while waiting for lock
		if timeoutCtx.Err() == context.DeadlineExceeded {
			return false, nil // Timeout is not an error, just couldn't acquire lock
		}
		return false, timeoutCtx.Err()
	}
}

func (m *localCache) ReleaseLock(ctx context.Context, lockKey string) error {
	m.counters.releaseLock.Add(1)
	lock := m.getLock(lockKey)

	select {
	case <-lock.ch:
		// Successfully released the lock
		return nil
	case <-ctx.Done():
		// Context canceled while trying to release
		return ctx.Err()
	default:
		// Lock was not held, this is a warning but not an error
		log.Warnf("Attempted to release lock '%s' that was not held", lockKey)
		return nil
	}
}

func (m *localCache) Incr(ctx context.Context, key string) (int64, error) {
	m.counters.incr.Add(1)

	lockKey := "incr:" + key // Incr method uses specific lock prefix

	// Call AcquireLock to get the lock, expiration=0 means wait indefinitely until ctx is canceled
	acquired, err := m.AcquireLock(ctx, lockKey, 0)
	if err != nil {
		return 0, err // Error occurred while acquiring lock
	}
	if !acquired {
		// If expiration=0, AcquireLock should block until success or ctx.Done()
		// So theoretically if err is nil, acquired should be true. This is more of a defensive check.
		return 0, fmt.Errorf("could not acquire lock for Incr on key '%s' (context: %v)", key, ctx.Err())
	}

	// Successfully acquired lock
	defer func() { _ = m.ReleaseLock(ctx, lockKey) }() // Ensure lock is released

	// --- Original atomic increment logic here ---
	val, loaded := m.store.Load(key)
	var currentVal int64
	if loaded {
		if strVal, ok := val.(string); ok {
			if parsed, pErr := strconv.ParseInt(strVal, 10, 64); pErr == nil {
				currentVal = parsed
			}
		}
	}
	newVal := currentVal + 1
	newValStr := strconv.FormatInt(newVal, 10)
	m.store.Store(key, newValStr)
	// --- End of atomic increment logic ---

	return newVal, nil
}

func (m *localCache) Expire(ctx context.Context, key string, expiration time.Duration) error {
	m.counters.expire.Add(1)

	// Check if the key exists
	if _, ok := m.store.Load(key); !ok {
		return common.ErrNotFound
	}

	if expiration > 0 {
		expiryTime := time.Now().Add(expiration)
		m.expiryStore.Store(key, expiryTime)
		// Start cleanup goroutine if not already started
		m.startCleanupGoroutine()
	} else {
		// Remove expiration if duration is 0 or negative
		m.expiryStore.Delete(key)
	}

	return nil
}

func (m *localCache) GetCacheStats(ctx context.Context) CacheStats {
	c := &m.counters
	// Only non-zero counters are reported, preserving the previous behavior
	// where a counter appeared in the map only after being incremented.
	clonedCounters := make(map[string]int)
	add := func(name string, v int64) {
		if v != 0 {
			clonedCounters[name] = int(v)
		}
	}
	add("Get", c.get.Load())
	add("GetMiss", c.getMiss.Load())
	add("GetExpired", c.getExpired.Load())
	add("GetHit", c.getHit.Load())
	add("Set", c.set.Load())
	add("SetNoneResult", c.setNoneResult.Load())
	add("Delete", c.delete.Load())
	add("GetModel", c.getModel.Load())
	add("GetModelMiss", c.getModelMiss.Load())
	add("GetModelExpired", c.getModelExpired.Load())
	add("GetModelNoneResult", c.getModelNoneResult.Load())
	add("GetModelError", c.getModelError.Load())
	add("GetModelHit", c.getModelHit.Load())
	add("SetModel", c.setModel.Load())
	add("DeleteModel", c.deleteModel.Load())
	add("DeleteByPrefix", c.deleteByPrefix.Load())
	add("GetQueryIDs", c.getQueryIDs.Load())
	add("GetQueryIDsMiss", c.getQueryIDsMiss.Load())
	add("GetQueryIDsExpired", c.getQueryIDsExpired.Load())
	add("GetQueryIDsError", c.getQueryIDsError.Load())
	add("GetQueryIDsHit", c.getQueryIDsHit.Load())
	add("GetQueryIDsNoneResult", c.getQueryIDsNoneResult.Load())
	add("SetQueryIDs", c.setQueryIDs.Load())
	add("DeleteQueryIDs", c.deleteQueryIDs.Load())
	add("AcquireLock", c.acquireLock.Load())
	add("ReleaseLock", c.releaseLock.Load())
	add("Incr", c.incr.Load())
	add("Expire", c.expire.Load())
	return CacheStats{Counters: clonedCounters}
}
