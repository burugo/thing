package thing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/burugo/thing/common"
	log "github.com/burugo/thing/internal/logging"
)

// Optional internal interfaces implemented by database drivers to reuse
// prepared statements within SaveMany without changing the public Tx interface.
type txExecPreparer interface {
	PrepareExec(ctx context.Context, query string) (func(context.Context, ...interface{}) (sql.Result, error), func() error, error)
}

type txInsertReturningPreparer interface {
	PrepareInsertReturningID(ctx context.Context, query string) (func(context.Context, ...interface{}) (int64, error), func() error, error)
}

type insertPlan struct {
	fields          []string
	fieldIdx        [][]int
	addNowUpdatedAt bool
	insertSQL       string
	returningSQL    string
	args            []interface{}
	exec            func(context.Context, ...interface{}) (sql.Result, error)
	returningID     func(context.Context, ...interface{}) (int64, error)
	closeStmt       func() error
}

func (t *Thing[T]) buildInsertPlan(ctx context.Context, executor sqlExecutor) (*insertPlan, error) {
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
			fieldIdx[i] = sf.Index
		}
	}

	insertSQL := t.db.Builder().BuildInsertSQL(t.info.TableName, cols)
	returningSQL := ""
	if t.db.DialectName() == "postgres" {
		returningSQL = fmt.Sprintf("%s RETURNING %s", insertSQL, quoteIdentifier(t.db.DialectName(), t.info.PkName))
	}
	plan := &insertPlan{
		fields:          fields,
		fieldIdx:        fieldIdx,
		addNowUpdatedAt: addNowUpdatedAt,
		insertSQL:       insertSQL,
		returningSQL:    returningSQL,
		args:            make([]interface{}, len(cols)),
	}
	var err error
	if returningSQL != "" {
		if preparer, ok := executor.(txInsertReturningPreparer); ok {
			plan.returningID, plan.closeStmt, err = preparer.PrepareInsertReturningID(ctx, returningSQL)
		}
	} else if preparer, ok := executor.(txExecPreparer); ok {
		plan.exec, plan.closeStmt, err = preparer.PrepareExec(ctx, insertSQL)
	}
	return plan, err
}

func (t *Thing[T]) saveNewOneWithPlan(
	ctx context.Context,
	executor sqlExecutor,
	value T,
	plan *insertPlan,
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
	if plan.returningSQL != "" {
		if plan.returningID != nil {
			id, err := plan.returningID(ctx, args...)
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
		if plan.exec != nil {
			result, err = plan.exec(ctx, args...)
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
	return mutation, nil
}

// saveManyWithExecutor processes values sequentially inside one transaction so
// generated primary keys are always mapped to the exact struct (without relying
// on non-guaranteed multi-row RETURNING row order) and duplicate object pointers
// observe their post-insert ID immediately on subsequent occurrences.
// When len(values) >= 2, it lazily prepares and reuses the single-row INSERT
// statement and pre-resolved field index plan across all new items.
func (t *Thing[T]) saveManyWithExecutor(ctx context.Context, executor sqlExecutor, values []T,
	acquire func(tableName, cacheKey string), afterMutation func(saveMutation[T]),
) error {
	var plan *insertPlan
	defer func() {
		if plan != nil && plan.closeStmt != nil {
			_ = plan.closeStmt()
		}
	}()
	now := time.Now().Round(0)
	for i, value := range values {
		rv := reflect.ValueOf(value)
		valid := rv.Kind() == reflect.Pointer && !rv.IsNil()
		var id int64
		if valid {
			id = value.GetID()
			if id != 0 {
				acquire(t.info.TableName, generateCacheKey(t.info.TableName, id))
			}
		}
		var (
			mutation saveMutation[T]
			err      error
		)
		if len(values) > 1 && valid && id == 0 {
			if plan == nil {
				plan, err = t.buildInsertPlan(ctx, executor)
				if err != nil {
					return fmt.Errorf("SaveMany item %d failed: %w", i, err)
				}
			}
			mutation, err = t.saveNewOneWithPlan(ctx, executor, value, plan, now)
		} else {
			mutation, err = t.saveWithExecutor(ctx, executor, value, true)
		}
		if err != nil {
			return fmt.Errorf("SaveMany item %d failed: %w", i, err)
		}
		if mutation.applied {
			afterMutation(mutation)
		}
	}
	return nil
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
		return t.saveManyWithExecutor(t.ctx, t.txExecutor(), values, t.txSession.acquireWriteToken, t.registerTxSave)
	}

	tx, err := t.db.BeginTx(t.ctx, nil)
	if err != nil {
		return fmt.Errorf("SaveMany begin transaction failed: %w", err)
	}
	globalTableCacheGuard.beginTableWrite(t.info.TableName)
	writeTokens := make(modelWriteTokens, len(values))
	committed := false
	defer func() {
		if !committed {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				log.Warnf("SaveMany rollback failed: %v", rollbackErr)
			}
		}
		writeTokens.releaseRemaining()
		globalTableCacheGuard.endTableWrite(t.info.TableName)
	}()

	modelActions := make(map[string]saveMutation[T], len(values))
	// Hooks run in input order, but only the last mutation of each key
	// should populate the model cache.
	mutations := make([]saveMutation[T], 0, len(values))
	err = t.saveManyWithExecutor(t.ctx, tx, values, writeTokens.acquire, func(mutation saveMutation[T]) {
		mutations = append(mutations, mutation)
		cacheKey := generateCacheKey(t.info.TableName, mutation.value.GetID())
		writeTokens.acquire(t.info.TableName, cacheKey)
		modelActions[cacheKey] = mutation
	})
	if err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("SaveMany commit failed: %w", err)
	}
	committed = true

	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	for cacheKey, mutation := range modelActions {
		token, hasToken := writeTokens.take(cacheKey)
		t.applySaveModelCache(t.ctx, mutation, cacheKey, token, hasToken, false)
	}
	for _, mutation := range mutations {
		t.invalidateAndTriggerSaveHooks(t.ctx, mutation)
	}
	return nil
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
	writeTokens := make(modelWriteTokens, len(values))
	committed := false
	defer func() {
		if !committed {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				log.Warnf("DeleteMany rollback failed: %v", rollbackErr)
			}
		}
		writeTokens.releaseRemaining()
		globalTableCacheGuard.endTableWrite(t.info.TableName)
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
		writeTokens.acquire(t.info.TableName, cacheKey)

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

	globalTableCacheGuard.barrierBeforeInvalidate(t.info.TableName)
	var firstErr error
	for _, value := range deletedValues {
		cacheKey := generateCacheKey(t.info.TableName, value.GetID())
		_, hasToken := writeTokens.take(cacheKey)
		if hasToken {
			if err := t.applyDeleteModelCache(t.ctx, cacheKey, true); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		t.invalidateAndTriggerDeleteHooks(t.ctx, value)
	}
	return firstErr
}
