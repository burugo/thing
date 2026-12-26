package thing

import (
	"hash/fnv"
	"sync"
	"sync/atomic"
)

const modelCacheStripeCount = 4096

type modelCacheStripe struct {
	mu     sync.Mutex
	epoch  uint64
	active int64
}

// modelCacheGuard prevents out-of-order post-commit cache writebacks and stale
// read backfills within the current process without introducing a global write
// lock. Each key maps to one of a fixed number of stripes so memory is bounded
// and distinct keys proceed concurrently.
type modelCacheGuard struct {
	stripes [modelCacheStripeCount]modelCacheStripe
}

func (g *modelCacheGuard) stripeFor(key string) *modelCacheStripe {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return &g.stripes[h.Sum64()&(modelCacheStripeCount-1)]
}

// modelWriteToken captures both per-key stripe state and table-level model
// invalidation state at write start so delayed post-commit writebacks cannot
// overwrite newer table-level invalidations (tx.Touch / InvalidateTableCaches).
type modelWriteToken struct {
	stripeEpoch    uint64
	tableInvEpoch  uint64
	tableInvActive int64
}

// A batch or transaction owns one token per key until its last mutation
// is published. Rollback and early returns release all unconsumed tokens.
type modelWriteTokens map[string]modelWriteToken

func (tokens modelWriteTokens) acquire(tableName, key string) {
	if _, held := tokens[key]; !held {
		tokens[key] = globalModelCacheGuard.beginWrite(tableName, key)
	}
}

func (tokens modelWriteTokens) take(key string) (modelWriteToken, bool) {
	token, held := tokens[key]
	delete(tokens, key)
	return token, held
}

func (tokens modelWriteTokens) releaseRemaining() {
	for key := range tokens {
		globalModelCacheGuard.abortWrite(key)
	}
}

func (g *modelCacheGuard) beginWrite(tableName, cacheKey string) modelWriteToken {
	tableInvEpoch, tableInvActive := globalTableCacheGuard.snapshotModelInvalidation(tableName)
	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	s.epoch++
	s.active++
	token := modelWriteToken{
		stripeEpoch:    s.epoch,
		tableInvEpoch:  tableInvEpoch,
		tableInvActive: tableInvActive,
	}
	s.mu.Unlock()
	return token
}

func (g *modelCacheGuard) abortWrite(cacheKey string) {
	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	s.epoch++
	s.active--
	s.mu.Unlock()
}

// finalizeWrite finishes a model write. When hasToken is true, writeThrough runs
// only if no other writer touched the stripe and no table-level invalidation
// overlapped since beginWrite. When hasToken is false (create where ID was
// unknown before INSERT), writeThrough runs only if safeCreate is true, the
// stripe has no active writer, and no table-level invalidation overlapped.
// Otherwise invalidate runs so a stale value cannot overwrite a newer commit,
// deletion, or table-level invalidation.
//
// Lock order: tableWriteState.modelInvMu.RLock -> modelCacheStripe.mu -> WithLock.
func (g *modelCacheGuard) finalizeWrite(tableName, cacheKey string, token modelWriteToken, hasToken bool, safeCreate bool, writeThrough func(), invalidate func()) {
	st := globalTableCacheGuard.stateFor(tableName)
	st.modelInvMu.RLock()
	defer st.modelInvMu.RUnlock()

	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	defer s.mu.Unlock()

	tableClean := token.tableInvActive == 0 &&
		st.modelInvActive.Load() == 0 &&
		st.modelInvEpoch.Load() == token.tableInvEpoch

	var safeToSet bool
	if hasToken {
		safeToSet = tableClean && s.epoch == token.stripeEpoch && s.active == 1
		s.epoch++
		s.active--
	} else {
		safeToSet = tableClean && safeCreate && s.active == 0
		s.epoch++
	}

	if safeToSet && writeThrough != nil {
		writeThrough()
	} else if invalidate != nil {
		invalidate()
	}
}

func (g *modelCacheGuard) finalizeDelete(cacheKey string, hasToken bool, deleteFn func()) {
	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch++
	if hasToken {
		s.active--
	}
	if deleteFn != nil {
		deleteFn()
	}
}

func (g *modelCacheGuard) bumpKey(cacheKey string, fn func()) {
	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch++
	if fn != nil {
		fn()
	}
}

func (g *modelCacheGuard) snapshotRead(tableName, cacheKey string) (stripeEpoch uint64, stripeActive int64, tableInvEpoch uint64, tableInvActive int64) {
	tableInvEpoch, tableInvActive = globalTableCacheGuard.snapshotModelInvalidation(tableName)
	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	stripeEpoch = s.epoch
	stripeActive = s.active
	s.mu.Unlock()
	return stripeEpoch, stripeActive, tableInvEpoch, tableInvActive
}

func (g *modelCacheGuard) tryBackfill(tableName, cacheKey string, snapStripeEpoch uint64, snapStripeActive int64, snapTableInvEpoch uint64, snapTableInvActive int64, setFn func()) {
	if snapStripeActive != 0 || snapTableInvActive != 0 || setFn == nil {
		return
	}
	st := globalTableCacheGuard.stateFor(tableName)
	st.modelInvMu.RLock()
	defer st.modelInvMu.RUnlock()

	s := g.stripeFor(cacheKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != 0 || s.epoch != snapStripeEpoch {
		return
	}
	if st.modelInvActive.Load() != 0 || st.modelInvEpoch.Load() != snapTableInvEpoch {
		return
	}
	setFn()
}

type tableWriteState struct {
	mu             sync.RWMutex
	modelInvMu     sync.RWMutex
	epoch          atomic.Uint64
	active         atomic.Int64
	modelInvEpoch  atomic.Uint64
	modelInvActive atomic.Int64
}

// tableCacheGuard coordinates table-level query cache invalidations with query
// cache backfills and tracks Touch/InvalidateTableCaches epochs so stale read
// backfills cannot repopulate invalidated model or list entries.
type tableCacheGuard struct {
	tables sync.Map // map[string]*tableWriteState
}

func (g *tableCacheGuard) stateFor(tableName string) *tableWriteState {
	if v, ok := g.tables.Load(tableName); ok {
		return v.(*tableWriteState)
	}
	st := &tableWriteState{}
	actual, _ := g.tables.LoadOrStore(tableName, st)
	return actual.(*tableWriteState)
}

func (g *tableCacheGuard) beginTableWrite(tableName string) uint64 {
	st := g.stateFor(tableName)
	st.active.Add(1)
	return st.epoch.Add(1)
}

func (g *tableCacheGuard) barrierBeforeInvalidate(tableName string) {
	st := g.stateFor(tableName)
	st.mu.Lock()
	st.mu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight readers
}

func (g *tableCacheGuard) endTableWrite(tableName string) {
	st := g.stateFor(tableName)
	st.epoch.Add(1)
	st.active.Add(-1)
}

func (g *tableCacheGuard) beginTableModelInvalidation(tableName string) {
	st := g.stateFor(tableName)
	st.modelInvActive.Add(1)
	st.modelInvEpoch.Add(1)
}

func (g *tableCacheGuard) endTableModelInvalidation(tableName string) {
	st := g.stateFor(tableName)
	st.modelInvEpoch.Add(1)
	st.modelInvActive.Add(-1)
}

// runTableModelInvalidation acquires the exclusive modelInvMu write lock (never
// acquiring stripe.mu or WithLock), bumps modelInvEpoch, and runs fn (e.g. DeleteByPrefix)
// so no concurrent SetModel or read backfill can interleave with table prefix deletion.
func (g *tableCacheGuard) runTableModelInvalidation(tableName string, fn func()) {
	st := g.stateFor(tableName)
	st.modelInvMu.Lock()
	defer st.modelInvMu.Unlock()
	st.modelInvEpoch.Add(1)
	if fn != nil {
		fn()
	}
}

func (g *tableCacheGuard) snapshotModelInvalidation(tableName string) (epoch uint64, active int64) {
	if v, ok := g.tables.Load(tableName); ok {
		st := v.(*tableWriteState)
		return st.modelInvEpoch.Load(), st.modelInvActive.Load()
	}
	return 0, 0
}

func (g *tableCacheGuard) snapshotTable(tableName string) (epoch uint64, active int64) {
	st := g.stateFor(tableName)
	return st.epoch.Load(), st.active.Load()
}

func (g *tableCacheGuard) isCleanSingleWriter(tableName string, startEpoch uint64) bool {
	st := g.stateFor(tableName)
	return st.epoch.Load() == startEpoch && st.active.Load() == 1
}

// tryBackfillQuery executes setFn under the table read lock only if no write
// occurred or is active on the table since snapshotTable was captured.
// Lock order: tableWriteState.mu.RLock -> GlobalCacheKeyLocker.Lock -> cache write.
func (g *tableCacheGuard) tryBackfillQuery(tableName string, snapEpoch uint64, snapActive int64, setFn func()) {
	if snapActive != 0 || setFn == nil {
		return
	}
	st := g.stateFor(tableName)
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.epoch.Load() != snapEpoch || st.active.Load() != 0 {
		return
	}
	setFn()
}

var (
	globalModelCacheGuard modelCacheGuard
	globalTableCacheGuard tableCacheGuard
)
