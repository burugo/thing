package thing_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"

	"github.com/burugo/thing/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCachedResult_Count tests the Count() method with caching.
func TestCachedResult_Count(t *testing.T) {
	th, mockCache, _, _ := setupCacheTest[*User](t)

	// --- Setup Data ---
	err := th.Save(&User{Name: "Count User 1"})
	require.NoError(t, err)
	err = th.Save(&User{Name: "Count User 2"})
	require.NoError(t, err)

	params := thing.QueryParams{ /* Define params if needed, e.g., WHERE */ }
	result := th.Query(params)
	require.NotNil(t, result)

	// --- Test Count - Cache Miss ---
	count, err := result.Count() // No ctx
	require.NoError(t, err)
	assert.Equal(t, int64(2), count, "Count should be 2 initially")
	// Verify DB was hit (assuming mock DB tracks calls or GetCount implemented)
	// Verify cache was set (check mockCache.SetCalls or get value)

	// --- Test Count - Cache Hit ---
	// Reset DB hit counter if possible
	// mockDB.ResetCountCalls() // Assuming mock DB has this
	countCacheHit, err := result.Count() // Call again
	require.NoError(t, err)
	assert.Equal(t, int64(2), countCacheHit, "Count should be 2 from cache")
	// Verify DB was NOT hit again
	// assert.Zero(t, mockDB.GetCountCalls)

	// --- Test Count - Zero Results & NoneResult Caching ---
	mockCache.Reset() // Clear cache
	paramsNone := thing.QueryParams{Where: "name = ?", Args: []interface{}{"NonExistent"}}
	resultNone := th.Query(paramsNone)
	require.NotNil(t, resultNone)

	countNone, err := resultNone.Count() // DB Miss
	require.NoError(t, err)
	assert.Equal(t, int64(0), countNone, "Count for non-existent should be 0")

	// Verify NoneResult wasn't set for count, but the count "0" was set
	// We need the cache key generator logic or access to the generated key
	// countKey, _ := resultNone.generateCountCacheKey() // Need access or pre-compute
	// cacheVal, found := mockCache.GetValue(countKey)
	// assert.True(t, found)
	// assert.NotEqual(t, thing.NoneResult, string(cacheVal))
	// assert.Equal(t, "0", string(cacheVal))

	countNoneCached, err := resultNone.Count() // Cache Hit
	require.NoError(t, err)
	assert.Equal(t, int64(0), countNoneCached, "Count for non-existent should be 0 from cache")

	mockCache.Reset()

	user1 := &User{Name: "IN Count 1", Email: "in-count-1@example.com"}
	user2 := &User{Name: "IN Count 2", Email: "in-count-2@example.com"}
	user3 := &User{Name: "IN Count 3", Email: "in-count-3@example.com"}
	require.NoError(t, th.Save(user1))
	require.NoError(t, th.Save(user2))
	require.NoError(t, th.Save(user3))

	resultInSlice := th.Query(thing.QueryParams{
		Where: "name != ? AND id IN (?)",
		Args:  []interface{}{"IN Count 3", []int64{user1.ID, user2.ID, user3.ID}},
	})
	inSliceCount, err := resultInSlice.Count()
	require.NoError(t, err)
	require.Equal(t, int64(2), inSliceCount)

	emptyResult := th.Query(thing.QueryParams{
		Where: "id IN (?)",
		Args:  []interface{}{[]int64{}},
	})
	emptyCount, err := emptyResult.Count()
	require.NoError(t, err)
	require.Equal(t, int64(0), emptyCount)
}

func TestCachedResult_CountUsesSmallListCache(t *testing.T) {
	th, mockCache, dbAdapter, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	mockDB, ok := dbAdapter.(*mockDBAdapter)
	require.True(t, ok)

	users := []*User{
		{Name: "List Count", Email: "list-count-1@example.com"},
		{Name: "List Count", Email: "list-count-2@example.com"},
	}
	for _, user := range users {
		require.NoError(t, th.Save(user))
	}

	params := thing.QueryParams{Where: "name = ?", Args: []interface{}{"List Count"}, Order: "id ASC"}
	fetched, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, fetched, 2)

	countCacheKey := generateQueryCacheKey(t, "count", "users", params)
	require.NoError(t, mockCache.Delete(context.Background(), countCacheKey))

	mockDB.ResetCounts()
	count, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(2), count)
	assert.Equal(t, 0, mockDB.GetCountCalls, "Count should derive from small list cache without querying DB count")
}

// TestCachedResult_Fetch tests the Fetch() method with caching.
func TestCachedResult_Fetch(t *testing.T) {
	th, mockCache, _, _ := setupCacheTest[*User](t)

	// --- Setup Data ---
	var expectedIDs []int64
	var err error
	for i := 0; i < 5; i++ {
		u := &User{Name: "Fetch User " + strconv.Itoa(i)}
		err = th.Save(u)
		require.NoError(t, err)
		expectedIDs = append(expectedIDs, u.ID)
	}

	params := thing.QueryParams{Order: "id ASC"}
	result := th.Query(params)
	require.NotNil(t, result)

	// --- Test Fetch - Page 1 (Cache Miss for IDs) ---
	users1, err := result.Fetch(0, 2) // No ctx
	require.NoError(t, err)
	require.Len(t, users1, 2, "Page 1 should have 2 users")
	assert.Equal(t, expectedIDs[0], users1[0].ID)
	assert.Equal(t, expectedIDs[1], users1[1].ID)
	// 打印计数器
	t.Logf("DEBUG: [Main] After Fetch(0,2): mockCache.Counters=%v", mockCache.Counters)
	// Verify GetQueryIDs was called (miss), SetQueryIDs was called
	t.Logf("DEBUG: Before assert - GetQueryIDsCalls: %d, SetQueryIDsCalls: %d", mockCache.Counters["GetQueryIDs"], mockCache.Counters["SetQueryIDs"])
	assert.GreaterOrEqual(t, mockCache.Counters["GetQueryIDs"], 1, "GetQueryIDs should have been called")
	assert.GreaterOrEqual(t, mockCache.Counters["SetQueryIDs"], 1, "SetQueryIDs should have been called")
	// Verify ByIDs was called for these 2 IDs (object cache miss likely)

	// --- Test Fetch - Page 2 (Cache Hit for IDs) ---
	// Reset ByIDs counter if possible
	users2, err := result.Fetch(2, 2)
	require.NoError(t, err)
	require.Len(t, users2, 2, "Page 2 should have 2 users")
	assert.Equal(t, expectedIDs[2], users2[0].ID)
	assert.Equal(t, expectedIDs[3], users2[1].ID)
	t.Logf("DEBUG: [Main] After Fetch(2,2): mockCache.Counters=%v", mockCache.Counters)
	// Verify GetQueryIDs was NOT called again (IDs are cached in CachedResult)
	// Verify ByIDs was called for these 2 IDs

	// --- Test Fetch - Beyond Cached IDs (Direct DB Query) ---
	// Assuming cacheListCountLimit = 300, this test won't trigger direct fetch yet.
	// Need more setup or a specific test with offset > cacheListCountLimit.

	// --- Test Fetch - Zero Results & NoneResult Caching ---
	mockCache.Reset()
	paramsNone := thing.QueryParams{Where: "name = ?", Args: []interface{}{"NonExistent"}}
	resultNone := th.Query(paramsNone)
	require.NotNil(t, resultNone)

	usersNone, err := resultNone.Fetch(0, 10) // DB Miss for IDs
	require.NoError(t, err)
	assert.Len(t, usersNone, 0, "Fetch for non-existent should return empty slice")

	// Verify NoneResult was set for the list key
	// listKey, _ := resultNone.generateListCacheKey() // Need access or pre-compute
	// cacheVal, found := mockCache.GetValue(listKey)
	// assert.True(t, found)
	// assert.Equal(t, thing.NoneResult, string(cacheVal))

	usersNoneCached, err := resultNone.Fetch(0, 10) // Cache Hit (NoneResult)
	require.NoError(t, err)
	assert.Len(t, usersNoneCached, 0, "Fetch for non-existent should return empty slice from cache")

	// --- Test Fetch - Cache+DB Hybrid (offset+limit > cachedIDs) ---

	t.Run("Cache+DB Hybrid Large", func(t *testing.T) {
		th, mockCache, dbAdapter, _ := setupCacheTest[*User](t)
		mockDB, ok := dbAdapter.(*mockDBAdapter)
		require.True(t, ok)
		mockDB.ResetCounts()

		var expectedIDs []int64
		for i := 0; i < 220; i++ {
			u := &User{Name: fmt.Sprintf("Hybrid User %d", i)}
			err := th.Save(u)
			require.NoError(t, err)
			expectedIDs = append(expectedIDs, u.ID)
		}
		params := thing.QueryParams{Order: "id ASC"}
		result := th.Query(params)
		// 预热缓存
		_, err := result.Fetch(0, 200)
		require.NoError(t, err)
		mockCache.ResetCounts()
		// 触发混合补齐
		users, err := result.Fetch(198, 10)
		require.NoError(t, err)
		require.Len(t, users, 10)
		for i := 0; i < 10; i++ {
			assert.Equal(t, expectedIDs[198+i], users[i].ID)
		}
		t.Logf("DEBUG: [Hybrid] After Fetch(198,10): mockCache.Counters=%v, mockDB.SelectCount=%d", mockCache.Counters, mockDB.SelectCount)
		// 断言 DB Select 被调用（即确实访问了数据库）
		require.Greater(t, mockDB.SelectCount, 0, "DB Select should have been called for hybrid fetch")
	})
}

type VisibilityPost struct {
	thing.BaseModel
	Title  string `db:"title"`
	Hidden bool   `db:"hidden"`
}

func (p *VisibilityPost) TableName() string {
	return "visibility_posts"
}

func (p *VisibilityPost) KeepItem() bool {
	return p.BaseModel.KeepItem() && !p.Hidden
}

func (p *VisibilityPost) KeepItemFields() []string {
	return []string{"hidden"}
}

// ForgotFieldsPost overrides KeepItem but NOT KeepItemFields, used to verify
// that New/Use fails fast.
type ForgotFieldsPost struct {
	thing.BaseModel
	Title  string `db:"title"`
	Hidden bool   `db:"hidden"`
}

func (p *ForgotFieldsPost) TableName() string {
	return "forgot_fields_posts"
}

func (p *ForgotFieldsPost) KeepItem() bool {
	return p.BaseModel.KeepItem() && !p.Hidden
}

// TestCount_CustomKeepItem_ApproximateVsPrecise verifies that for a model with
// a custom KeepItem, Count() returns the SQL-only (approximate, possibly larger)
// value while CountPrecise() returns the KeepItem-filtered exact value.
func TestCount_CustomKeepItem_ApproximateVsPrecise(t *testing.T) {
	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	// 2 visible + 3 hidden = 5 rows in SQL, 2 visible after KeepItem.
	posts := []*VisibilityPost{
		{Title: "v1"},
		{Title: "h1", Hidden: true},
		{Title: "v2"},
		{Title: "h2", Hidden: true},
		{Title: "h3", Hidden: true},
	}
	for _, p := range posts {
		require.NoError(t, th.Save(p))
	}

	params := thing.QueryParams{Order: "id ASC"}

	// Cold cache: approximate Count is SQL count (ignores KeepItem) => 5.
	mockCache.Reset()
	approx, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(5), approx, "approximate Count should reflect SQL rows, ignoring custom KeepItem")

	// CountPrecise applies KeepItem => 2.
	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(2), precise, "CountPrecise should apply custom KeepItem")
}

// TestCount_CustomKeepItem_DerivesFromWarmListCache verifies that once the
// KeepItem-filtered list cache is warm (and under the list cache limit),
// Count() derives the exact visible count from it.
func TestCount_CustomKeepItem_DerivesFromWarmListCache(t *testing.T) {
	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	posts := []*VisibilityPost{
		{Title: "v1"},
		{Title: "h1", Hidden: true},
		{Title: "v2"},
	}
	for _, p := range posts {
		require.NoError(t, th.Save(p))
	}

	params := thing.QueryParams{Order: "id ASC"}

	// Warm the list cache via Fetch (filters KeepItem down to 2 IDs).
	_, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)

	// Drop only the count cache so Count must recompute from the list cache.
	countCacheKey := testGenerateCountCacheKey(t, th, params)
	require.NoError(t, mockCache.Delete(context.Background(), countCacheKey))

	// With a warm list cache under the limit, Count derives the exact visible
	// count (2) from it.
	count, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(2), count, "Count should derive the visible count from the warm list cache")
}

// TestCountPrecise_SeparateCacheKey verifies precise and approximate counts use
// distinct cache keys so one does not overwrite the other.
func TestCountPrecise_SeparateCacheKey(t *testing.T) {
	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	posts := []*VisibilityPost{
		{Title: "v1"},
		{Title: "h1", Hidden: true},
		{Title: "v2"},
	}
	for _, p := range posts {
		require.NoError(t, th.Save(p))
	}

	params := thing.QueryParams{Order: "id ASC"}
	mockCache.Reset()

	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(2), precise)

	// Approximate count must still see 3 (its own key is unaffected by precise).
	approx, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(3), approx)

	// And precise stays 2 on a second call.
	precise2, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(2), precise2)
}

// TestCountPrecise_DefaultModelMatchesCount verifies that for a default model
// (no custom KeepItem) Count and CountPrecise agree.
func TestCountPrecise_DefaultModelMatchesCount(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	for i := 0; i < 4; i++ {
		require.NoError(t, th.Save(&User{Name: "Same", Email: fmt.Sprintf("c%d@example.com", i)}))
	}

	params := thing.QueryParams{Where: "name = ?", Args: []interface{}{"Same"}}
	count, err := th.Query(params).Count()
	require.NoError(t, err)
	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, count, precise)
	assert.Equal(t, int64(4), precise)
}

// TestCountPrecise_LargeResultSetExact verifies precise count stays exact even
// when the filtered result set exceeds the list cache limit (200), forcing the
// full-scan path.
func TestCountPrecise_LargeResultSetExact(t *testing.T) {
	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	// 250 visible + 50 hidden. Visible count (250) exceeds cacheListCountLimit.
	const visible = 250
	const hidden = 50
	for i := 0; i < visible; i++ {
		require.NoError(t, th.Save(&VisibilityPost{Title: fmt.Sprintf("v%d", i)}))
	}
	for i := 0; i < hidden; i++ {
		require.NoError(t, th.Save(&VisibilityPost{Title: fmt.Sprintf("h%d", i), Hidden: true}))
	}

	params := thing.QueryParams{Order: "id ASC"}
	mockCache.Reset()

	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(visible), precise, "CountPrecise must be exact beyond the list cache limit")

	// Approximate count reflects all SQL rows.
	approx, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(visible+hidden), approx)
}

func TestFetch_IncompleteKeepItemScanDoesNotCacheTruncatedCount(t *testing.T) {
	thing.SetLogLevel(thing.LogSilent)
	t.Cleanup(func() { thing.SetLogLevel(thing.LogDefault) })

	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	// _fetch_data scans at most 20 batches of 300 rows while searching for
	// KeepItem-visible rows. More hidden rows than that forces the protective
	// early-stop path, where the visible ID list is intentionally incomplete.
	const hiddenRowsBeyondScanLimit = 6001
	for i := 0; i < hiddenRowsBeyondScanLimit; i++ {
		require.NoError(t, th.Save(&VisibilityPost{Title: "overflow", Hidden: true}))
	}

	params := thing.QueryParams{Where: "title = ?", Args: []interface{}{"overflow"}, Order: "id ASC"}
	mockCache.Reset()

	rows, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 0)

	count, err := th.Query(params).Count()
	require.NoError(t, err)
	assert.Equal(t, int64(hiddenRowsBeyondScanLimit), count, "Count must not reuse a truncated KeepItem-filtered scan")
}

// TestKeepItemFieldChange_AutoInvalidatesListCache verifies that changing a
// declared KeepItem field via Save automatically invalidates list/count caches
// whose WHERE clause does not mention that field.
func TestKeepItemFieldChange_AutoInvalidatesListCache(t *testing.T) {
	th, _, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	// One hidden post; queried by title (WHERE does NOT mention hidden).
	post := &VisibilityPost{Title: "topic", Hidden: true}
	require.NoError(t, th.Save(post))
	require.NoError(t, th.Save(&VisibilityPost{Title: "topic", Hidden: false}))

	params := thing.QueryParams{Where: "title = ?", Args: []interface{}{"topic"}, Order: "id ASC"}

	// Prime caches: 1 visible (the hidden one is filtered by KeepItem).
	ids, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	require.Equal(t, int64(1), precise)

	// Flip hidden -> false via Save. Because "hidden" is a declared
	// KeepItemField, the title=? caches must be auto-invalidated even though
	// "hidden" is absent from the WHERE clause.
	post.Hidden = false
	require.NoError(t, th.Save(post))

	// No manual call: caches should already reflect both visible posts.
	fresh, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(2), fresh, "precise count should reflect both visible posts after KeepItem field change")

	list, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 2, "list should include the now-visible post after KeepItem field change")
}

// TestKeepItemFieldChange_HidingAutoInvalidates verifies the reverse direction:
// hiding a previously-visible post (visible -> invisible) also auto-invalidates.
func TestKeepItemFieldChange_HidingAutoInvalidates(t *testing.T) {
	th, _, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	post := &VisibilityPost{Title: "topic", Hidden: false}
	require.NoError(t, th.Save(post))
	require.NoError(t, th.Save(&VisibilityPost{Title: "topic", Hidden: false}))

	params := thing.QueryParams{Where: "title = ?", Args: []interface{}{"topic"}, Order: "id ASC"}

	// Prime caches: 2 visible.
	ids, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, ids, 2)

	// Hide one post.
	post.Hidden = true
	require.NoError(t, th.Save(post))

	list, err := th.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 1, "list should drop the now-hidden post after KeepItem field change")
}

// TestNew_CustomKeepItemWithoutFields_FailsFast verifies that constructing a
// Thing for a model that overrides KeepItem but not KeepItemFields returns an
// error.
func TestNew_CustomKeepItemWithoutFields_FailsFast(t *testing.T) {
	db, mockCache, cleanup := setupTestDB(t)
	defer cleanup()
	_, err := db.Exec(
		context.Background(),
		`CREATE TABLE IF NOT EXISTS forgot_fields_posts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			title TEXT,
			hidden BOOLEAN DEFAULT FALSE
		);`,
	)
	require.NoError(t, err)

	_, err = thing.New[*ForgotFieldsPost](db, mockCache)
	require.Error(t, err, "New must fail fast when KeepItem is overridden but KeepItemFields is not")
	assert.Contains(t, err.Error(), "KeepItemFields")
}

// TestCountPrecise_InvalidatedOnWrite verifies that the precise count cache is
// invalidated when a matching row is created/updated/deleted.
func TestCountPrecise_InvalidatedOnWrite(t *testing.T) {
	th, _, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	require.NoError(t, th.Save(&VisibilityPost{Title: "v1"}))
	require.NoError(t, th.Save(&VisibilityPost{Title: "h1", Hidden: true}))

	params := thing.QueryParams{Order: "id ASC"}

	// Prime the precise count: 1 visible.
	precise, err := th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(1), precise)

	// Add another visible row; the precise count cache must be invalidated.
	require.NoError(t, th.Save(&VisibilityPost{Title: "v2"}))

	precise, err = th.Query(params).CountPrecise()
	require.NoError(t, err)
	assert.Equal(t, int64(2), precise, "precise count must reflect newly added visible row")
}

// setupVisibilityPostThing creates a Thing backed by a real SQLite table and
// mock cache for the VisibilityPost model.
func setupVisibilityPostThing(t *testing.T) (*thing.Thing[*VisibilityPost], *mockCacheClient, func()) {
	db, mockCache, cleanup := setupTestDB(t)
	_, err := db.Exec(
		context.Background(),
		`CREATE TABLE IF NOT EXISTS visibility_posts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			title TEXT,
			hidden BOOLEAN DEFAULT FALSE
		);`,
	)
	require.NoError(t, err)

	th, err := thing.New[*VisibilityPost](db, mockCache)
	require.NoError(t, err)

	return th, mockCache, cleanup
}

func TestCachedResult_FetchUsesKeepItemForBusinessVisibility(t *testing.T) {
	th, mockCache, cleanup := setupVisibilityPostThing(t)
	defer cleanup()

	hiddenFirst := &VisibilityPost{Title: "hidden first", Hidden: true}
	visibleFirst := &VisibilityPost{Title: "visible first"}
	hiddenSecond := &VisibilityPost{Title: "hidden second", Hidden: true}
	visibleSecond := &VisibilityPost{Title: "visible second"}
	for _, post := range []*VisibilityPost{hiddenFirst, visibleFirst, hiddenSecond, visibleSecond} {
		require.NoError(t, th.Save(post))
	}

	params := thing.QueryParams{Order: "id ASC"}
	mockCache.Reset()

	posts, err := th.Query(params).Fetch(0, 2)
	require.NoError(t, err)
	require.Len(t, posts, 2)
	require.Equal(t, visibleFirst.ID, posts[0].ID)
	require.Equal(t, visibleSecond.ID, posts[1].ID)

	listCacheKey := testGenerateListCacheKey(t, th, params)
	cachedIDs, err := mockCache.GetQueryIDs(context.Background(), listCacheKey)
	require.NoError(t, err)
	assert.Equal(t, []int64{visibleFirst.ID, visibleSecond.ID}, cachedIDs, "list cache should preserve KeepItem business filtering")
}

// TestCachedResult_All tests the Fetch() method simulating an 'All' scenario
func TestCachedResult_All(t *testing.T) {
	th, _, _, _ := setupCacheTest[*User](t)
	// ctx := context.Background() // Removed as Fetch doesn't use context

	// Setup
	var expectedIDs []int64
	var err error
	for i := 0; i < 3; i++ {
		u := &User{Name: "All User " + strconv.Itoa(i)}
		err = th.Save(u)
		require.NoError(t, err)
		expectedIDs = append(expectedIDs, u.ID)
	}

	params := thing.QueryParams{Order: "id ASC"}
	result := th.Query(params)

	// Call Fetch instead of All
	// Fetch a reasonable number of items expected for an "All" scenario
	allUsersFetched, fetchErr := result.Fetch(0, 100) // Fetch up to 100 items
	require.NoError(t, fetchErr)
	assert.Len(t, allUsersFetched, 3)
	assert.Equal(t, expectedIDs[0], allUsersFetched[0].ID)
	assert.Equal(t, expectedIDs[1], allUsersFetched[1].ID)
	assert.Equal(t, expectedIDs[2], allUsersFetched[2].ID)

	// Call Fetch again (should hit cache if Fetch implements it, or at least reuse cached IDs)
	allUsersCachedFetched, fetchErrCached := result.Fetch(0, 100) // Fetch again
	require.NoError(t, fetchErrCached)
	assert.Len(t, allUsersCachedFetched, 3)
	// Check if underlying pointers are the same (depends on ByIDs caching)
	assert.Equal(t, allUsersFetched, allUsersCachedFetched, "Fetching again should return same result (pointers might differ based on ByIDs cache)")
}

// TestCachedResult_First tests the First() method with caching.
func TestCachedResult_First(t *testing.T) {
	db, cacheClient, cleanup := setupTestDB(t)
	defer cleanup()
	thingInstance, err := thing.New[*User](db, cacheClient)
	require.NoError(t, err)

	// Type assert to *mockCacheClient for mock-only methods
	mockCache := cacheClient
	// require.True(t, ok, "cacheClient is not a *mockCacheClient")

	// Seed data
	u1 := User{Name: "FirstUser", Email: "first@example.com"}
	require.NoError(t, thingInstance.Save(&u1))
	u2 := User{Name: "SecondUser", Email: "second@example.com"}
	require.NoError(t, thingInstance.Save(&u2))

	t.Run("Find First Match", func(t *testing.T) {
		_ = mockCache.FlushAll(context.Background())
		params := thing.QueryParams{Where: "name LIKE ?", Args: []interface{}{"%User"}, Order: "id ASC"}
		cr := thingInstance.Query(params)
		firstUser, err := cr.First()
		require.NoError(t, err)
		require.NotNil(t, firstUser)
		require.Equal(t, u1.ID, firstUser.ID)
		require.Equal(t, u1.Name, firstUser.Name)
	})

	t.Run("Find First Match (Different Order)", func(t *testing.T) {
		_ = mockCache.FlushAll(context.Background())
		params := thing.QueryParams{Where: "name LIKE ?", Args: []interface{}{"%User"}, Order: "id DESC"}
		cr := thingInstance.Query(params)
		firstUser, err := cr.First()
		require.NoError(t, err)
		require.NotNil(t, firstUser)
		require.Equal(t, u2.ID, firstUser.ID) // Should be u2 because of DESC order
		require.Equal(t, u2.Name, firstUser.Name)
	})

	t.Run("Find No Match", func(t *testing.T) {
		_ = mockCache.FlushAll(context.Background())
		params := thing.QueryParams{Where: "name = ?", Args: []interface{}{"NonExistent"}}
		cr := thingInstance.Query(params)
		_, err := cr.First()
		require.Error(t, err)
		assert.True(t, errors.Is(err, common.ErrNotFound), "Expected ErrNotFound for no match")
	})

	t.Run("Cache Hit (List Cache -> ByID)", func(t *testing.T) {
		_ = mockCache.FlushAll(context.Background())
		params := thing.QueryParams{Where: "name = ?", Args: []interface{}{u1.Name}}
		cacheKey := testGenerateListCacheKey(t, thingInstance, params)
		countCacheKey := testGenerateCountCacheKey(t, thingInstance, params)

		// Pre-populate list cache with ID
		require.NoError(t, mockCache.SetQueryIDs(context.Background(), cacheKey, []int64{u1.ID}, time.Minute))
		require.NoError(t, mockCache.SetCount(context.Background(), countCacheKey, 1, time.Minute))
		// Ensure model cache for u1 itself is empty initially
		modelCacheKey := fmt.Sprintf("users:%d", u1.ID)
		require.NoError(t, mockCache.Delete(context.Background(), modelCacheKey))

		// Reset DB call counts
		// If you need to assert DB calls, you can type assert db to *mockDBAdapter here
		// mockDBAdapter, ok := db.(*mockDBAdapter)
		// require.True(t, ok, "Test setup error: db is not a mockDBAdapter")
		// mockDBAdapter.ResetCounts()
		mockCache.ResetCounts()

		cr := thingInstance.Query(params)
		firstUser, err := cr.First()
		require.NoError(t, err)
		require.NotNil(t, firstUser)
		require.Equal(t, u1.ID, firstUser.ID)

		// Assertions:
		// 1. List cache was checked (GetQueryIDs called)
		// 2. Model cache was checked for u1 (GetModel called for users:u1.ID)
		// 3. DB was NOT called for the list (Select count should be 0)
		// 4. DB *was* called to fetch u1 by ID (Get count should be 1)
		require.GreaterOrEqual(t, mockCache.Counters["GetQueryIDs"], 1, "GetQueryIDs should have been called")
		require.GreaterOrEqual(t, mockCache.GetModelCount(), 1, "GetModel should have been called for the ID")
		// DB call assertions can be added if db is a mock
		// require.Equal(t, 0, mockDBAdapter.SelectCount, "DB Select (for list) should NOT have been called")
		// require.Equal(t, 1, mockDBAdapter.GetCount, "DB Get (for ID) should have been called")
	})

	// TODO: Add test case for cache miss -> DB query with LIMIT 1
}

// Helper to generate list cache key for testing
func testGenerateListCacheKey[T thing.Model](t *testing.T, instance *thing.Thing[T], params thing.QueryParams) string {
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	info, err := schema.GetCachedModelInfo(modelType)
	require.NoError(t, err)
	return thing.GenerateCacheKey("list", info.TableName, params)
}

// Helper to generate count cache key for testing
func testGenerateCountCacheKey[T thing.Model](t *testing.T, instance *thing.Thing[T], params thing.QueryParams) string {
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	info, err := schema.GetCachedModelInfo(modelType)
	require.NoError(t, err)
	return thing.GenerateCacheKey("count", info.TableName, params)
}

// TestExpandInClausesBug tests the bug where expandInClauses doesn't handle
// complex WHERE clauses with multiple ? placeholders in parentheses correctly
func TestExpandInClausesBug(t *testing.T) {
	db, cacheClient, cleanup := setupTestDB(t)
	defer cleanup()
	thingInstance, err := thing.New[*User](db, cacheClient)
	require.NoError(t, err)

	// Setup test data
	users := []*User{
		{Name: "John Doe", Email: "john@example.com"},
		{Name: "Jane Smith", Email: "jane@example.com"},
		{Name: "Bob Johnson", Email: "bob@example.com"},
	}

	for _, user := range users {
		require.NoError(t, thingInstance.Save(user))
	}

	t.Run("Complex WHERE with multiple OR conditions in parentheses", func(t *testing.T) {
		// This is the problematic WHERE clause that triggers the bug
		where := "(id = ? OR name LIKE ? OR email LIKE ? OR name LIKE ?) AND id > ?"
		args := []interface{}{users[0].ID, "John%", "john%", "Jane%", int64(0)}

		// Test through CachedResult.Fetch which calls BuildSelectIDsSQL -> expandInClauses
		params := thing.QueryParams{
			Where: where,
			Args:  args,
			Order: "id ASC",
		}

		result := thingInstance.Query(params)
		require.NotNil(t, result)

		// This should work but currently fails due to the bug
		// The bug causes expandInClauses to only pass 2 args instead of 5
		fetchedUsers, err := result.Fetch(0, 10)

		// If the bug exists, this will fail with a SQL parameter mismatch error
		// If fixed, it should succeed and return the matching users
		require.NoError(t, err, "Fetch should succeed with complex WHERE clause")
		require.GreaterOrEqual(t, len(fetchedUsers), 1, "Should find at least one matching user")

		// Verify we got the expected results
		found := false
		for _, user := range fetchedUsers {
			if user.ID == users[0].ID || user.Name == "Jane Smith" {
				found = true
				break
			}
		}
		assert.True(t, found, "Should find John Doe or Jane Smith based on the query conditions")
	})

	t.Run("Simple WHERE clause should still work", func(t *testing.T) {
		// Ensure we don't break existing functionality
		params := thing.QueryParams{
			Where: "name = ?",
			Args:  []interface{}{"John Doe"},
		}

		result := thingInstance.Query(params)
		fetchedUsers, err := result.Fetch(0, 10)

		require.NoError(t, err)
		require.Len(t, fetchedUsers, 1)
		assert.Equal(t, "John Doe", fetchedUsers[0].Name)
	})

	t.Run("IN clause should still work", func(t *testing.T) {
		// Ensure IN clause expansion still works
		params := thing.QueryParams{
			Where: "id IN (?)",
			Args:  []interface{}{[]int64{users[0].ID, users[1].ID}},
		}

		result := thingInstance.Query(params)
		fetchedUsers, err := result.Fetch(0, 10)

		require.NoError(t, err)
		require.Len(t, fetchedUsers, 2)
	})
}

func TestFetchReusedQueryAfterDelete(t *testing.T) {
	for _, deleted := range []int{0, 1} {
		t.Run(fmt.Sprintf("delete_at_%d", deleted), func(t *testing.T) {
			_, cleanup := setupSaveManyBatchDB(t, false)
			defer cleanup()
			users, err := thing.Use[*User]()
			require.NoError(t, err)
			batch := makeNewUsers("paged", 5)
			require.NoError(t, users.SaveMany(batch))

			query := users.Order("id ASC")
			page, err := query.Fetch(1, 2)
			require.NoError(t, err)
			require.Len(t, page, 2)
			require.Equal(t, batch[1].ID, page[0].ID)
			require.NoError(t, users.Delete(batch[deleted]))

			page, err = query.Fetch(1, 2)
			require.NoError(t, err)
			require.Len(t, page, 2)
			require.Equal(t, batch[2].ID, page[0].ID)
			require.Equal(t, batch[3].ID, page[1].ID)

			count, err := query.Count()
			require.NoError(t, err)
			require.Equal(t, int64(4), count)
		})
	}
}
