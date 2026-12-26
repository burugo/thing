package thing_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/thingtest"
)

type cursorItem struct {
	thing.BaseModel
	Status string `db:"status,index"`
	Title  string `db:"title"`
}

func (cursorItem) TableName() string { return "cursor_items" }

func setupCursorDB(t *testing.T, cacheClient thing.CacheClient, rowCount int) (*batchCountingDB, *thing.Thing[*cursorItem], func()) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "cursor.db")
	adapter, err := sqlite.NewSQLiteAdapter(dsn)
	require.NoError(t, err)

	ctx := context.Background()
	_, err = adapter.Exec(ctx, `CREATE TABLE cursor_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at DATETIME,
		updated_at DATETIME,
		deleted BOOLEAN DEFAULT FALSE,
		status TEXT,
		title TEXT
	);`)
	require.NoError(t, err)

	if cacheClient == nil {
		cacheClient = thing.DefaultLocalCache
	}
	wrapped := &batchCountingDB{faultInjectDB: &faultInjectDB{DBAdapter: adapter}}
	cache.ResetGlobalCacheIndex()
	if cleaner, ok := cacheClient.(prefixCleaner); ok {
		_ = cleaner.DeleteByPrefix(ctx, "cursor_items:")
		_ = cleaner.DeleteByPrefix(ctx, "list:")
		_ = cleaner.DeleteByPrefix(ctx, "count:")
		_ = cleaner.DeleteByPrefix(ctx, "count_precise:")
	}
	require.NoError(t, thing.Configure(wrapped, cacheClient, time.Minute))

	items, err := thing.New[*cursorItem](wrapped, cacheClient)
	require.NoError(t, err)

	if rowCount > 0 {
		batch := make([]*cursorItem, rowCount)
		for i := 0; i < rowCount; i++ {
			batch[i] = &cursorItem{Status: "active", Title: fmt.Sprintf("item-%d", i+1)}
		}
		require.NoError(t, items.SaveMany(batch))
	}

	cleanup := func() {
		if cleaner, ok := cacheClient.(prefixCleaner); ok {
			_ = cleaner.DeleteByPrefix(ctx, "cursor_items:")
			_ = cleaner.DeleteByPrefix(ctx, "list:")
			_ = cleaner.DeleteByPrefix(ctx, "count:")
			_ = cleaner.DeleteByPrefix(ctx, "count_precise:")
		}
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return wrapped, items, cleanup
}

func TestQueryCacheCardinality_10kCursorsAndHotList(t *testing.T) {
	db, items, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 50)
	defer cleanup()

	// Warm a hot list query
	hotParams := thing.QueryParams{Where: "status = ?", Args: []interface{}{"active"}, Order: "id DESC"}
	hotPage, err := items.Query(hotParams).Fetch(0, 20)
	require.NoError(t, err)
	require.Len(t, hotPage, 20)

	// Measure memory & SQL across 10,000 distinct cursors
	const cursors = 10000
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	db.resetAll()
	scanStart := time.Now()
	for c := 100; c < 100+cursors; c++ {
		page, err := items.Where("status = ? AND id < ?", "active", c).Order("id DESC").Fetch(0, 20)
		require.NoError(t, err)
		require.NotEmpty(t, page)
	}
	scanElapsed := time.Since(scanStart)
	sel, gets, _ := db.counts()
	runtime.GC()
	runtime.ReadMemStats(&mAfter)

	registeredKeys := cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items")
	var listCount, countCount int
	for _, k := range registeredKeys {
		if len(k) >= 5 && k[:5] == "list:" {
			listCount++
		} else {
			countCount++
		}
	}
	var heapDelta int64
	if mAfter.HeapAlloc >= mBefore.HeapAlloc {
		heapDelta = int64(mAfter.HeapAlloc - mBefore.HeapAlloc)
	} else {
		heapDelta = -int64(mBefore.HeapAlloc - mAfter.HeapAlloc)
	}

	// Measure write invalidation latency
	invStart := time.Now()
	newest := &cursorItem{Status: "active", Title: "brand-new"}
	require.NoError(t, items.Save(newest))
	invElapsed := time.Since(invStart)

	remainingKeys := cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items")

	t.Logf("10k cursors metrics: registered=%d (list=%d count=%d) heapDelta=%dB readSQL=%d(sel=%d get=%d) scanElapsed=%s saveInvElapsed=%s afterSaveRegistered=%d",
		len(registeredKeys), listCount, countCount, heapDelta, sel+gets, sel, gets, scanElapsed, invElapsed, len(remainingKeys))

	// Hot list must still refresh after write
	refreshed, err := items.Query(hotParams).Fetch(0, 20)
	require.NoError(t, err)
	require.Len(t, refreshed, 20)
	assert.Equal(t, newest.ID, refreshed[0].ID, "hot list must refresh immediately after Save")

	// Under automatic high-cardinality admission, list and count keys for the range cursor template
	// are bounded (16 direct + 1 hot list = 17 each).
	assert.LessOrEqual(t, listCount, 17, "high-cardinality cursor list keys must stay bounded")
	assert.LessOrEqual(t, countCount, 17, "high-cardinality cursor count keys must stay bounded")
	// Immediately after Save invalidates all matching keys (id=51 matches all id < 100..115 and hot list),
	// every invalidated key must be deregistered.
	assert.Empty(t, remainingKeys, "all invalidated keys must be deregistered immediately")
}

func TestQueryCacheCardinality_TwoHitAdmissionAndModelCacheReuse(t *testing.T) {
	db, items, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 40)
	defer cleanup()

	// Exhaust direct limit (16) for range template "status = ? AND id < ?"
	for c := 1000; c < 1016; c++ {
		_, err := items.Where("status = ? AND id < ?", "active", c).Order("id DESC").Fetch(0, 5)
		require.NoError(t, err)
	}

	// Cursor 2000 (1st visit): skipped by Doorkeeper, NOT registered in GlobalCacheIndex
	beforeKeys := len(cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))
	page1, err := items.Where("status = ? AND id < ?", "active", 2000).Order("id DESC").Fetch(0, 5)
	require.NoError(t, err)
	require.Len(t, page1, 5)
	afterFirst := len(cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))
	assert.Equal(t, beforeKeys, afterFirst, "first hit on high-cardinality cursor must skip query cache")

	// Model cache MUST still have been warmed/reused by the uncached Fetch!
	db.resetAll()
	m, err := items.ByID(page1[0].ID)
	require.NoError(t, err)
	assert.Equal(t, page1[0].ID, m.ID)
	sel, gets, _ := db.counts()
	assert.Zero(t, sel+gets, "entity read from uncached cursor query must hit model cache")

	// Cursor 2000 (2nd visit): admitted by Doorkeeper and cached!
	page2, err := items.Where("status = ? AND id < ?", "active", 2000).Order("id DESC").Fetch(0, 5)
	require.NoError(t, err)
	require.Len(t, page2, 5)
	afterSecond := len(cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))
	assert.Greater(t, afterSecond, beforeKeys, "second hit on repeated cursor must be admitted to query cache")

	// Cursor 2000 (3rd visit): hits query cache + model cache -> 0 SQL!
	db.resetAll()
	page3, err := items.Where("status = ? AND id < ?", "active", 2000).Order("id DESC").Fetch(0, 5)
	require.NoError(t, err)
	require.Len(t, page3, 5)
	sel, gets, _ = db.counts()
	assert.Zero(t, sel+gets, "third hit on admitted cursor must serve fully from cache")
}

func TestQueryCacheCardinality_ImmediateDeregisterOnMockCache(t *testing.T) {
	mock := thingtest.NewMockCache()
	_, items, cleanup := setupCursorDB(t, mock, 5)
	defer cleanup()

	params := thing.QueryParams{Where: "status = ?", Args: []interface{}{"active"}, Order: "id DESC"}
	res, err := items.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, res, 5)
	require.NotEmpty(t, cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))

	// Save a new matching item -> triggers invalidation + immediate DeregisterQuery
	require.NoError(t, items.Save(&cursorItem{Status: "active", Title: "new"}))
	assert.Empty(t, cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"),
		"invalidated query keys must be deregistered immediately even on non-local cache")

	// Also verify explicit InvalidateQueryCaches deregisters immediately
	_, err = items.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.NotEmpty(t, cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))
	require.NoError(t, items.InvalidateQueryCaches(context.Background()))
	assert.Empty(t, cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"))
}

func TestQueryCacheCardinality_SemanticsAndConcurrency(t *testing.T) {
	_, items, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 30)
	defer cleanup()

	// Soft-delete 1 item
	first, err := items.Order("id ASC").First()
	require.NoError(t, err)
	require.NoError(t, items.SoftDelete(first))

	// Exhaust direct limit with inline literal cursor to verify literal normalization
	for c := 100; c < 140; c++ {
		_, err := items.Where(fmt.Sprintf("status = 'active' AND id < %d", c)).Order("id DESC").Fetch(0, 5)
		require.NoError(t, err)
	}
	literalKeys := cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items")
	assert.LessOrEqual(t, len(literalKeys), 32, "inline literal cursors must normalize into a single bounded template")

	// Uncached cursor still respects soft-delete and WithDeleted and ordering/pagination
	qBase := items.Where("status = ? AND id < ?", "active", 999).Order("id ASC")
	pageNoDel, err := qBase.Fetch(0, 5)
	require.NoError(t, err)
	require.Len(t, pageNoDel, 5)
	assert.Greater(t, pageNoDel[0].ID, first.ID)

	pageWithDel, err := qBase.WithDeleted().Fetch(0, 5)
	require.NoError(t, err)
	require.Len(t, pageWithDel, 5)
	assert.Equal(t, first.ID, pageWithDel[0].ID)

	// Count works identically
	cnt, err := qBase.Count()
	require.NoError(t, err)
	assert.Equal(t, int64(29), cnt)

	// Concurrent cursor queries under -race stay bounded
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cursor := 1000 + id*100 + j
				_, err := items.Where("status = ? AND id < ?", "active", cursor).Order("id DESC").Fetch(0, 10)
				assert.NoError(t, err)
			}
		}(g)
	}
	wg.Wait()
}

func TestQueryCacheCardinality_ActiveCapAndExpiryAndCustomKeepItem(t *testing.T) {
	t.Run("active registered cap bounds repeated 2-hit admissions at 256 per template", func(t *testing.T) {
		_, items, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 10)
		defer cleanup()

		// Visit 270 distinct cursors twice each so all would pass the 2-hit doorkeeper
		for c := 1000; c < 1270; c++ {
			_, err := items.Where("status = ? AND id < ?", "active", c).Order("id DESC").Fetch(0, 5)
			require.NoError(t, err)
			_, err = items.Where("status = ? AND id < ?", "active", c).Order("id DESC").Fetch(0, 5)
			require.NoError(t, err)
		}

		keys := cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items")
		var listCount int
		for _, k := range keys {
			if len(k) >= 5 && k[:5] == "list:" {
				listCount++
			}
		}
		assert.LessOrEqual(t, listCount, 256, "per-template active cap must prevent >256 registered list keys")
	})

	t.Run("expired query cache key is deregistered immediately on read", func(t *testing.T) {
		db, items, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 5)
		defer cleanup()
		require.NoError(t, thing.Configure(db, thing.DefaultLocalCache, 30*time.Millisecond))

		params := thing.QueryParams{Where: "status = ?", Args: []interface{}{"active"}, Order: "id DESC"}
		res, err := items.Query(params).Fetch(0, 5)
		require.NoError(t, err)
		require.Len(t, res, 5)
		keysBefore := cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items")
		require.NotEmpty(t, keysBefore)

		time.Sleep(60 * time.Millisecond)
		for _, k := range keysBefore {
			if len(k) >= 5 && k[:5] == "list:" {
				_, _ = thing.DefaultLocalCache.GetQueryIDs(context.Background(), k)
			} else {
				_, _ = thing.DefaultLocalCache.Get(context.Background(), k)
			}
		}
		assert.Empty(t, cache.GlobalCacheIndex.GetQueryKeysForTable("cursor_items"),
			"expired query cache keys must be deregistered immediately on read")
	})

	t.Run("custom KeepItem fetchUncached paginates accurately", func(t *testing.T) {
		db, _, cleanup := setupCursorDB(t, thing.DefaultLocalCache, 0)
		defer cleanup()
		_, err := db.DB().Exec(`CREATE TABLE keep_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			name TEXT,
			active BOOLEAN DEFAULT TRUE
		);`)
		require.NoError(t, err)
		t.Cleanup(func() { clearLocalCacheTables(t, "keep_items") })

		ki, err := thing.New[*keepItemTxModel](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		batch := make([]*keepItemTxModel, 10)
		for i := range batch {
			batch[i] = &keepItemTxModel{Name: fmt.Sprintf("k-%d", i), Active: i%2 == 1}
		}
		require.NoError(t, ki.SaveMany(batch))

		// Exhaust range template direct limit (16) so next cursor runs fetchUncached
		for c := 500; c < 516; c++ {
			_, err := ki.Where("id < ?", c).Order("id ASC").Fetch(0, 2)
			require.NoError(t, err)
		}
		page, err := ki.Where("id < ?", 999).Order("id ASC").Fetch(0, 4)
		require.NoError(t, err)
		require.Len(t, page, 4)
		for _, it := range page {
			assert.True(t, it.Active)
		}
	})
}
