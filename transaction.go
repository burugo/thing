package thing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/burugo/thing/common"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/internal/schema"
	"github.com/burugo/thing/internal/utils"
)

type transactionContextKey struct{}

// testHookAfterTxCommit is an unexported test hook invoked after dbTx.Commit()
// succeeds and before session.finalize(ctx) runs. Nil in production.
var testHookAfterTxCommit func(ctx context.Context)

type txSnapshotKey struct {
	table string
	id    int64
}

type txModelAction struct {
	tableName string
	apply     func(ctx context.Context, token modelWriteToken, hasToken bool) error
}

// TxSession represents an active Thing-managed transaction. Use UseTx to obtain
// model handles bound to this session. Raw SQL writes should call Touch so Thing
// can invalidate affected table caches after commit.
type TxSession struct {
	db    DBAdapter
	cache CacheClient
	tx    Tx
	ctx   context.Context

	mu           sync.Mutex
	finalizers   []func(context.Context) error
	touched      map[string]struct{}
	touchedInv   map[string]struct{}
	writeTokens  map[string]modelWriteToken
	tableWrites  map[string]uint64
	modelActions map[string]txModelAction
	snapshots    map[txSnapshotKey]interface{}
	aborted      bool
}

// Context returns the context associated with this transaction.
func (tx *TxSession) Context() context.Context {
	if tx == nil || tx.ctx == nil {
		return context.Background()
	}
	return tx.ctx
}

// Exec executes raw SQL within the transaction. Call Touch for tables modified
// by this raw SQL so caches are invalidated after commit.
func (tx *TxSession) Exec(query string, args ...interface{}) (sql.Result, error) {
	if tx == nil || tx.tx == nil {
		return nil, errors.New("tx session exec: transaction is nil")
	}
	res, err := tx.tx.Exec(tx.Context(), query, args...)
	// Raw SQL may modify any table; drop cached in-tx snapshots unconditionally.
	tx.clearAllSnapshots()
	return res, err
}

// Touch declares that raw SQL in the transaction modified the given tables.
// After a successful commit, Thing performs table-level cache invalidation for them.
func (tx *TxSession) Touch(tableNames ...string) {
	if tx == nil {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.touched == nil {
		tx.touched = make(map[string]struct{})
	}
	for _, tableName := range tableNames {
		if tableName == "" {
			continue
		}
		tx.touched[tableName] = struct{}{}
		tx.ensureTableWriteLocked(tableName)
		if tx.touchedInv == nil {
			tx.touchedInv = make(map[string]struct{})
		}
		if _, ok := tx.touchedInv[tableName]; !ok {
			tx.touchedInv[tableName] = struct{}{}
			globalTableCacheGuard.beginTableModelInvalidation(tableName)
		}
		tx.clearTableSnapshotsLocked(tableName)
	}
}

// canReuseSnapshots returns true only for dialects whose default transaction
// isolation prevents concurrent external writes from making an in-tx snapshot
// stale for diffing (SQLite provides serializable/snapshot isolation).
// PostgreSQL defaults to READ COMMITTED and MySQL InnoDB UPDATE uses current
// read, so non-SQLite dialects conservatively re-read from the executor.
func (tx *TxSession) canReuseSnapshots() bool {
	return tx != nil && tx.db != nil && tx.db.DialectName() == "sqlite"
}

type snapshotFieldSpec struct {
	index      []int
	needsClone bool
	strict     bool
}

var (
	snapshotFieldPlanCache sync.Map // map[reflect.Type][]snapshotFieldSpec
	snapshotTimeType       = reflect.TypeOf(time.Time{})
)

func fieldNeedsDeepClone(t reflect.Type) bool {
	if t == snapshotTimeType {
		return false
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return false
	default:
		return true
	}
}

func getSnapshotFieldPlan(info *schema.ModelInfo, modelType reflect.Type) []snapshotFieldSpec {
	if cached, ok := snapshotFieldPlanCache.Load(modelType); ok {
		return cached.([]snapshotFieldSpec)
	}
	specs := make([]snapshotFieldSpec, 0, len(info.CompareFields)+len(info.Fields))
	copiedFields := make(map[string]struct{}, len(info.CompareFields))
	// Include every CompareFields entry (including diff:"-" persisted columns)
	// so both snapshots and tx post-commit cache values remain complete.
	for _, f := range info.CompareFields {
		if len(f.Index) == 0 {
			continue
		}
		specs = append(specs, snapshotFieldSpec{
			index:      f.Index,
			needsClone: fieldNeedsDeepClone(f.Type),
			strict:     true,
		})
		copiedFields[f.GoName] = struct{}{}
	}
	for _, fieldName := range info.Fields {
		if _, ok := copiedFields[fieldName]; ok {
			continue
		}
		sf, ok := modelType.FieldByName(fieldName)
		if !ok || len(sf.Index) == 0 {
			continue
		}
		specs = append(specs, snapshotFieldSpec{
			index:      sf.Index,
			needsClone: fieldNeedsDeepClone(sf.Type),
			strict:     false,
		})
	}
	snapshotFieldPlanCache.Store(modelType, specs)
	return specs
}

func cloneModelForSnapshot(info *schema.ModelInfo, model interface{}) (interface{}, bool) {
	if info == nil || model == nil {
		return nil, false
	}
	rv := reflect.ValueOf(model)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return nil, false
	}
	srcElem := rv.Elem()
	if srcElem.Kind() != reflect.Struct {
		return nil, false
	}
	modelType := srcElem.Type()
	dstPtr := reflect.New(modelType)
	dstElem := dstPtr.Elem()

	for _, spec := range getSnapshotFieldPlan(info, modelType) {
		srcField := srcElem.FieldByIndex(spec.index)
		dstField := dstElem.FieldByIndex(spec.index)
		if !srcField.IsValid() || !dstField.IsValid() || !dstField.CanSet() || !srcField.CanInterface() {
			if spec.strict {
				return nil, false
			}
			continue
		}
		if !spec.needsClone {
			dstField.Set(srcField)
			continue
		}
		clonedVal, err := utils.CloneForCache(srcField.Interface())
		if err != nil {
			return nil, false
		}
		if clonedVal == nil {
			dstField.Set(reflect.Zero(dstField.Type()))
			continue
		}
		cv := reflect.ValueOf(clonedVal)
		if !cv.Type().AssignableTo(dstField.Type()) {
			return nil, false
		}
		dstField.Set(cv)
	}
	setNewRecordFlagIfBaseModel(dstPtr.Interface(), false)
	return dstPtr.Interface(), true
}

// recordSnapshot stores an isolated immutable clone of model in the transaction
// snapshot map and returns it so callers (e.g. registerTxSave) can reuse it
// without cloning the same model twice.
func (tx *TxSession) recordSnapshot(info *schema.ModelInfo, model interface{}) (interface{}, bool) {
	if !tx.canReuseSnapshots() || info == nil || model == nil {
		return nil, false
	}
	m, ok := model.(Model)
	if !ok {
		return nil, false
	}
	id := m.GetID()
	if id <= 0 {
		return nil, false
	}
	cloned, ok := cloneModelForSnapshot(info, model)
	if !ok {
		return nil, false
	}
	tx.mu.Lock()
	if tx.snapshots == nil {
		tx.snapshots = make(map[txSnapshotKey]interface{})
	}
	tx.snapshots[txSnapshotKey{table: info.TableName, id: id}] = cloned
	tx.mu.Unlock()
	return cloned, true
}

// loadSnapshot returns the stored immutable snapshot directly. Callers must
// treat the returned model as read-only; subsequent writes replace the map
// entry with a fresh clone rather than mutating it in place.
func (tx *TxSession) loadSnapshot(info *schema.ModelInfo, table string, id int64) (interface{}, bool) {
	if !tx.canReuseSnapshots() || info == nil || id <= 0 {
		return nil, false
	}
	tx.mu.Lock()
	stored, ok := tx.snapshots[txSnapshotKey{table: table, id: id}]
	tx.mu.Unlock()
	if !ok || stored == nil {
		return nil, false
	}
	return stored, true
}

func (tx *TxSession) deleteSnapshot(table string, id int64) {
	if tx == nil || id <= 0 {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	delete(tx.snapshots, txSnapshotKey{table: table, id: id})
}

func (tx *TxSession) clearAllSnapshots() {
	if tx == nil {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.snapshots = nil
}

func (tx *TxSession) clearTableSnapshotsLocked(table string) {
	for k := range tx.snapshots {
		if k.table == table {
			delete(tx.snapshots, k)
		}
	}
}

func (tx *TxSession) ensureTableWriteLocked(tableName string) {
	if tableName == "" {
		return
	}
	if tx.tableWrites == nil {
		tx.tableWrites = make(map[string]uint64)
	}
	if _, ok := tx.tableWrites[tableName]; ok {
		return
	}
	tx.tableWrites[tableName] = globalTableCacheGuard.beginTableWrite(tableName)
}

func (tx *TxSession) ensureTableWrite(tableName string) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.ensureTableWriteLocked(tableName)
}

func (tx *TxSession) acquireWriteToken(tableName, cacheKey string) {
	if cacheKey == "" {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.writeTokens == nil {
		tx.writeTokens = make(map[string]modelWriteToken)
	}
	if _, ok := tx.writeTokens[cacheKey]; ok {
		return
	}
	tx.writeTokens[cacheKey] = globalModelCacheGuard.beginWrite(tableName, cacheKey)
}

func (tx *TxSession) setModelAction(cacheKey, tableName string, apply func(ctx context.Context, token modelWriteToken, hasToken bool) error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.modelActions == nil {
		tx.modelActions = make(map[string]txModelAction)
	}
	tx.modelActions[cacheKey] = txModelAction{tableName: tableName, apply: apply}
}

func (tx *TxSession) abort() {
	tx.mu.Lock()
	if tx.aborted {
		tx.mu.Unlock()
		return
	}
	tx.aborted = true
	tokens := tx.writeTokens
	tables := tx.tableWrites
	touchedInv := tx.touchedInv
	tx.writeTokens = nil
	tx.tableWrites = nil
	tx.touchedInv = nil
	tx.modelActions = nil
	tx.finalizers = nil
	tx.snapshots = nil
	tx.mu.Unlock()

	for cacheKey := range tokens {
		globalModelCacheGuard.abortWrite(cacheKey)
	}
	for tableName := range touchedInv {
		globalTableCacheGuard.abortTableModelInvalidation(tableName)
	}
	for tableName := range tables {
		globalTableCacheGuard.abortTableWrite(tableName)
	}
}

func (tx *TxSession) addFinalizer(fn func(context.Context) error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.finalizers = append(tx.finalizers, fn)
}

func (tx *TxSession) finalize(ctx context.Context) error {
	tx.mu.Lock()
	finalizers := append([]func(context.Context) error(nil), tx.finalizers...)
	tables := make([]string, 0, len(tx.touched))
	for tableName := range tx.touched {
		tables = append(tables, tableName)
	}
	tokens := tx.writeTokens
	tableWrites := tx.tableWrites
	touchedInv := tx.touchedInv
	modelActions := tx.modelActions
	tx.writeTokens = nil
	tx.tableWrites = nil
	tx.touchedInv = nil
	tx.modelActions = nil
	tx.finalizers = nil
	tx.snapshots = nil
	tx.mu.Unlock()

	// Drain in-flight query cache readers before deleting any query keys.
	allTables := make(map[string]struct{}, len(tableWrites)+len(tables))
	for tableName := range tableWrites {
		allTables[tableName] = struct{}{}
	}
	for _, tableName := range tables {
		allTables[tableName] = struct{}{}
	}
	for tableName := range allTables {
		globalTableCacheGuard.barrierBeforeInvalidate(tableName)
	}

	defer func() {
		for cacheKey := range tokens {
			globalModelCacheGuard.abortWrite(cacheKey)
		}
		for tableName := range touchedInv {
			globalTableCacheGuard.endTableModelInvalidation(tableName)
		}
		for tableName := range tableWrites {
			globalTableCacheGuard.endTableWrite(tableName)
		}
	}()

	var firstErr error
	for cacheKey, action := range modelActions {
		token, hasToken := tokens[cacheKey]
		delete(tokens, cacheKey)
		if err := action.apply(ctx, token, hasToken); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, finalize := range finalizers {
		if err := finalize(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, tableName := range tables {
		if err := invalidateTableCachesWithCache(ctx, tx.cache, tableName); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Transaction runs fn inside a database transaction. ORM writes performed via
// UseTx are finalized in caches only after a successful commit; rollback or panic
// skips cache finalization. Nested transactions are not supported in V1.
func Transaction(ctx context.Context, fn func(tx *TxSession) error) (err error) {
	if fn == nil {
		return errors.New("transaction: fn must be non-nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(transactionContextKey{}).(*TxSession); ok {
		return errors.New("nested transaction is not supported")
	}

	configMutex.RLock()
	db := globalDB
	cacheClient := globalCache
	configured := isConfigured
	configMutex.RUnlock()
	if !configured || db == nil {
		return errors.New("thing transaction called before thing.Configure")
	}
	if cacheClient == nil {
		cacheClient = DefaultLocalCache
	}

	dbTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("transaction begin failed: %w", err)
	}
	session := &TxSession{
		db:      db,
		cache:   cacheClient,
		tx:      dbTx,
		touched: make(map[string]struct{}),
	}
	session.ctx = context.WithValue(ctx, transactionContextKey{}, session)

	committed := false
	defer func() {
		if recovered := recover(); recovered != nil {
			if !committed {
				_ = dbTx.Rollback()
				session.abort()
			}
			panic(recovered)
		}
		if !committed {
			if rollbackErr := dbTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) && err == nil {
				err = fmt.Errorf("transaction rollback failed: %w", rollbackErr)
			}
			session.abort()
		}
	}()

	if err = fn(session); err != nil {
		return err
	}
	if err = dbTx.Commit(); err != nil {
		return fmt.Errorf("transaction commit failed: %w", err)
	}
	committed = true
	if testHookAfterTxCommit != nil {
		testHookAfterTxCommit(ctx)
	}
	if err = session.finalize(ctx); err != nil {
		return fmt.Errorf("transaction cache finalization failed: %w", err)
	}
	return nil
}

// UseTx returns a Thing handle bound to an active TxSession. Writes are executed
// in the transaction and cache finalization is deferred until commit; reads use
// the transaction executor and bypass cache.
func UseTx[T Model](tx *TxSession) (*Thing[T], error) {
	if tx == nil || tx.db == nil || tx.tx == nil {
		return nil, errors.New("use tx: transaction session is nil or inactive")
	}
	t, err := New[T](tx.db, tx.cache)
	if err != nil {
		return nil, err
	}
	t.ctx = tx.Context()
	t.txSession = tx
	return t, nil
}

func (t *Thing[T]) inTransaction() bool {
	return t != nil && t.txSession != nil && t.txSession.tx != nil
}

func (t *Thing[T]) txExecutor() Tx {
	if !t.inTransaction() {
		return nil
	}
	return t.txSession.tx
}

func (t *Thing[T]) registerTxSave(mutation saveMutation[T]) {
	if !t.inTransaction() || !mutation.applied {
		return
	}
	cacheValRV := reflect.ValueOf(mutation.cacheValue)
	if !cacheValRV.IsValid() || (cacheValRV.Kind() == reflect.Pointer && cacheValRV.IsNil()) {
		if cloned, ok := cloneModelForSnapshot(t.info, mutation.value); ok {
			if typed, ok := cloned.(T); ok {
				mutation.cacheValue = typed
			}
		}
	}
	t.txSession.ensureTableWrite(t.info.TableName)
	cacheKey := generateCacheKey(t.info.TableName, mutation.value.GetID())
	t.txSession.acquireWriteToken(t.info.TableName, cacheKey)
	t.txSession.setModelAction(cacheKey, t.info.TableName, func(ctx context.Context, token modelWriteToken, hasToken bool) error {
		t.applySaveModelCache(ctx, mutation, cacheKey, token, hasToken, false)
		return nil
	})
	t.txSession.addFinalizer(func(ctx context.Context) error {
		t.invalidateAndTriggerSaveHooks(ctx, mutation)
		return nil
	})
}

func (t *Thing[T]) registerTxDelete(value T) {
	if !t.inTransaction() {
		return
	}
	t.txSession.ensureTableWrite(t.info.TableName)
	cacheKey := generateCacheKey(t.info.TableName, value.GetID())
	t.txSession.acquireWriteToken(t.info.TableName, cacheKey)
	t.txSession.setModelAction(cacheKey, t.info.TableName, func(ctx context.Context, _ modelWriteToken, hasToken bool) error {
		return t.applyDeleteModelCache(ctx, cacheKey, hasToken)
	})
	t.txSession.addFinalizer(func(ctx context.Context) error {
		t.invalidateAndTriggerDeleteHooks(ctx, value)
		return nil
	})
}

type tablePrefixDeleter interface {
	DeleteByPrefix(ctx context.Context, prefix string) error
}

// InvalidateTableCaches performs table-level cache invalidation for raw SQL
// escape hatches. Prefer Save/Delete for normal writes; this is intended for
// bulk or hand-written SQL that bypasses Thing's precise invalidation.
func InvalidateTableCaches(ctx context.Context, tableName string) error {
	if tableName == "" {
		return errors.New("invalidate table caches: tableName must be non-empty")
	}
	configMutex.RLock()
	cacheClient := globalCache
	configMutex.RUnlock()
	return invalidateTableCachesWithCache(ctx, cacheClient, tableName)
}

func invalidateTableCachesWithCache(ctx context.Context, cacheClient CacheClient, tableName string) error {
	if cacheClient == nil {
		return nil
	}
	globalTableCacheGuard.beginTableWrite(tableName)
	defer globalTableCacheGuard.endTableWrite(tableName)
	globalTableCacheGuard.barrierBeforeInvalidate(tableName)
	var firstErr error
	keys := cache.GlobalCacheIndex.GetQueryKeysForTable(tableName)
	locker := cache.GlobalCacheKeyLocker
	for _, key := range keys {
		locker.Lock(key)
		err := cacheClient.Delete(ctx, key)
		if err == nil || errors.Is(err, common.ErrNotFound) {
			cache.GlobalCacheIndex.DeregisterQuery(key)
		} else if firstErr == nil {
			firstErr = err
		}
		locker.Unlock(key)
	}
	globalTableCacheGuard.runTableModelInvalidation(tableName, func() {
		if deleter, ok := cacheClient.(tablePrefixDeleter); ok {
			if err := deleter.DeleteByPrefix(ctx, tableName+":"); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}
