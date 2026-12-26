package thing_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/thingtest"
)

type faultInjectDB struct {
	thing.DBAdapter
	mu              sync.Mutex
	selectCalls     int
	getCalls        int
	execCalls       int
	prepares        int
	preparedExecs   int
	failOnSelectNum int // 1-based; 0 means disabled
	selectErr       error
	onSelect        func(query string, args []interface{})
	onGet           func(query string, args []interface{})
	onExec          func(query string, args []interface{})
}

func (d *faultInjectDB) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.selectCalls = 0
	d.getCalls = 0
	d.execCalls = 0
	d.prepares = 0
	d.preparedExecs = 0
	d.failOnSelectNum = 0
	d.selectErr = nil
}

func (d *faultInjectDB) injectSelectError(callNum int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.selectCalls = 0
	d.failOnSelectNum = callNum
	d.selectErr = err
}

func (d *faultInjectDB) counts() (selectCalls, getCalls, execCalls int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.selectCalls, d.getCalls, d.execCalls
}

func (d *faultInjectDB) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	d.mu.Lock()
	d.selectCalls++
	callNum := d.selectCalls
	failNum := d.failOnSelectNum
	failErr := d.selectErr
	cb := d.onSelect
	d.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	if failErr != nil && (failNum == -1 || callNum == failNum) {
		return failErr
	}
	return d.DBAdapter.Select(ctx, dest, query, args...)
}

func (d *faultInjectDB) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	d.mu.Lock()
	d.getCalls++
	cb := d.onGet
	d.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	return d.DBAdapter.Get(ctx, dest, query, args...)
}

func (d *faultInjectDB) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	d.mu.Lock()
	d.execCalls++
	cb := d.onExec
	d.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	return d.DBAdapter.Exec(ctx, query, args...)
}

func (d *faultInjectDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (thing.Tx, error) {
	tx, err := d.DBAdapter.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &faultInjectTx{Tx: tx, parent: d}, nil
}

type faultInjectTx struct {
	thing.Tx
	parent *faultInjectDB
}

func (t *faultInjectTx) Select(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	t.parent.mu.Lock()
	t.parent.selectCalls++
	callNum := t.parent.selectCalls
	failNum := t.parent.failOnSelectNum
	failErr := t.parent.selectErr
	cb := t.parent.onSelect
	t.parent.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	if failErr != nil && (failNum == -1 || callNum == failNum) {
		return failErr
	}
	return t.Tx.Select(ctx, dest, query, args...)
}

func (t *faultInjectTx) Get(ctx context.Context, dest interface{}, query string, args ...interface{}) error {
	t.parent.mu.Lock()
	t.parent.getCalls++
	cb := t.parent.onGet
	t.parent.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	return t.Tx.Get(ctx, dest, query, args...)
}

func (t *faultInjectTx) Exec(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	t.parent.mu.Lock()
	t.parent.execCalls++
	cb := t.parent.onExec
	t.parent.mu.Unlock()
	if cb != nil {
		cb(query, args)
	}
	return t.Tx.Exec(ctx, query, args...)
}

func (t *faultInjectTx) PrepareExec(ctx context.Context, query string) (func(context.Context, ...interface{}) (sql.Result, error), func() error, error) {
	type preparer interface {
		PrepareExec(context.Context, string) (func(context.Context, ...interface{}) (sql.Result, error), func() error, error)
	}
	p, ok := t.Tx.(preparer)
	if !ok {
		return func(execCtx context.Context, args ...interface{}) (sql.Result, error) {
			return t.Exec(execCtx, query, args...)
		}, func() error { return nil }, nil
	}
	execFn, closeFn, err := p.PrepareExec(ctx, query)
	if err != nil {
		return nil, nil, err
	}
	t.parent.mu.Lock()
	t.parent.prepares++
	t.parent.mu.Unlock()
	wrapped := func(execCtx context.Context, args ...interface{}) (sql.Result, error) {
		t.parent.mu.Lock()
		t.parent.execCalls++
		t.parent.preparedExecs++
		cb := t.parent.onExec
		t.parent.mu.Unlock()
		if cb != nil {
			cb(query, args)
		}
		return execFn(execCtx, args...)
	}
	return wrapped, closeFn, nil
}

type prefixCleaner interface {
	DeleteByPrefix(ctx context.Context, prefix string) error
}

func clearLocalCacheTables(t *testing.T, tables ...string) {
	t.Helper()
	ctx := context.Background()
	if cleaner, ok := thing.DefaultLocalCache.(prefixCleaner); ok {
		for _, tbl := range tables {
			_ = cleaner.DeleteByPrefix(ctx, tbl+":")
			_ = cleaner.DeleteByPrefix(ctx, "list:")
			_ = cleaner.DeleteByPrefix(ctx, "count:")
			_ = cleaner.DeleteByPrefix(ctx, "count_precise:")
		}
	}
}

func setupFaultTestDB(t *testing.T) (*faultInjectDB, func()) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "fault.db")
	adapter, err := sqlite.NewSQLiteAdapter(dsn)
	require.NoError(t, err)

	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			name TEXT,
			email TEXT
		);`,
		`CREATE TABLE books (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			title TEXT,
			user_id INTEGER
		);`,
	} {
		_, err = adapter.Exec(ctx, stmt)
		require.NoError(t, err)
	}

	wrapped := &faultInjectDB{DBAdapter: adapter}
	cache.ResetGlobalCacheIndex()
	clearLocalCacheTables(t, "users", "books")
	require.NoError(t, thing.Configure(wrapped, thing.DefaultLocalCache, time.Minute))

	cleanup := func() {
		clearLocalCacheTables(t, "users", "books")
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return wrapped, cleanup
}

func seedFaultUsers(t *testing.T, db thing.DBAdapter, count int) []int64 {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	ids := make([]int64, 0, count)
	for i := 1; i <= count; i++ {
		res, err := db.Exec(ctx, `INSERT INTO users (created_at, updated_at, deleted, name, email) VALUES (?, ?, ?, ?, ?)`,
			now, now, false, fmt.Sprintf("user-%d", i), fmt.Sprintf("user-%d@example.com", i))
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		ids = append(ids, id)
	}
	return ids
}

func TestByIDsErrorPropagation_RealSQLiteAndLocalCache(t *testing.T) {
	t.Run("normal missing ids preserve ErrNotFound and omission", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		ids := seedFaultUsers(t, db.DBAdapter, 2)

		_, err = users.ByID(99999)
		assert.ErrorIs(t, err, common.ErrNotFound)

		got, err := users.ByIDs([]int64{ids[0], 99998, ids[1]})
		require.NoError(t, err)
		assert.Len(t, got, 2)
		assert.Contains(t, got, ids[0])
		assert.Contains(t, got, ids[1])
		assert.NotContains(t, got, int64(99998))
	})

	t.Run("hot cache and cold db failure propagates error without partial map or ErrNotFound", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		ids := seedFaultUsers(t, db.DBAdapter, 2)

		// Warm first user only
		_, err = users.ByID(ids[0])
		require.NoError(t, err)

		injected := errors.New("simulated db select outage")
		db.injectSelectError(1, injected)

		// ByID on cold ID must return injected error, NOT ErrNotFound
		_, err = users.ByID(ids[1])
		require.Error(t, err)
		assert.ErrorIs(t, err, injected)
		assert.NotErrorIs(t, err, common.ErrNotFound)

		// ByIDs with hot + cold ID must propagate error and not return partial map
		db.injectSelectError(1, injected)
		got, err := users.ByIDs(ids)
		require.Error(t, err)
		assert.ErrorIs(t, err, injected)
		assert.Nil(t, got)

		// Cold ID must NOT have been negatively cached
		db.reset()
		recovered, err := users.ByID(ids[1])
		require.NoError(t, err)
		assert.Equal(t, ids[1], recovered.ID)
	})

	t.Run("multi-batch first and second batch failures propagate without negative cache", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		ids := seedFaultUsers(t, db.DBAdapter, 250)

		injectedFirst := errors.New("first batch outage")
		db.injectSelectError(1, injectedFirst)
		got, err := users.ByIDs(ids)
		require.Error(t, err)
		assert.ErrorIs(t, err, injectedFirst)
		assert.Nil(t, got)

		// Clear fault and verify NO negative cache entries were written
		db.reset()
		got, err = users.ByIDs(ids)
		require.NoError(t, err)
		assert.Len(t, got, 250)
		selCalls, _, _ := db.counts()
		assert.Equal(t, 3, selCalls, "250 cold IDs should take 3 SELECT batches (100+100+50)")

		// Warm hit path: 0 SELECTs
		db.reset()
		got, err = users.ByIDs(ids)
		require.NoError(t, err)
		assert.Len(t, got, 250)
		selCalls, _, _ = db.counts()
		assert.Equal(t, 0, selCalls, "250 warm IDs should take 0 SELECTs")

		// Now clear cache and fail the SECOND batch specifically
		clearLocalCacheTables(t, "users")
		injectedSecond := errors.New("second batch outage")
		db.injectSelectError(2, injectedSecond)
		got, err = users.ByIDs(ids)
		require.Error(t, err)
		assert.ErrorIs(t, err, injectedSecond)
		assert.Nil(t, got)

		// Check that IDs from the failed 2nd batch and unexecuted 3rd batch are NOT negatively cached
		db.reset()
		row150, err := users.ByID(ids[150])
		require.NoError(t, err)
		assert.Equal(t, ids[150], row150.ID)
		row249, err := users.ByID(ids[249])
		require.NoError(t, err)
		assert.Equal(t, ids[249], row249.ID)
	})

	t.Run("context cancellation propagates on ByID, ByIDs, and Fetch", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		ids := seedFaultUsers(t, db.DBAdapter, 5)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		canceledUsers := users.WithContext(canceledCtx)
		_, err = canceledUsers.ByID(ids[0])
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)

		_, err = canceledUsers.ByIDs(ids)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)

		_, err = canceledUsers.Order("id ASC").Fetch(0, 5)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("Fetch and Preload propagate DB batch errors instead of returning empty results", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		books, err := thing.New[*Book](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		ids := seedFaultUsers(t, db.DBAdapter, 2)
		book := &Book{Title: "Error Book", UserID: ids[0]}
		require.NoError(t, books.Save(book))

		// Clear model cache so Fetch hits ID query (call 1) then entity batch SELECT (call 2)
		clearLocalCacheTables(t, "users", "books")
		cache.ResetGlobalCacheIndex()

		injectedFetch := errors.New("fetch entity batch failure")
		db.injectSelectError(2, injectedFetch)
		res, err := users.Order("id ASC").Fetch(0, 2)
		require.Error(t, err)
		assert.ErrorIs(t, err, injectedFetch)
		assert.Nil(t, res)

		// Preload HasMany: warm users first, clear books model cache and list cache
		db.reset()
		_, err = users.ByIDs(ids)
		require.NoError(t, err)
		clearLocalCacheTables(t, "books")
		cache.ResetGlobalCacheIndex()

		// call 1: SELECT id FROM books WHERE user_id IN (...)
		// call 2: SELECT * FROM books WHERE id IN (...)
		injectedHasMany := errors.New("preload hasMany batch failure")
		db.injectSelectError(2, injectedHasMany)
		_, err = users.ByIDs(ids, "Books")
		require.Error(t, err)
		assert.ErrorIs(t, err, injectedHasMany)

		// Preload BelongsTo: warm book, clear users cache
		db.reset()
		_, err = books.ByID(book.ID)
		require.NoError(t, err)
		clearLocalCacheTables(t, "users")

		injectedBelongsTo := errors.New("preload belongsTo batch failure")
		db.injectSelectError(1, injectedBelongsTo)
		_, err = books.ByIDs([]int64{book.ID}, "User")
		require.Error(t, err)
		assert.ErrorIs(t, err, injectedBelongsTo)
	})

	t.Run("First, All, CountPrecise, ManyToMany preload, and cache error soft degradation", func(t *testing.T) {
		db, cleanup := setupFaultTestDB(t)
		defer cleanup()

		// Add custom KeepItem table + manyToMany tables
		ctx := context.Background()
		for _, stmt := range []string{
			`CREATE TABLE keep_items (id INTEGER PRIMARY KEY AUTOINCREMENT, created_at DATETIME, updated_at DATETIME, deleted BOOLEAN DEFAULT FALSE, name TEXT, active BOOLEAN DEFAULT TRUE);`,
			`CREATE TABLE students (id INTEGER PRIMARY KEY AUTOINCREMENT, created_at DATETIME, updated_at DATETIME, deleted BOOLEAN DEFAULT FALSE, name TEXT);`,
			`CREATE TABLE courses (id INTEGER PRIMARY KEY AUTOINCREMENT, created_at DATETIME, updated_at DATETIME, deleted BOOLEAN DEFAULT FALSE, title TEXT);`,
			`CREATE TABLE student_courses (student_id INTEGER, course_id INTEGER);`,
		} {
			_, err := db.DBAdapter.Exec(ctx, stmt)
			require.NoError(t, err)
		}
		t.Cleanup(func() { clearLocalCacheTables(t, "keep_items", "students", "courses") })

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		_ = seedFaultUsers(t, db.DBAdapter, 2)

		// First propagates entity batch DB error
		clearLocalCacheTables(t, "users")
		cache.ResetGlobalCacheIndex()
		firstErr := errors.New("first batch outage")
		db.injectSelectError(2, firstErr)
		_, err = users.Order("id ASC").First()
		require.ErrorIs(t, err, firstErr)

		// All propagates entity batch DB error
		clearLocalCacheTables(t, "users")
		cache.ResetGlobalCacheIndex()
		allErr := errors.New("all batch outage")
		db.injectSelectError(2, allErr)
		_, err = users.Order("id ASC").All()
		require.ErrorIs(t, err, allErr)

		// CountPrecise propagates entity batch DB error for custom KeepItem model
		items, err := thing.New[*keepItemTxModel](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		require.NoError(t, items.Save(&keepItemTxModel{Name: "ki", Active: true}))
		clearLocalCacheTables(t, "keep_items")
		cache.ResetGlobalCacheIndex()
		cpErr := errors.New("count precise batch outage")
		db.injectSelectError(2, cpErr)
		_, err = items.Query(thing.QueryParams{}).CountPrecise()
		require.ErrorIs(t, err, cpErr)

		// ManyToMany preload propagates DB batch error
		students, err := thing.New[*Student](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		courses, err := thing.New[*Course](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		st := &Student{Name: "S1"}
		require.NoError(t, students.Save(st))
		co := &Course{Title: "C1"}
		require.NoError(t, courses.Save(co))
		_, err = db.DBAdapter.Exec(ctx, `INSERT INTO student_courses (student_id, course_id) VALUES (?, ?)`, st.ID, co.ID)
		require.NoError(t, err)
		clearLocalCacheTables(t, "courses")
		m2mErr := errors.New("m2m batch outage")
		db.injectSelectError(1, m2mErr)
		_, err = students.ByIDs([]int64{st.ID}, "Courses")
		require.ErrorIs(t, err, m2mErr)

		// Cache MGetModel error degrades softly to DB and still returns rows
		errCache := &failingMGetCache{MockCache: thingtest.NewMockCache(), mgetErr: errors.New("cache backend down")}
		usersWithBadCache, err := thing.New[*User](db.DBAdapter, errCache)
		require.NoError(t, err)
		got, err := usersWithBadCache.ByIDs([]int64{1, 2})
		require.NoError(t, err)
		assert.Len(t, got, 2)
	})
}

type failingMGetCache struct {
	*thingtest.MockCache
	mgetErr error
}

func (c *failingMGetCache) MGetModel(ctx context.Context, keys []string, dests []interface{}) []error {
	errs := make([]error, len(keys))
	for i := range errs {
		errs[i] = c.mgetErr
	}
	return errs
}
