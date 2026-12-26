package thing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	log "github.com/burugo/thing/internal/logging"

	"github.com/burugo/thing/common"
	"github.com/burugo/thing/internal/schema"
	"github.com/burugo/thing/internal/utils"
)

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
	// A hook can panic before the model cache takes ownership of the token.
	defer globalTableCacheGuard.endTableWrite(t.info.TableName)
	pending := hasToken
	defer func() {
		if pending {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
	}()
	mutation, err := t.saveWithExecutor(ctx, t.db, value, false)
	if err != nil || !mutation.applied {
		return err
	}
	if testHookAfterSaveDBBeforeFinalize != nil {
		testHookAfterSaveDBBeforeFinalize(ctx, t.info.TableName)
	}
	safeCreate := !hasToken && globalTableCacheGuard.isCleanSingleWriter(t.info.TableName, tableStartEpoch)
	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	pending = false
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
		globalTableCacheGuard.endTableWrite(tableName)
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
