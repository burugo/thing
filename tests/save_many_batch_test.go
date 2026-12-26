package thing_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/thingtest"
)

type batchCountingDB struct {
	*faultInjectDB
	beginTxCalls int
}

func (d *batchCountingDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (thing.Tx, error) {
	d.mu.Lock()
	d.beginTxCalls++
	d.mu.Unlock()
	return d.faultInjectDB.BeginTx(ctx, opts)
}

func (d *batchCountingDB) resetAll() {
	d.reset()
	d.mu.Lock()
	d.beginTxCalls = 0
	d.mu.Unlock()
}

func (d *batchCountingDB) txCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.beginTxCalls
}

func setupSaveManyBatchDB(t testing.TB, uniqueEmail bool) (*batchCountingDB, func()) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "savemany.db")
	adapter, err := sqlite.NewSQLiteAdapter(dsn)
	require.NoError(t, err)

	emailCol := "email TEXT"
	if uniqueEmail {
		emailCol = "email TEXT UNIQUE"
	}
	_, err = adapter.Exec(context.Background(), fmt.Sprintf(`CREATE TABLE users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at DATETIME,
		updated_at DATETIME,
		deleted BOOLEAN DEFAULT FALSE,
		name TEXT,
		%s
	);`, emailCol))
	require.NoError(t, err)

	wrapped := &batchCountingDB{faultInjectDB: &faultInjectDB{DBAdapter: adapter}}
	cache.ResetGlobalCacheIndex()
	if cleaner, ok := thing.DefaultLocalCache.(prefixCleaner); ok {
		_ = cleaner.DeleteByPrefix(context.Background(), "users:")
		_ = cleaner.DeleteByPrefix(context.Background(), "list:")
		_ = cleaner.DeleteByPrefix(context.Background(), "count:")
	}
	require.NoError(t, thing.Configure(wrapped, thing.DefaultLocalCache, time.Minute))

	cleanup := func() {
		if cleaner, ok := thing.DefaultLocalCache.(prefixCleaner); ok {
			_ = cleaner.DeleteByPrefix(context.Background(), "users:")
			_ = cleaner.DeleteByPrefix(context.Background(), "list:")
			_ = cleaner.DeleteByPrefix(context.Background(), "count:")
		}
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return wrapped, cleanup
}

func makeNewUsers(prefix string, n int) []*User {
	out := make([]*User, n)
	for i := 0; i < n; i++ {
		out[i] = &User{
			Name:  fmt.Sprintf("%s-%d", prefix, i),
			Email: fmt.Sprintf("%s-%d@example.com", prefix, i),
		}
	}
	return out
}

func TestSaveManyBatchInsert_SQLCountsAndMetrics(t *testing.T) {
	for _, n := range []int{1, 100, 1000} {
		t.Run(fmt.Sprintf("standalone_n=%d", n), func(t *testing.T) {
			db, cleanup := setupSaveManyBatchDB(t, false)
			defer cleanup()
			users, err := thing.New[*User](db, thing.DefaultLocalCache)
			require.NoError(t, err)

			batch := makeNewUsers("s", n)
			db.resetAll()
			start := time.Now()
			err = users.SaveMany(batch)
			elapsed := time.Since(start)
			require.NoError(t, err)

			sel, gets, execs := db.counts()
			txs := db.txCount()
			t.Logf("SaveMany standalone n=%d: tx=%d exec=%d select=%d get=%d totalSQL=%d elapsed=%s",
				n, txs, execs, sel, gets, execs+sel+gets, elapsed)

			assert.Equal(t, 1, txs)
			switch n {
			case 1:
				assert.Equal(t, 1, execs+sel)
			case 100:
				assert.Equal(t, 1, execs+sel, "100 new users should fit in 1 multi-row INSERT")
			case 1000:
				assert.Equal(t, 6, execs+sel, "1000 new users with 5 cols (<=999 params) should take 6 multi-row INSERTs")
			}

			// Verify every generated ID is unique and matches DB row
			seen := make(map[int64]bool, n)
			for i, u := range batch {
				require.NotZero(t, u.ID)
				require.False(t, seen[u.ID], "duplicate ID at %d", i)
				seen[u.ID] = true
			}
			fetched, err := users.ByID(batch[n-1].ID)
			require.NoError(t, err)
			assert.Equal(t, batch[n-1].Name, fetched.Name)
		})

		t.Run(fmt.Sprintf("in_tx_n=%d", n), func(t *testing.T) {
			db, cleanup := setupSaveManyBatchDB(t, false)
			defer cleanup()

			batch := makeNewUsers("t", n)
			db.resetAll()
			start := time.Now()
			err := thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
				txUsers, err := thing.UseTx[*User](tx)
				if err != nil {
					return err
				}
				return txUsers.SaveMany(batch)
			})
			elapsed := time.Since(start)
			require.NoError(t, err)

			sel, gets, execs := db.counts()
			txs := db.txCount()
			t.Logf("SaveMany in-tx n=%d: tx=%d exec=%d select=%d get=%d totalSQL=%d elapsed=%s",
				n, txs, execs, sel, gets, execs+sel+gets, elapsed)

			assert.Equal(t, 1, txs)
			switch n {
			case 1:
				assert.Equal(t, 1, execs+sel)
			case 100:
				assert.Equal(t, 1, execs+sel)
			case 1000:
				assert.Equal(t, 6, execs+sel)
			}
		})
	}
}

func TestSaveManyBatchInsert_SemanticsAndRollback(t *testing.T) {
	t.Run("mixed creates and updates preserve order, hooks, and post-commit caches", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, true)
		defer cleanup()
		thingtest.ResetListeners()
		defer thingtest.ResetListeners()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		existing := &User{Name: "orig", Email: "orig@example.com"}
		require.NoError(t, users.Save(existing))

		// Warm list cache before SaveMany
		listParams := thing.QueryParams{Order: "id ASC"}
		warmList, err := users.Query(listParams).Fetch(0, 20)
		require.NoError(t, err)
		require.Len(t, warmList, 1)

		var beforeCreateNames []string
		var afterCreateIDs []int64
		thing.RegisterListener(thing.EventTypeBeforeCreate, func(ctx context.Context, et thing.EventType, model interface{}, _ interface{}) error {
			u := model.(*User)
			beforeCreateNames = append(beforeCreateNames, u.Name)
			u.Name = "hooked:" + u.Name
			return nil
		})
		thing.RegisterListener(thing.EventTypeAfterCreate, func(ctx context.Context, et thing.EventType, model interface{}, _ interface{}) error {
			u := model.(*User)
			afterCreateIDs = append(afterCreateIDs, u.ID)
			return nil
		})

		existingCopy := *existing
		existingCopy.Name = "updated-orig"
		c1 := &User{Name: "c1", Email: "c1@example.com"}
		c2 := &User{Name: "c2", Email: "c2@example.com"}
		c3 := &User{Name: "c3", Email: "c3@example.com"}

		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			if err != nil {
				return err
			}
			if err := txUsers.SaveMany([]*User{c1, c2, &existingCopy, c3}); err != nil {
				return err
			}
			// In-tx visibility before commit
			inTx, err := txUsers.ByIDs([]int64{c1.ID, c2.ID, existing.ID, c3.ID})
			if err != nil {
				return err
			}
			assert.Equal(t, "hooked:c1", inTx[c1.ID].Name)
			assert.Equal(t, "hooked:c2", inTx[c2.ID].Name)
			assert.Equal(t, "updated-orig", inTx[existing.ID].Name)
			assert.Equal(t, "hooked:c3", inTx[c3.ID].Name)
			assert.Empty(t, afterCreateIDs, "AfterCreate must wait until commit")
			return nil
		})
		require.NoError(t, err)

		assert.Equal(t, []string{"c1", "c2", "c3"}, beforeCreateNames)
		assert.Equal(t, []int64{c1.ID, c2.ID, c3.ID}, afterCreateIDs)
		assert.False(t, c1.IsNewRecord())
		assert.False(t, c2.IsNewRecord())
		assert.False(t, c3.IsNewRecord())

		// Post-commit model cache & list cache updated
		afterList, err := users.Query(listParams).Fetch(0, 20)
		require.NoError(t, err)
		require.Len(t, afterList, 4)
		gotC2, err := users.ByID(c2.ID)
		require.NoError(t, err)
		assert.Equal(t, "hooked:c2", gotC2.Name)
	})

	t.Run("mid-batch unique violation rolls back all rows and leaves cache untouched", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, true)
		defer cleanup()
		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		seed := &User{Name: "seed", Email: "dup@example.com"}
		require.NoError(t, users.Save(seed))
		warm, err := users.Order("id ASC").Fetch(0, 10)
		require.NoError(t, err)
		require.Len(t, warm, 1)

		batch := []*User{
			{Name: "ok1", Email: "ok1@example.com"},
			{Name: "dup", Email: "dup@example.com"},
			{Name: "ok2", Email: "ok2@example.com"},
		}
		err = users.SaveMany(batch)
		require.Error(t, err)

		var count int64
		require.NoError(t, db.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count))
		assert.Equal(t, int64(1), count)

		after, err := users.Order("id ASC").Fetch(0, 10)
		require.NoError(t, err)
		assert.Len(t, after, 1)
	})

	t.Run("mid-batch hook failure rolls back earlier items", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()
		thingtest.ResetListeners()
		defer thingtest.ResetListeners()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		hookErr := errors.New("reject item")
		thing.RegisterListener(thing.EventTypeBeforeCreate, func(ctx context.Context, et thing.EventType, model interface{}, _ interface{}) error {
			if model.(*User).Name == "bad" {
				return hookErr
			}
			return nil
		})

		err = users.SaveMany([]*User{
			{Name: "good1", Email: "g1@example.com"},
			{Name: "bad", Email: "b@example.com"},
			{Name: "good2", Email: "g2@example.com"},
		})
		require.ErrorIs(t, err, hookErr)

		var count int64
		require.NoError(t, db.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count))
		assert.Zero(t, count)
	})

	t.Run("non-contiguous generated IDs map accurately to each struct", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()
		// Create gaps by inserting & deleting so AUTOINCREMENT is non-trivial,
		// and verify each struct's ID matches its exact DB row.
		_, err := db.DB().Exec(`CREATE TRIGGER skip_id_after_insert AFTER INSERT ON users BEGIN UPDATE sqlite_sequence SET seq = seq + 7 WHERE name = 'users'; END`)
		require.NoError(t, err)

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		batch := []*User{
			{Name: "alpha", Email: "alpha@example.com"},
			{Name: "beta", Email: "beta@example.com"},
			{Name: "gamma", Email: "gamma@example.com"},
			{Name: "delta", Email: "delta@example.com"},
		}
		require.NoError(t, users.SaveMany(batch))

		for _, u := range batch {
			var dbName string
			require.NoError(t, db.DB().QueryRow(`SELECT name FROM users WHERE id = ?`, u.ID).Scan(&dbName))
			assert.Equal(t, u.Name, dbName, "struct ID %d must match DB row", u.ID)
		}
	})

	t.Run("nil element, mysql fallback, chunk boundaries 198/199/200, and multi-chunk hook rollback", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()
		thingtest.ResetListeners()
		defer thingtest.ResetListeners()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		// nil element fails and rolls back preceding items in the transaction
		err = users.SaveMany([]*User{{Name: "before-nil", Email: "bn@example.com"}, nil})
		require.Error(t, err)
		var count int64
		require.NoError(t, db.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count))
		assert.Zero(t, count)

		// MySQL dialect falls back to single-row EXECs
		mysqlDB := &dialectOverrideDB{batchCountingDB: db, dialect: "mysql"}
		mysqlUsers, err := thing.New[*User](mysqlDB, thing.DefaultLocalCache)
		require.NoError(t, err)
		db.resetAll()
		require.NoError(t, mysqlUsers.SaveMany(makeNewUsers("my", 5)))
		sel, _, execs := db.counts()
		assert.Equal(t, 0, sel, "mysql fallback must not use INSERT ... RETURNING")
		assert.Equal(t, 5, execs, "mysql fallback must execute 5 single-row INSERTs")

		// Explicit chunk boundaries for 5-column User (999 / 5 = 199 rows per INSERT)
		for _, tc := range []struct {
			n    int
			want int
		}{{198, 1}, {199, 1}, {200, 2}} {
			db.resetAll()
			require.NoError(t, users.SaveMany(makeNewUsers(fmt.Sprintf("cb%d", tc.n), tc.n)))
			sel, _, execs := db.counts()
			assert.Equal(t, tc.want, sel+execs, "n=%d should issue %d batch INSERTs", tc.n, tc.want)
		}

		// True multi-chunk hook rollback: chunk 1 (199 rows) inserts into DB before chunk 2 item #205 fails BeforeCreate
		require.NoError(t, db.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count))
		beforeCount := count
		hookErr := errors.New("chunk2 hook abort")
		thing.RegisterListener(thing.EventTypeBeforeCreate, func(ctx context.Context, et thing.EventType, model interface{}, _ interface{}) error {
			if model.(*User).Name == "mc-205" {
				return hookErr
			}
			return nil
		})
		err = users.SaveMany(makeNewUsers("mc", 220))
		require.ErrorIs(t, err, hookErr)
		require.NoError(t, db.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count))
		assert.Equal(t, beforeCount, count, "chunk 1 DB inserts must roll back when chunk 2 hook fails")
	})
}

func BenchmarkSaveMany_100(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()
	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := makeNewUsers("b100", 100)
		if err := users.SaveMany(batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSaveMany_1000(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()
	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := makeNewUsers("b1000", 1000)
		if err := users.SaveMany(batch); err != nil {
			b.Fatal(err)
		}
	}
}
