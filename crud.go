package thing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	log "github.com/burugo/thing/internal/logging"

	"github.com/burugo/thing/common"
	"github.com/burugo/thing/internal/schema"
	"github.com/burugo/thing/internal/utils"
)

// Import internal cache package

// --- Constants used internally ---
const (
	ByIDBatchSize = 100 // Size of batches for fetching by ID from DB
)

// Optional internal interfaces implemented by database drivers to reuse
// prepared statements within SaveMany without changing the public Tx interface.
type txExecPreparer interface {
	PrepareExec(ctx context.Context, query string) (func(context.Context, ...interface{}) (sql.Result, error), func() error, error)
}

type txInsertReturningPreparer interface {
	PrepareInsertReturningID(ctx context.Context, query string) (func(context.Context, ...interface{}) (int64, error), func() error, error)
}

// Unexported test hooks; nil in production.
var (
	testHookBeforeBackfillCache       func(ctx context.Context, tableName string)
	testHookAfterSaveDBBeforeFinalize func(ctx context.Context, tableName string)
)

// --- Core Internal CRUD & Fetching Logic ---

func quoteIdentifier(dialect, ident string) string {
	if dialect == "mysql" {
		return "`" + ident + "`"
	}
	return `"` + ident + `"`
}

func deduplicateInt64s(ids []int64) []int64 {
	if len(ids) <= 1 {
		return ids
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// fetchModelsByIDsInternal is the core logic for fetching models by their primary keys,
// handling cache checks, database queries for misses, and caching results.
// It requires the concrete modelType to instantiate objects and slices correctly.
func fetchModelsByIDsInternal(ctx context.Context, cache CacheClient, db DBAdapter, modelInfo *schema.ModelInfo, modelType reflect.Type, ids []int64) (map[int64]reflect.Value, error) {
	resultMap := make(map[int64]reflect.Value)
	if len(ids) == 0 {
		return resultMap, nil
	}

	// Ensure modelType is a pointer type (e.g., *User)
	if modelType.Kind() != reflect.Pointer {
		return nil, fmt.Errorf("fetchModelsByIDsInternal: modelType must be a pointer to struct, got %s", modelType.Kind())
	}

	missingIDs := []int64{} // Initialize explicitly

	// 1. Try fetching from cache
	if cache != nil {
		keys := make([]string, len(ids))
		dests := make([]interface{}, len(ids))
		for i, id := range ids {
			keys[i] = generateCacheKey(modelInfo.TableName, id)
			instanceVal := reflect.New(modelType.Elem()).Elem()
			dests[i] = instanceVal.Addr().Interface()
		}
		errs := cache.MGetModel(ctx, keys, dests)
		if len(errs) != len(ids) {
			return nil, fmt.Errorf("cache MGetModel returned %d errors for %d ids", len(errs), len(ids))
		}
		for i, err := range errs {
			//nolint:gosec // len(errs) == len(ids) is checked above.
			id := ids[i]
			switch {
			case err == nil:
				ptr := dests[i]
				setNewRecordFlagIfBaseModel(ptr, false)
				resultMap[id] = reflect.ValueOf(ptr)
			case errors.Is(err, common.ErrCacheNoneResult):
				// NoneResult marker — handled, skip
			case errors.Is(err, common.ErrNotFound):
				missingIDs = append(missingIDs, id)
			default:
				log.Warnf("Cache error during batch fetch for key %s: %v", keys[i], err)
				missingIDs = append(missingIDs, id)
			}
		}
	} else {
		missingIDs = ids // No cache, all IDs are missing
	}

	// 2. If all found in cache (or marked as NoneResult), return early
	if len(missingIDs) == 0 {
		return resultMap, nil
	}

	// 3. Fetch missing models from database (in batches if needed)
	type readSnapshot struct {
		stripeEpoch    uint64
		stripeActive   int64
		tableInvEpoch  uint64
		tableInvActive int64
	}
	missingIDs = deduplicateInt64s(missingIDs)
	quotedPK := quoteIdentifier(db.DialectName(), modelInfo.PkName)
	for i := 0; i < len(missingIDs); i += ByIDBatchSize {
		end := i + ByIDBatchSize
		if end > len(missingIDs) {
			end = len(missingIDs)
		}

		batchIDs := missingIDs[i:end]
		if len(batchIDs) == 0 {
			continue
		}

		// Snapshot coherency epochs BEFORE executing the DB read.
		var batchSnapshots map[int64]readSnapshot
		if cache != nil {
			batchSnapshots = make(map[int64]readSnapshot, len(batchIDs))
			for _, id := range batchIDs {
				se, sa, te, ta := globalModelCacheGuard.snapshotRead(modelInfo.TableName, generateCacheKey(modelInfo.TableName, id))
				batchSnapshots[id] = readSnapshot{stripeEpoch: se, stripeActive: sa, tableInvEpoch: te, tableInvActive: ta}
			}
		}

		// Keep track of IDs actually found in this batch DB query
		fetchedIDsInBatch := make(map[int64]bool)

		// Create placeholders for SQL IN clause
		placeholders := strings.Repeat("?,", len(batchIDs))
		placeholders = placeholders[:len(placeholders)-1] // Remove trailing comma

		// Convert IDs to interface{} for query args
		args := make([]interface{}, len(batchIDs))
		for j, id := range batchIDs {
			args[j] = id
		}

		// Build and execute query
		query := fmt.Sprintf("%s WHERE %s IN (%s)",
			db.Builder().BuildSelectSQL(modelInfo.TableName, modelInfo.Columns), // Use db.Builder()
			quotedPK,
			placeholders)

		// Create a slice of the concrete type (not pointer) for scanning
		sliceType := reflect.SliceOf(modelType.Elem()) // []User
		sliceVal := reflect.New(sliceType).Elem()

		err := db.Select(ctx, sliceVal.Addr().Interface(), query, args...)
		if err != nil {
			log.Errorf("fetching batch [%d:%d] (%d ids) for %s failed: %v", i, end, len(batchIDs), modelInfo.TableName, err)
			return nil, fmt.Errorf("fetch %s batch [%d:%d] (%d ids) failed: %w", modelInfo.TableName, i, end, len(batchIDs), err)
		}
		if testHookBeforeBackfillCache != nil {
			testHookBeforeBackfillCache(ctx, modelInfo.TableName)
		}

		// Add fetched models to result map and cache them
		for j := 0; j < sliceVal.Len(); j++ {
			modelVal := sliceVal.Index(j)           // User
			modelPtr := modelVal.Addr().Interface() // *User
			model, ok := modelPtr.(Model)
			if !ok {
				log.Warnf("Fetched model of type %s does not implement Model interface, cannot get ID", modelInfo.TableName)
				continue
			}

			id := model.GetID()
			if id == 0 {
				log.Warnf("Fetched model %s has zero ID", modelInfo.TableName)
				continue
			}

			setNewRecordFlagIfBaseModel(modelPtr, false)
			resultMap[id] = reflect.ValueOf(modelPtr) // Store the pointer

			// Cache the model only if no concurrent write or invalidation overlapped our read.
			if cache != nil {
				cacheKey := generateCacheKey(modelInfo.TableName, id)
				snap := batchSnapshots[id]
				globalModelCacheGuard.tryBackfill(modelInfo.TableName, cacheKey, snap.stripeEpoch, snap.stripeActive, snap.tableInvEpoch, snap.tableInvActive, func() {
					if errCache := cache.SetModel(ctx, cacheKey, modelPtr, modelInfo.Fields, getGlobalCacheTTL()); errCache != nil {
						log.Warnf("Failed to cache model %s:%d after batch fetch: %v", modelInfo.TableName, id, errCache)
					}
				})
			}
			// Mark this ID as successfully fetched from DB in this batch
			fetchedIDsInBatch[id] = true
		}

		// --- Cache NoneResult for IDs not found in this batch ---
		if cache != nil {
			for _, batchID := range batchIDs {
				if !fetchedIDsInBatch[batchID] {
					cacheKey := generateCacheKey(modelInfo.TableName, batchID)
					snap := batchSnapshots[batchID]
					globalModelCacheGuard.tryBackfill(modelInfo.TableName, cacheKey, snap.stripeEpoch, snap.stripeActive, snap.tableInvEpoch, snap.tableInvActive, func() {
						log.Debugf("database did not return %s; caching NoneResult", cacheKey)
						if errCacheSet := cache.Set(ctx, cacheKey, common.NoneResult, getGlobalCacheTTL()); errCacheSet != nil {
							log.Warnf("Failed to set NoneResult in cache for key %s: %v", cacheKey, errCacheSet)
						}
					})
				}
			}
		}
		// --- End Cache NoneResult ---
	}
	return resultMap, nil
}

// byIDInternal fetches a single model by its ID, now acting as a wrapper
// around fetchModelsByIDsInternal.
// The dest argument must be a pointer to the struct type (e.g., *User).
func (t *Thing[T]) byIDInternal(ctx context.Context, id int64, dest *T) error {
	if id <= 0 {
		return errors.New("invalid ID provided (must be > 0)")
	}
	if executor := t.txExecutor(); executor != nil {
		model := utils.NewPtr[T]()
		if err := t.getOriginalForSave(ctx, executor, id, model); err != nil {
			return err
		}
		setNewRecordFlagIfBaseModel(model, false)
		t.txSession.recordSnapshot(t.info, model)
		*dest = model
		return nil
	}

	// Fetch using the batch function (handles cache logic internally)
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	idsToFetch := []int64{id}

	resultsMap, err := fetchModelsByIDsInternal(ctx, t.cache, t.db, t.info, modelType, idsToFetch)
	if err != nil {
		// Propagate the error from fetchModelsByIDsInternal
		return fmt.Errorf("failed to fetch model by ID %d: %w", id, err)
	}

	// Check if the requested ID was found in the results
	if modelVal, ok := resultsMap[id]; ok {
		// Assign the found model to dest
		if typedModel, ok := modelVal.Interface().(T); ok {
			*dest = typedModel
			return nil
		} else {
			return fmt.Errorf("type assertion failed for model ID %d", id)
		}
	} else {
		// ID not found in resultsMap, implies it wasn't in DB or cache (or marked NoneResult)
		return common.ErrNotFound
	}
}

type sqlExecutor interface {
	Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

type insertResult struct {
	lastInsertID int64
	rowsAffected int64
}

func (r insertResult) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r insertResult) RowsAffected() (int64, error) { return r.rowsAffected, nil }

type saveMutation[T Model] struct {
	value         T
	cacheValue    T // Cloned snapshot for post-commit cache writeback/invalidation when mutated inside a tx
	original      T
	isNew         bool
	changedFields map[string]interface{}
	applied       bool
}

func (m saveMutation[T]) effectiveCacheValue() T {
	rv := reflect.ValueOf(m.cacheValue)
	if rv.IsValid() && (rv.Kind() != reflect.Pointer || !rv.IsNil()) {
		return m.cacheValue
	}
	return m.value
}

// saveInternal handles both creating and updating records.
func (t *Thing[T]) saveInternal(ctx context.Context, value T) error {
	if executor := t.txExecutor(); executor != nil {
		t.txSession.ensureTableWrite(t.info.TableName)
		if reflect.ValueOf(value).Kind() == reflect.Pointer && !reflect.ValueOf(value).IsNil() && value.GetID() != 0 {
			t.txSession.acquireWriteToken(t.info.TableName, generateCacheKey(t.info.TableName, value.GetID()))
		}
		mutation, err := t.saveWithExecutor(ctx, executor, value, true)
		if err != nil {
			return err
		}
		t.registerTxSave(mutation)
		return nil
	}
	tableStartEpoch := globalTableCacheGuard.beginTableWrite(t.info.TableName)
	var (
		cacheKey string
		token    modelWriteToken
		hasToken bool
	)
	rv := reflect.ValueOf(value)
	if rv.Kind() == reflect.Pointer && !rv.IsNil() && value.GetID() != 0 {
		cacheKey = generateCacheKey(t.info.TableName, value.GetID())
		token = globalModelCacheGuard.beginWrite(t.info.TableName, cacheKey)
		hasToken = true
	} else {
		token.tableInvEpoch, token.tableInvActive = globalTableCacheGuard.snapshotModelInvalidation(t.info.TableName)
	}
	mutation, err := t.saveWithExecutor(ctx, t.db, value, false)
	if err != nil {
		if hasToken {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
		globalTableCacheGuard.abortTableWrite(t.info.TableName)
		return err
	}
	if !mutation.applied {
		if hasToken {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
		globalTableCacheGuard.abortTableWrite(t.info.TableName)
		return nil
	}
	if testHookAfterSaveDBBeforeFinalize != nil {
		testHookAfterSaveDBBeforeFinalize(ctx, t.info.TableName)
	}
	safeCreate := !hasToken && globalTableCacheGuard.isCleanSingleWriter(t.info.TableName, tableStartEpoch)
	defer globalTableCacheGuard.endTableWrite(t.info.TableName)
	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	t.applySaveModelCache(ctx, mutation, cacheKey, token, hasToken, safeCreate)
	t.invalidateAndTriggerSaveHooks(ctx, mutation)
	return nil
}

func (t *Thing[T]) saveWithExecutor(ctx context.Context, executor sqlExecutor, value T, readOriginalFromExecutor bool) (saveMutation[T], error) {
	mutation := saveMutation[T]{value: value}
	if t.db == nil || t.cache == nil {
		return mutation, errors.New("thing not properly initialized with DBAdapter and CacheClient")
	}
	if executor == nil {
		return mutation, errors.New("saveWithExecutor: executor is nil")
	}

	valueReflect := reflect.ValueOf(value)
	// Check if value can be nil before calling IsNil()
	if valueReflect.Kind() == reflect.Pointer && valueReflect.IsNil() {
		return mutation, errors.New("saveInternal: value (model pointer) is nil")
	}

	modelValue := reflect.ValueOf(value)
	if modelValue.Kind() != reflect.Pointer || modelValue.IsNil() {
		return mutation, errors.New("value must be a non-nil pointer")
	}

	// --- Prepare state ---
	id := value.GetID()
	isNew := id == 0
	mutation.isNew = isNew
	now := time.Now().Round(0)
	// Set the internal flag *before* hooks are called
	setNewRecordFlagIfBaseModel(value, isNew)

	// --- Trigger BeforeSave hook ---
	if err := triggerEvent(ctx, EventTypeBeforeSave, value, nil); err != nil { // Uses helper defined later
		return mutation, fmt.Errorf("BeforeSave hook failed: %w", err)
	}

	var query string
	var args []interface{}
	var err error
	var result sql.Result
	var changedFields map[string]interface{} // Only used for update
	var original T                           // Use T, not *T

	if isNew {
		// --- CREATE Path ---
		// Trigger BeforeCreate hook
		if err := triggerEvent(ctx, EventTypeBeforeCreate, value, nil); err != nil { // Uses helper defined later
			return mutation, fmt.Errorf("BeforeCreate hook failed: %w", err)
		}

		setCreatedAtTimestamp(value, now) // Uses helper defined later
		setUpdatedAtTimestamp(value, now) // Uses helper defined later

		colsToInsert := []string{}
		vals := []interface{}{}

		// Iterate through known columns from cached info
		for _, fieldName := range t.info.Fields { // Use exported Fields
			colName := t.info.FieldToColumnMap[fieldName] // Use exported FieldToColumnMap
			// Skip PK column during insert (assuming auto-increment)
			if colName == t.info.PkName { // Use exported PkName
				continue
			}
			// Get field value using reflection
			fieldVal := modelValue.Elem().FieldByName(fieldName)
			if !fieldVal.IsValid() {
				log.Warnf("Field %s not found in model during insert preparation", fieldName)
				continue
			}
			colsToInsert = append(colsToInsert, colName)
			vals = append(vals, fieldVal.Interface())
		}

		// Add UpdatedAt specifically if not already included (it should be unless skipped by tag)
		updatedAtCol, updatedAtExists := t.info.FieldToColumnMap["UpdatedAt"]
		if updatedAtExists && !slices.Contains(colsToInsert, updatedAtCol) {
			updatedAtField := modelValue.Elem().FieldByName("UpdatedAt")
			if updatedAtField.IsValid() {
				colsToInsert = append(colsToInsert, updatedAtCol)
				vals = append(vals, updatedAtField.Interface())
			} else {
				colsToInsert = append(colsToInsert, updatedAtCol)
				vals = append(vals, now) // Fallback
			}
		}

		if len(colsToInsert) == 0 {
			return mutation, errors.New("no columns to insert")
		}

		query = t.db.Builder().BuildInsertSQL(t.info.TableName, colsToInsert)
		args = vals

		if t.db.DialectName() == "postgres" {
			var returnedIDs []int64
			returningQuery := fmt.Sprintf("%s RETURNING \"%s\"", query, t.info.PkName)
			err = executor.Select(ctx, &returnedIDs, returningQuery, args...)
			if err == nil {
				if len(returnedIDs) != 1 {
					err = fmt.Errorf("insert returned %d ids", len(returnedIDs))
				} else {
					result = insertResult{lastInsertID: returnedIDs[0], rowsAffected: 1}
				}
			}
		} else {
			// Execute the INSERT query
			result, err = executor.Exec(ctx, query, args...)
		}
	} else {
		// --- UPDATE Path ---
		// Prefer an isolated in-transaction snapshot on dialects that support it;
		// otherwise read the original row from the executor.
		original = utils.NewPtr[T]()
		loadedFromSnapshot := false
		if readOriginalFromExecutor && t.inTransaction() {
			if snap, ok := t.txSession.loadSnapshot(t.info, t.info.TableName, id); ok {
				if typed, ok := snap.(T); ok {
					original = typed
					loadedFromSnapshot = true
				}
			}
		}
		if !loadedFromSnapshot {
			if readOriginalFromExecutor {
				err = t.getOriginalForSave(ctx, executor, id, original)
			} else {
				err = t.byIDInternal(ctx, id, &original)
			}
		}
		if err != nil {
			// If not found, use a non-nil zero value pointer for original
			original = utils.NewPtr[T]()
			changedFields, err = schema.FindChangedFieldsSimple(&original, utils.ToPtr(value), t.info)
			if err != nil {
				return mutation, fmt.Errorf("failed to find changed fields: %w", err)
			}
			// Proceed with update as if all fields changed (or skip, depending on policy)
		} else {
			changedFields, err = schema.FindChangedFieldsSimple(&original, utils.ToPtr(value), t.info)
			if err != nil {
				return mutation, fmt.Errorf("failed to find changed fields: %w", err)
			}
		}
		mutation.original = original
		if updatedAtCol, updatedAtExists := t.info.FieldToColumnMap["UpdatedAt"]; updatedAtExists {
			delete(changedFields, updatedAtCol)
		}

		if len(changedFields) == 0 {
			return mutation, nil // Nothing to update
		}

		setUpdatedAtTimestamp(value, now)
		if updatedAtCol, updatedAtExists := t.info.FieldToColumnMap["UpdatedAt"]; updatedAtExists {
			updatedAtField := modelValue.Elem().FieldByName("UpdatedAt")
			if updatedAtField.IsValid() {
				changedFields[updatedAtCol] = updatedAtField.Interface()
			}
		}

		// Build UPDATE query
		setClauses := []string{}
		vals := []interface{}{}
		for col, val := range changedFields {
			setClauses = append(setClauses, fmt.Sprintf("%s = ?", col))
			vals = append(vals, val)
		}

		// Ensure ID is non-zero for update
		if id == 0 {
			return mutation, errors.New("cannot update record with zero ID")
		}

		vals = append(vals, id) // Add ID for WHERE clause

		query = t.db.Builder().BuildUpdateSQL(t.info.TableName, setClauses, t.info.PkName)
		args = vals

		// Execute the UPDATE query
		result, err = executor.Exec(ctx, query, args...)
	}

	// --- Handle DB Error ---
	if err != nil {
		log.Errorf("Failed to execute save operation for %s: %v", t.info.TableName, err)
		return mutation, fmt.Errorf("database save operation failed: %w", err)
	}

	// --- Update Model State (ID, NewRecord) ---
	if modelValue.IsValid() && modelValue.Elem().FieldByName("ID").CanSet() {
		if isNew {
			lastID, errID := result.LastInsertId()
			if errID != nil {
				log.Warnf("Could not get LastInsertId for %s: %v", t.info.TableName, errID)
			} else {
				if setter, ok := any(value).(interface{ SetID(int64) }); ok {
					setter.SetID(lastID)
				}
			}
		}
		// --- Set NewRecord flag to false after save ---
		setNewRecordFlagIfBaseModel(value, false)
	} else {
		log.Warnf("saveInternal: Could not set ID or NewRecordFlag on model value for %T", value)
	}

	mutation.changedFields = changedFields
	mutation.applied = true
	if t.inTransaction() {
		if cloned, ok := t.txSession.recordSnapshot(t.info, value); ok {
			if typed, ok := cloned.(T); ok {
				mutation.cacheValue = typed
			}
		}
	}
	return mutation, nil
}

func (t *Thing[T]) getOriginalForSave(ctx context.Context, executor sqlExecutor, id int64, dest T) error {
	query := fmt.Sprintf("%s WHERE \"%s\" = ?", t.db.Builder().BuildSelectSQL(t.info.TableName, t.info.Columns), t.info.PkName)
	return executor.Get(ctx, dest, query, id)
}

func (t *Thing[T]) applySaveModelCache(ctx context.Context, mutation saveMutation[T], tokenKey string, token modelWriteToken, hasToken bool, safeCreate bool) {
	if !mutation.applied {
		return
	}
	value := mutation.effectiveCacheValue()
	modelValue := reflect.ValueOf(value)
	switch {
	case t.cache == nil:
		log.Debugf("saveInternal: Cache is nil, skipping cache update for %T", value)
	case !modelValue.IsValid():
		log.Warnf("saveInternal: Model value invalid, skipping cache update for %T", value)
	default:
		cacheKey := generateCacheKey(t.info.TableName, value.GetID())
		if hasToken && tokenKey != "" && tokenKey != cacheKey {
			// BeforeSave mutated ID after beginWrite: release the original stripe
			// and fall back to invalidating the post-save key cleanly.
			globalModelCacheGuard.abortWrite(tokenKey)
			hasToken = false
			safeCreate = false
		}
		lockKey := cacheKey + ":lock"
		globalModelCacheGuard.finalizeWrite(t.info.TableName, cacheKey, token, hasToken, safeCreate, func() {
			errLock := WithLock(ctx, t.cache, lockKey, func(ctx context.Context) error {
				if errCache := t.cache.SetModel(ctx, cacheKey, value, t.info.Fields, getGlobalCacheTTL()); errCache != nil {
					log.Warnf("Failed to update cache for %s after save: %v", cacheKey, errCache)
				}
				return nil
			})
			if errLock != nil {
				log.Warnf("Failed to acquire lock for cache update %s: %v", lockKey, errLock)
			}
		}, func() {
			errLock := WithLock(ctx, t.cache, lockKey, func(ctx context.Context) error {
				if errCache := t.cache.DeleteModel(ctx, cacheKey); errCache != nil && !errors.Is(errCache, common.ErrNotFound) {
					log.Warnf("Failed to invalidate cache for %s after contended save: %v", cacheKey, errCache)
				}
				return nil
			})
			if errLock != nil {
				log.Warnf("Failed to acquire lock for cache invalidation %s: %v", lockKey, errLock)
			}
		})
	}
}

func (t *Thing[T]) invalidateAndTriggerSaveHooks(ctx context.Context, mutation saveMutation[T]) {
	if !mutation.applied {
		return
	}
	cacheValue := mutation.effectiveCacheValue()
	cacheModelValue := reflect.ValueOf(cacheValue)
	if t.cache != nil && cacheModelValue.IsValid() {
		t.invalidateAffectedQueryCaches(ctx, cacheValue, mutation.original, mutation.isNew, false)
	}
	value := mutation.value
	modelValue := reflect.ValueOf(value)
	if modelValue.IsValid() {
		if mutation.isNew {
			if err := triggerEvent(ctx, EventTypeAfterCreate, value, nil); err != nil {
				log.Warnf("AfterCreate hook failed: %v", err)
			}
		}
		if err := triggerEvent(ctx, EventTypeAfterSave, value, mutation.changedFields); err != nil {
			log.Warnf("AfterSave hook failed: %v", err)
		}
	} else {
		log.Warnf("saveInternal: Model value invalid, skipping AfterSave/AfterCreate hooks for %T", value)
	}
}

func (t *Thing[T]) applyDeleteModelCache(ctx context.Context, cacheKey string, hasToken bool) error {
	if t.cache == nil {
		return nil
	}
	lockKey := cacheKey + ":lock"
	var delErr error
	globalModelCacheGuard.finalizeDelete(cacheKey, hasToken, func() {
		delErr = WithLock(ctx, t.cache, lockKey, func(ctx context.Context) error {
			if errCache := t.cache.Delete(ctx, cacheKey); errCache != nil && !errors.Is(errCache, common.ErrNotFound) {
				log.Warnf("Failed to delete cache key %s during delete operation: %v", cacheKey, errCache)
				return errCache
			}
			return nil
		})
	})
	if delErr != nil {
		log.Warnf("Failed to finalize delete cache state for %s: %v", cacheKey, delErr)
	}
	return delErr
}

func (t *Thing[T]) invalidateAndTriggerDeleteHooks(ctx context.Context, value T) {
	if t.cache != nil && reflect.ValueOf(value).IsValid() {
		t.invalidateAffectedQueryCaches(ctx, value, value, false, true)
	}
	if reflect.ValueOf(value).IsValid() {
		if errHook := triggerEvent(ctx, EventTypeAfterDelete, value, nil); errHook != nil {
			log.Warnf("AfterDelete hook failed: %v", errHook)
		}
	}
}

// deleteInternal handles deleting records.
func (t *Thing[T]) deleteInternal(ctx context.Context, value T) error {
	if t.db == nil || t.cache == nil {
		return errors.New("thing not properly initialized with DBAdapter and CacheClient")
	}

	id := value.GetID()
	if id == 0 {
		return errors.New("deleteInternal: cannot delete record with zero ID")
	}

	tableName := t.info.TableName // Get table name from cached info

	// --- Trigger BeforeDelete hook ---
	if reflect.ValueOf(value).IsValid() {
		if err := triggerEvent(ctx, EventTypeBeforeDelete, value, nil); err != nil {
			return fmt.Errorf("BeforeDelete hook failed: %w", err)
		}
	} else {
		log.Warnf("deleteInternal: Model value invalid, skipping BeforeDelete hook for %T", value)
	}
	if executor := t.txExecutor(); executor != nil {
		t.txSession.ensureTableWrite(tableName)
		t.txSession.acquireWriteToken(tableName, generateCacheKey(tableName, id))
		query := t.db.Builder().BuildDeleteSQL(tableName, t.info.PkName)
		result, err := executor.Exec(ctx, query, id)
		if err != nil {
			return fmt.Errorf("database delete failed for %s %d: %w", tableName, id, err)
		}
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			log.Debugf("DB DELETE: Record %s %d not found.", tableName, id)
			return common.ErrNotFound
		}
		t.txSession.deleteSnapshot(tableName, id)
		t.registerTxDelete(value)
		return nil
	}

	// --- DB and Cache Deletion (within coherency guard + lock) ---
	cacheKey := generateCacheKey(tableName, id)
	lockKey := cacheKey + ":lock"
	globalTableCacheGuard.beginTableWrite(tableName)
	globalModelCacheGuard.beginWrite(tableName, cacheKey)

	var (
		deleted       bool
		deleteExecErr error
	)
	deleteExecErr = WithLock(ctx, t.cache, lockKey, func(ctx context.Context) error {
		query := t.db.Builder().BuildDeleteSQL(tableName, t.info.PkName)
		result, err := t.db.Exec(ctx, query, id)
		if err != nil {
			return fmt.Errorf("database delete failed for %s %d: %w", tableName, id, err)
		}
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			log.Debugf("DB DELETE: Record %s %d not found.", tableName, id)
			return common.ErrNotFound
		}
		deleted = true
		return nil
	})
	if !deleted {
		globalModelCacheGuard.abortWrite(cacheKey)
		globalTableCacheGuard.abortTableWrite(tableName)
		if errors.Is(deleteExecErr, common.ErrNotFound) {
			log.Warnf("Attempted to delete non-existent record %s %d", tableName, id)
			return common.ErrNotFound
		}
		return fmt.Errorf("delete operation failed (lock or db/cache exec): %w", deleteExecErr)
	}

	defer globalTableCacheGuard.endTableWrite(tableName)
	globalTableCacheGuard.barrierBeforeInvalidate(tableName)
	_ = t.applyDeleteModelCache(ctx, cacheKey, true)
	if reflect.ValueOf(value).IsValid() {
		t.invalidateAffectedQueryCaches(ctx, value, value, false, true)
	} else {
		log.Warnf("deleteInternal: Model value invalid, skipping query cache invalidation for %s ID %d", tableName, id)
	}

	// --- Trigger AfterDelete hook (only if DB/Cache action succeeded) ---
	if reflect.ValueOf(value).IsValid() {
		if errHook := triggerEvent(ctx, EventTypeAfterDelete, value, nil); errHook != nil {
			log.Warnf("AfterDelete hook failed: %v", errHook)
		}
	} else {
		log.Warnf("deleteInternal: Model value invalid, skipping AfterDelete hook for %T", value)
	}

	return nil // Success
}

// ByID fetches a single model by its ID.
func (t *Thing[T]) ByID(id int64) (T, error) {
	var dest T
	err := t.byIDInternal(t.ctx, id, &dest)
	return dest, err
}

// Save creates or updates a record in the database.
func (t *Thing[T]) Save(value T) error {
	return t.saveInternal(t.ctx, value) // value is already *User (T)
}

type insertPlan struct {
	cols            []string
	fields          []string
	fieldIdx        [][]int
	addNowUpdatedAt bool
	insertSQL       string
	returningSQL    string
	args            []interface{}
}

func (t *Thing[T]) buildInsertPlan() (*insertPlan, error) {
	cols := make([]string, 0, len(t.info.Fields))
	fields := make([]string, 0, len(t.info.Fields))
	for _, fieldName := range t.info.Fields {
		colName := t.info.FieldToColumnMap[fieldName]
		if colName == t.info.PkName {
			continue
		}
		cols = append(cols, colName)
		fields = append(fields, fieldName)
	}
	addNowUpdatedAt := false
	if updatedAtCol, ok := t.info.FieldToColumnMap["UpdatedAt"]; ok && !slices.Contains(cols, updatedAtCol) {
		cols = append(cols, updatedAtCol)
		fields = append(fields, "UpdatedAt")
		addNowUpdatedAt = true
	}
	if len(cols) == 0 {
		return nil, errors.New("no columns to insert")
	}

	modelType := reflect.TypeOf((*T)(nil)).Elem()
	if modelType.Kind() == reflect.Pointer {
		modelType = modelType.Elem()
	}
	fieldIdx := make([][]int, len(fields))
	for i, fieldName := range fields {
		if sf, ok := modelType.FieldByName(fieldName); ok {
			fieldIdx[i] = append([]int(nil), sf.Index...)
		}
	}

	insertSQL := t.db.Builder().BuildInsertSQL(t.info.TableName, cols)
	returningSQL := ""
	if t.db.DialectName() == "postgres" {
		returningSQL = fmt.Sprintf("%s RETURNING %s", insertSQL, quoteIdentifier(t.db.DialectName(), t.info.PkName))
	}
	return &insertPlan{
		cols:            cols,
		fields:          fields,
		fieldIdx:        fieldIdx,
		addNowUpdatedAt: addNowUpdatedAt,
		insertSQL:       insertSQL,
		returningSQL:    returningSQL,
		args:            make([]interface{}, len(cols)),
	}, nil
}

func isNewNonNilModel[T Model](value T) bool {
	rv := reflect.ValueOf(value)
	return rv.IsValid() && rv.Kind() == reflect.Pointer && !rv.IsNil() && value.GetID() == 0
}

func (t *Thing[T]) saveNewOneWithPlan(
	ctx context.Context,
	executor sqlExecutor,
	value T,
	plan *insertPlan,
	prepExec func(context.Context, ...interface{}) (sql.Result, error),
	prepPG func(context.Context, ...interface{}) (int64, error),
	now time.Time,
) (saveMutation[T], error) {
	mutation := saveMutation[T]{value: value, isNew: true}
	setNewRecordFlagIfBaseModel(value, true)
	if err := triggerEvent(ctx, EventTypeBeforeSave, value, nil); err != nil {
		return mutation, fmt.Errorf("BeforeSave hook failed: %w", err)
	}
	if err := triggerEvent(ctx, EventTypeBeforeCreate, value, nil); err != nil {
		return mutation, fmt.Errorf("BeforeCreate hook failed: %w", err)
	}
	setCreatedAtTimestamp(value, now)
	setUpdatedAtTimestamp(value, now)

	elem := reflect.ValueOf(value).Elem()
	args := plan.args
	for k, idx := range plan.fieldIdx {
		if len(idx) == 0 {
			if plan.addNowUpdatedAt && k == len(plan.fieldIdx)-1 {
				args[k] = now
				continue
			}
			return mutation, fmt.Errorf("field %s not found in model", plan.fields[k])
		}
		args[k] = elem.FieldByIndex(idx).Interface()
	}

	var lastID int64
	if t.db.DialectName() == "postgres" {
		if prepPG != nil {
			id, err := prepPG(ctx, args...)
			if err != nil {
				log.Errorf("Failed to execute save operation for %s: %v", t.info.TableName, err)
				return mutation, fmt.Errorf("database save operation failed: %w", err)
			}
			lastID = id
		} else {
			var returnedIDs []int64
			if err := executor.Select(ctx, &returnedIDs, plan.returningSQL, args...); err != nil {
				log.Errorf("Failed to execute save operation for %s: %v", t.info.TableName, err)
				return mutation, fmt.Errorf("database save operation failed: %w", err)
			}
			if len(returnedIDs) != 1 {
				return mutation, fmt.Errorf("database save operation failed: insert returned %d ids", len(returnedIDs))
			}
			lastID = returnedIDs[0]
		}
	} else {
		var (
			result sql.Result
			err    error
		)
		if prepExec != nil {
			result, err = prepExec(ctx, args...)
		} else {
			result, err = executor.Exec(ctx, plan.insertSQL, args...)
		}
		if err != nil {
			log.Errorf("Failed to execute save operation for %s: %v", t.info.TableName, err)
			return mutation, fmt.Errorf("database save operation failed: %w", err)
		}
		id, errID := result.LastInsertId()
		if errID != nil {
			log.Warnf("Could not get LastInsertId for %s: %v", t.info.TableName, errID)
		} else {
			lastID = id
		}
	}

	rv := reflect.ValueOf(value)
	if rv.IsValid() && rv.Elem().FieldByName("ID").CanSet() {
		if setter, ok := any(value).(interface{ SetID(int64) }); ok && lastID != 0 {
			setter.SetID(lastID)
		}
		setNewRecordFlagIfBaseModel(value, false)
	}
	mutation.applied = true
	if t.inTransaction() {
		if cloned, ok := t.txSession.recordSnapshot(t.info, value); ok {
			if typed, ok := cloned.(T); ok {
				mutation.cacheValue = typed
			}
		}
	}
	return mutation, nil
}

// saveManyWithExecutor processes values sequentially inside one transaction so
// generated primary keys are always mapped to the exact struct (without relying
// on non-guaranteed multi-row RETURNING row order) and duplicate object pointers
// observe their post-insert ID immediately on subsequent occurrences.
// When len(values) >= 2, it lazily prepares and reuses the single-row INSERT
// statement and pre-resolved field index plan across all new items.
func (t *Thing[T]) saveManyWithExecutor(ctx context.Context, executor sqlExecutor, values []T, beforeItem func(T), afterMutation func(saveMutation[T])) ([]saveMutation[T], error) {
	mutations := make([]saveMutation[T], 0, len(values))
	if len(values) == 1 {
		value := values[0]
		if beforeItem != nil {
			beforeItem(value)
		}
		mutation, err := t.saveWithExecutor(ctx, executor, value, true)
		if err != nil {
			return nil, fmt.Errorf("SaveMany item 0 failed: %w", err)
		}
		if mutation.applied {
			if afterMutation != nil {
				afterMutation(mutation)
			}
			mutations = append(mutations, mutation)
		}
		return mutations, nil
	}

	var (
		plan      *insertPlan
		prepExec  func(context.Context, ...interface{}) (sql.Result, error)
		prepPG    func(context.Context, ...interface{}) (int64, error)
		closeStmt func() error
	)
	defer func() {
		if closeStmt != nil {
			_ = closeStmt()
		}
	}()

	now := time.Now().Round(0)
	for i, value := range values {
		if beforeItem != nil {
			beforeItem(value)
		}
		var (
			mutation saveMutation[T]
			err      error
		)
		if isNewNonNilModel(value) {
			if plan == nil {
				plan, err = t.buildInsertPlan()
				if err != nil {
					return nil, fmt.Errorf("SaveMany item %d failed: %w", i, err)
				}
				if t.db.DialectName() == "postgres" {
					if p, ok := executor.(txInsertReturningPreparer); ok {
						prepPG, closeStmt, err = p.PrepareInsertReturningID(ctx, plan.returningSQL)
						if err != nil {
							return nil, fmt.Errorf("SaveMany item %d failed: %w", i, err)
						}
					}
				} else {
					if p, ok := executor.(txExecPreparer); ok {
						prepExec, closeStmt, err = p.PrepareExec(ctx, plan.insertSQL)
						if err != nil {
							return nil, fmt.Errorf("SaveMany item %d failed: %w", i, err)
						}
					}
				}
			}
			mutation, err = t.saveNewOneWithPlan(ctx, executor, value, plan, prepExec, prepPG, now)
		} else {
			mutation, err = t.saveWithExecutor(ctx, executor, value, true)
		}
		if err != nil {
			return nil, fmt.Errorf("SaveMany item %d failed: %w", i, err)
		}
		if mutation.applied {
			if afterMutation != nil {
				afterMutation(mutation)
			}
			mutations = append(mutations, mutation)
		}
	}
	return mutations, nil
}

// SaveMany creates or updates records in a single database transaction using
// prepared per-row INSERT statements for exact primary key mapping (without
// assuming multi-row RETURNING order on SQLite/PostgreSQL or contiguous IDs on
// MySQL) and exact duplicate-pointer semantics.
// Model and query caches are updated only after the transaction commits.
func (t *Thing[T]) SaveMany(values []T) error {
	if len(values) == 0 {
		return nil
	}
	if t.db == nil || t.cache == nil {
		return errors.New("thing not properly initialized with DBAdapter and CacheClient")
	}
	if t.inTransaction() {
		t.txSession.ensureTableWrite(t.info.TableName)
		_, err := t.saveManyWithExecutor(t.ctx, t.txExecutor(), values, func(value T) {
			rv := reflect.ValueOf(value)
			if rv.IsValid() && rv.Kind() == reflect.Pointer && !rv.IsNil() && value.GetID() != 0 {
				t.txSession.acquireWriteToken(t.info.TableName, generateCacheKey(t.info.TableName, value.GetID()))
			}
		}, func(mutation saveMutation[T]) {
			t.registerTxSave(mutation)
		})
		return err
	}

	tx, err := t.db.BeginTx(t.ctx, nil)
	if err != nil {
		return fmt.Errorf("SaveMany begin transaction failed: %w", err)
	}
	globalTableCacheGuard.beginTableWrite(t.info.TableName)
	writeTokens := make(map[string]modelWriteToken, len(values))
	committed := false
	defer func() {
		if !committed {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				log.Warnf("SaveMany rollback failed: %v", rollbackErr)
			}
			for cacheKey := range writeTokens {
				globalModelCacheGuard.abortWrite(cacheKey)
			}
			globalTableCacheGuard.abortTableWrite(t.info.TableName)
		}
	}()

	modelActions := make(map[string]saveMutation[T], len(values))
	mutations, err := t.saveManyWithExecutor(t.ctx, tx, values, func(value T) {
		rv := reflect.ValueOf(value)
		if rv.IsValid() && rv.Kind() == reflect.Pointer && !rv.IsNil() && value.GetID() != 0 {
			cacheKey := generateCacheKey(t.info.TableName, value.GetID())
			if _, ok := writeTokens[cacheKey]; !ok {
				writeTokens[cacheKey] = globalModelCacheGuard.beginWrite(t.info.TableName, cacheKey)
			}
		}
	}, func(mutation saveMutation[T]) {
		cacheKey := generateCacheKey(t.info.TableName, mutation.value.GetID())
		if _, ok := writeTokens[cacheKey]; !ok {
			writeTokens[cacheKey] = globalModelCacheGuard.beginWrite(t.info.TableName, cacheKey)
		}
		modelActions[cacheKey] = mutation
	})
	if err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("SaveMany commit failed: %w", err)
	}
	committed = true

	defer func() {
		for cacheKey := range writeTokens {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
		globalTableCacheGuard.endTableWrite(t.info.TableName)
	}()

	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	for cacheKey, mutation := range modelActions {
		token, hasToken := writeTokens[cacheKey]
		delete(writeTokens, cacheKey)
		t.applySaveModelCache(t.ctx, mutation, cacheKey, token, hasToken, false)
	}
	for _, mutation := range mutations {
		t.invalidateAndTriggerSaveHooks(t.ctx, mutation)
	}
	return nil
}

// SoftDelete performs a soft delete on the record by setting the 'deleted' flag to true
// and updating the 'updated_at' timestamp. It uses saveInternal to persist only these changes.
func (t *Thing[T]) SoftDelete(value T) error {
	id := value.GetID()
	if id == 0 {
		return errors.New("SoftDelete: cannot soft delete record with zero ID")
	}

	// --- Trigger BeforeSoftDelete hook ---
	if err := triggerEvent(t.ctx, EventTypeBeforeSoftDelete, value, nil); err != nil {
		return fmt.Errorf("BeforeSoftDelete hook failed: %w", err)
	}

	// Mark for soft deletion
	now := time.Now()
	// Set Deleted = true and UpdatedAt = now using reflection
	val := reflect.ValueOf(value).Elem()
	deletedField := val.FieldByName("Deleted")
	if deletedField.IsValid() && deletedField.CanSet() {
		deletedField.SetBool(true)
	} else {
		log.Errorf("SoftDelete: could not set Deleted field via reflection for %T, val=%+v", value, val.Interface())
		return errors.New("SoftDelete: could not set Deleted field via reflection")
	}
	updatedAtField := val.FieldByName("UpdatedAt")
	if updatedAtField.IsValid() && updatedAtField.CanSet() {
		updatedAtField.Set(reflect.ValueOf(now))
	} else {
		log.Warnf("SoftDelete could not set UpdatedAt via reflection for %s ID %d", t.info.TableName, id)
	}

	// Call saveInternal - it will detect only Deleted and UpdatedAt changed
	err := t.saveInternal(t.ctx, value)
	if err != nil {
		return fmt.Errorf("SoftDelete failed during save operation: %w", err)
	}
	if t.inTransaction() {
		t.txSession.addFinalizer(func(ctx context.Context) error {
			if errHook := triggerEvent(ctx, EventTypeAfterSoftDelete, value, nil); errHook != nil {
				log.Warnf("AfterSoftDelete hook failed: %v", errHook)
				return errHook
			}
			return nil
		})
		return nil
	}

	// --- Trigger AfterSoftDelete hook (only if save succeeded) ---
	if errHook := triggerEvent(t.ctx, EventTypeAfterSoftDelete, value, nil); errHook != nil {
		log.Warnf("AfterSoftDelete hook failed: %v", errHook)
	}

	return nil // Success
}

// Delete performs a hard delete on the record from the database.
func (t *Thing[T]) Delete(value T) error {
	// Call the internal hard delete logic
	return t.deleteInternal(t.ctx, value)
}

// DeleteMany hard-deletes records in a single database transaction.
// Model and query caches are invalidated only after the transaction commits.
func (t *Thing[T]) DeleteMany(values []T) error {
	if len(values) == 0 {
		return nil
	}
	if t.inTransaction() {
		for i, value := range values {
			if err := t.Delete(value); err != nil {
				return fmt.Errorf("DeleteMany item %d failed: %w", i, err)
			}
		}
		return nil
	}
	if t.db == nil || t.cache == nil {
		return errors.New("thing not properly initialized with DBAdapter and CacheClient")
	}

	tx, err := t.db.BeginTx(t.ctx, nil)
	if err != nil {
		return fmt.Errorf("DeleteMany begin transaction failed: %w", err)
	}
	globalTableCacheGuard.beginTableWrite(t.info.TableName)
	writeTokens := make(map[string]modelWriteToken, len(values))
	committed := false
	defer func() {
		if !committed {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				log.Warnf("DeleteMany rollback failed: %v", rollbackErr)
			}
			for cacheKey := range writeTokens {
				globalModelCacheGuard.abortWrite(cacheKey)
			}
			globalTableCacheGuard.abortTableWrite(t.info.TableName)
		}
	}()

	deletedValues := make([]T, 0, len(values))
	for i, value := range values {
		modelValue := reflect.ValueOf(value)
		if !modelValue.IsValid() || (modelValue.Kind() == reflect.Pointer && modelValue.IsNil()) {
			return fmt.Errorf("DeleteMany item %d failed: value (model pointer) is nil", i)
		}

		id := value.GetID()
		if id == 0 {
			return fmt.Errorf("DeleteMany item %d failed: cannot delete record with zero ID", i)
		}
		if modelValue.IsValid() {
			if err := triggerEvent(t.ctx, EventTypeBeforeDelete, value, nil); err != nil {
				return fmt.Errorf("DeleteMany item %d BeforeDelete hook failed: %w", i, err)
			}
		}

		cacheKey := generateCacheKey(t.info.TableName, id)
		if _, ok := writeTokens[cacheKey]; !ok {
			writeTokens[cacheKey] = globalModelCacheGuard.beginWrite(t.info.TableName, cacheKey)
		}

		query := t.db.Builder().BuildDeleteSQL(t.info.TableName, t.info.PkName)
		result, err := tx.Exec(t.ctx, query, id)
		if err != nil {
			return fmt.Errorf("DeleteMany item %d database delete failed: %w", i, err)
		}
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return fmt.Errorf("DeleteMany item %d failed: %w", i, common.ErrNotFound)
		}
		deletedValues = append(deletedValues, value)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("DeleteMany commit failed: %w", err)
	}
	committed = true

	defer func() {
		for cacheKey := range writeTokens {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
		globalTableCacheGuard.endTableWrite(t.info.TableName)
	}()

	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	var firstErr error
	for _, value := range deletedValues {
		cacheKey := generateCacheKey(t.info.TableName, value.GetID())
		_, hasToken := writeTokens[cacheKey]
		delete(writeTokens, cacheKey)
		if hasToken {
			if err := t.applyDeleteModelCache(t.ctx, cacheKey, true); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		t.invalidateAndTriggerDeleteHooks(t.ctx, value)
	}
	return firstErr
}

// byIDsFromExecutor fetches models by primary key directly from the given
// transaction executor in deduplicated batches without touching shared cache
// or the global DB connection.
func (t *Thing[T]) byIDsFromExecutor(ctx context.Context, executor sqlExecutor, ids []int64) (map[int64]T, error) {
	results := make(map[int64]T, len(ids))
	if len(ids) == 0 {
		return results, nil
	}
	if executor == nil {
		return nil, errors.New("byIDsFromExecutor: executor is nil")
	}
	for _, id := range ids {
		if id <= 0 {
			return nil, errors.New("invalid ID provided (must be > 0)")
		}
	}

	uniqueIDs := deduplicateInt64s(ids)
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	if modelType.Kind() != reflect.Pointer {
		return nil, fmt.Errorf("byIDsFromExecutor: modelType must be a pointer to struct, got %s", modelType.Kind())
	}
	elemType := modelType.Elem()
	sliceType := reflect.SliceOf(elemType)
	baseSelect := t.db.Builder().BuildSelectSQL(t.info.TableName, t.info.Columns)
	quotedPK := quoteIdentifier(t.db.DialectName(), t.info.PkName)

	for i := 0; i < len(uniqueIDs); i += ByIDBatchSize {
		end := i + ByIDBatchSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		batchIDs := uniqueIDs[i:end]
		placeholders := strings.Repeat("?,", len(batchIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]interface{}, len(batchIDs))
		for j, id := range batchIDs {
			args[j] = id
		}

		query := fmt.Sprintf("%s WHERE %s IN (%s)", baseSelect, quotedPK, placeholders)
		sliceVal := reflect.New(sliceType).Elem()
		if err := executor.Select(ctx, sliceVal.Addr().Interface(), query, args...); err != nil {
			log.Errorf("tx fetching batch [%d:%d] (%d ids) for %s failed: %v", i, end, len(batchIDs), t.info.TableName, err)
			return nil, fmt.Errorf("tx fetch %s batch [%d:%d] (%d ids) failed: %w", t.info.TableName, i, end, len(batchIDs), err)
		}

		for j := 0; j < sliceVal.Len(); j++ {
			modelPtr := sliceVal.Index(j).Addr().Interface()
			model, ok := modelPtr.(T)
			if !ok {
				continue
			}
			id := model.GetID()
			if id == 0 {
				continue
			}
			setNewRecordFlagIfBaseModel(modelPtr, false)
			if t.inTransaction() {
				t.txSession.recordSnapshot(t.info, modelPtr)
			}
			results[id] = model
		}
	}
	return results, nil
}

// ByIDs retrieves multiple records by their primary keys and optionally preloads relations.
func (t *Thing[T]) ByIDs(ids []int64, preloads ...string) (map[int64]T, error) {
	if t.inTransaction() {
		return t.byIDsFromExecutor(t.ctx, t.txExecutor(), ids)
	}
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	resultsMapReflect, err := fetchModelsByIDsInternal(t.ctx, t.cache, t.db, t.info, modelType, ids)
	if err != nil {
		return nil, fmt.Errorf("ByIDs failed during internal fetch: %w", err)
	}

	// Convert map[int64]reflect.Value (containing T) to map[int64]T
	resultsMapTyped := make(map[int64]T, len(resultsMapReflect))
	// Also collect results in a slice for preloading
	resultsSliceForPreload := make([]T, 0, len(resultsMapReflect))
	for id, modelVal := range resultsMapReflect {
		if typedModel, ok := modelVal.Interface().(T); ok {
			resultsMapTyped[id] = typedModel
			resultsSliceForPreload = append(resultsSliceForPreload, typedModel)
		} else {
			log.Warnf("ByIDs: Could not assert type for ID %d", id)
			log.Debugf("modelVal.Interface() type: %T, reflect.TypeOf((*T)(nil)).Elem(): %v", modelVal.Interface(), reflect.TypeOf((*T)(nil)).Elem())
		}
	}

	// Apply preloads if requested
	if len(preloads) > 0 && len(resultsSliceForPreload) > 0 {
		for _, preloadName := range preloads {
			if preloadErr := t.preloadRelations(t.ctx, resultsSliceForPreload, preloadName); preloadErr != nil {
				return nil, fmt.Errorf("ByIDs preload %s failed: %w", preloadName, preloadErr)
			}
		}
	}

	return resultsMapTyped, nil
}
