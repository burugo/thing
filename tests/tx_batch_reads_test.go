package thing_test

import (
	"context"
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

type keepItemTxModel struct {
	thing.BaseModel
	Name   string `db:"name"`
	Active bool   `db:"active"`
}

func (m keepItemTxModel) TableName() string { return "keep_items" }
func (m keepItemTxModel) KeepItem() bool    { return !m.Deleted && m.Active }
func (m keepItemTxModel) KeepItemFields() []string {
	return []string{"active"}
}

func setupTxBatchDB(t *testing.T) (*faultInjectDB, func()) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "tx_batch.db")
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
		`CREATE TABLE keep_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			name TEXT,
			active BOOLEAN DEFAULT TRUE
		);`,
	} {
		_, err = adapter.Exec(ctx, stmt)
		require.NoError(t, err)
	}

	wrapped := &faultInjectDB{DBAdapter: adapter}
	cache.ResetGlobalCacheIndex()
	clearLocalCacheTables(t, "users", "keep_items")
	require.NoError(t, thing.Configure(wrapped, thing.DefaultLocalCache, time.Minute))

	cleanup := func() {
		clearLocalCacheTables(t, "users", "keep_items")
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return wrapped, cleanup
}

func TestTxBatchReads_SQLCountsAndSemantics(t *testing.T) {
	t.Run("sql counts scale by batch for 1, 100, and 1001 rows", func(t *testing.T) {
		db, cleanup := setupTxBatchDB(t)
		defer cleanup()

		ids := seedFaultUsers(t, db.DBAdapter, 1001)
		ctx := context.Background()

		cases := []struct {
			n            int
			wantByIDsSQL int
			wantFetchSQL int
		}{
			{n: 1, wantByIDsSQL: 1, wantFetchSQL: 2},
			{n: 100, wantByIDsSQL: 1, wantFetchSQL: 2},
			{n: 1001, wantByIDsSQL: 11, wantFetchSQL: 12},
		}

		for _, tc := range cases {
			subIDs := ids[:tc.n]
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txUsers, err := thing.UseTx[*User](tx)
				require.NoError(t, err)

				// ByIDs
				db.reset()
				start := time.Now()
				gotMap, err := txUsers.ByIDs(subIDs)
				elapsed := time.Since(start)
				require.NoError(t, err)
				sel, gets, _ := db.counts()
				t.Logf("tx ByIDs n=%d: select=%d get=%d total=%d elapsed=%s", tc.n, sel, gets, sel+gets, elapsed)
				assert.Len(t, gotMap, tc.n)
				assert.Equal(t, tc.wantByIDsSQL, sel+gets)

				// Plain Fetch
				db.reset()
				start = time.Now()
				gotList, err := txUsers.Order("id ASC").Fetch(0, tc.n)
				elapsed = time.Since(start)
				require.NoError(t, err)
				sel, gets, _ = db.counts()
				t.Logf("tx Fetch n=%d: select=%d get=%d total=%d elapsed=%s", tc.n, sel, gets, sel+gets, elapsed)
				require.Len(t, gotList, tc.n)
				assert.Equal(t, subIDs[0], gotList[0].ID)
				assert.Equal(t, subIDs[tc.n-1], gotList[tc.n-1].ID)
				assert.Equal(t, tc.wantFetchSQL, sel+gets)

				// IN + Fetch
				db.reset()
				start = time.Now()
				gotIN, err := txUsers.Where("id IN (?)", subIDs).Order("id ASC").Fetch(0, tc.n)
				elapsed = time.Since(start)
				require.NoError(t, err)
				sel, gets, _ = db.counts()
				t.Logf("tx IN+Fetch n=%d: select=%d get=%d total=%d elapsed=%s", tc.n, sel, gets, sel+gets, elapsed)
				require.Len(t, gotIN, tc.n)
				assert.Equal(t, tc.wantFetchSQL, sel+gets)
				return nil
			})
			require.NoError(t, err)
		}
	})

	t.Run("edge cases: empty, duplicate, missing, invalid ids, and subsequent batch failure", func(t *testing.T) {
		db, cleanup := setupTxBatchDB(t)
		defer cleanup()

		ids := seedFaultUsers(t, db.DBAdapter, 1001)
		ctx := context.Background()

		err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)

			// Empty slice -> 0 SQL
			db.reset()
			got, err := txUsers.ByIDs(nil)
			require.NoError(t, err)
			assert.Empty(t, got)
			sel, gets, _ := db.counts()
			assert.Zero(t, sel+gets)

			// Duplicate IDs -> deduplicated into 1 SELECT
			db.reset()
			got, err = txUsers.ByIDs([]int64{ids[0], ids[1], ids[0], ids[1], ids[2]})
			require.NoError(t, err)
			assert.Len(t, got, 3)
			sel, gets, _ = db.counts()
			assert.Equal(t, 1, sel+gets)

			// Missing IDs omitted
			got, err = txUsers.ByIDs([]int64{ids[0], 999999})
			require.NoError(t, err)
			assert.Len(t, got, 1)
			assert.Contains(t, got, ids[0])

			// Invalid ID <= 0 returns error without hitting DB
			db.reset()
			_, err = txUsers.ByIDs([]int64{ids[0], 0})
			require.Error(t, err)
			_, err = txUsers.ByIDs([]int64{-1})
			require.Error(t, err)
			sel, gets, _ = db.counts()
			assert.Zero(t, sel+gets)

			// Limit <= 0 returns empty without hitting DB
			db.reset()
			list, err := txUsers.Order("id ASC").Fetch(0, 0)
			require.NoError(t, err)
			assert.Empty(t, list)
			sel, gets, _ = db.counts()
			assert.Zero(t, sel+gets)

			// Subsequent batch failure propagates
			injected := errors.New("tx second batch failure")
			db.injectSelectError(2, injected)
			_, err = txUsers.ByIDs(ids)
			require.Error(t, err)
			assert.ErrorIs(t, err, injected)
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("read-your-writes with warmed cache, rollback isolation, and commit visibility", func(t *testing.T) {
		db, cleanup := setupTxBatchDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		u1 := &User{Name: "orig-1", Email: "orig-1@example.com"}
		u2 := &User{Name: "orig-2", Email: "orig-2@example.com"}
		require.NoError(t, users.Save(u1))
		require.NoError(t, users.Save(u2))

		// Warm shared cache
		_, err = users.ByIDs([]int64{u1.ID, u2.ID})
		require.NoError(t, err)

		// Rollback scenario
		rollbackErr := errors.New("abort tx")
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)

			// Insert new, update u1, delete u2
			u3 := &User{Name: "tx-new", Email: "tx-new@example.com"}
			require.NoError(t, txUsers.Save(u3))

			u1Copy := *u1
			u1Copy.Name = "tx-updated"
			require.NoError(t, txUsers.Save(&u1Copy))
			require.NoError(t, txUsers.Delete(u2))

			gotMap, err := txUsers.ByIDs([]int64{u1.ID, u2.ID, u3.ID})
			require.NoError(t, err)
			assert.Equal(t, "tx-updated", gotMap[u1.ID].Name)
			assert.NotContains(t, gotMap, u2.ID)
			assert.Equal(t, "tx-new", gotMap[u3.ID].Name)

			list, err := txUsers.Order("id ASC").Fetch(0, 10)
			require.NoError(t, err)
			require.Len(t, list, 2)
			assert.Equal(t, "tx-updated", list[0].Name)
			assert.Equal(t, "tx-new", list[1].Name)

			return rollbackErr
		})
		require.ErrorIs(t, err, rollbackErr)

		// Shared cache still shows original values after rollback
		afterRB, err := users.ByIDs([]int64{u1.ID, u2.ID})
		require.NoError(t, err)
		assert.Equal(t, "orig-1", afterRB[u1.ID].Name)
		assert.Equal(t, "orig-2", afterRB[u2.ID].Name)

		// Commit scenario
		var u3ID int64
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)

			u3 := &User{Name: "committed-new", Email: "c@example.com"}
			require.NoError(t, txUsers.Save(u3))
			u3ID = u3.ID

			u1Copy := *u1
			u1Copy.Name = "committed-upd"
			require.NoError(t, txUsers.Save(&u1Copy))
			require.NoError(t, txUsers.Delete(u2))
			return nil
		})
		require.NoError(t, err)

		afterCommit, err := users.ByIDs([]int64{u1.ID, u2.ID, u3ID})
		require.NoError(t, err)
		assert.Equal(t, "committed-upd", afterCommit[u1.ID].Name)
		assert.NotContains(t, afterCommit, u2.ID)
		assert.Equal(t, "committed-new", afterCommit[u3ID].Name)
	})

	t.Run("soft delete, WithDeleted, KeepItem pagination, and CountPrecise inside tx", func(t *testing.T) {
		db, cleanup := setupTxBatchDB(t)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u1 := &User{Name: "keep", Email: "k@example.com"}
		u2 := &User{Name: "softdel", Email: "s@example.com"}
		require.NoError(t, users.Save(u1))
		require.NoError(t, users.Save(u2))
		require.NoError(t, users.SoftDelete(u2))

		items, err := thing.New[*keepItemTxModel](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		for i := 1; i <= 5; i++ {
			require.NoError(t, items.Save(&keepItemTxModel{
				Name:   fmt.Sprintf("item-%d", i),
				Active: i == 2 || i == 4 || i == 5,
			}))
		}

		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			txItems, err := thing.UseTx[*keepItemTxModel](tx)
			require.NoError(t, err)

			// Default excludes soft-deleted
			activeUsers, err := txUsers.Order("id ASC").Fetch(0, 10)
			require.NoError(t, err)
			require.Len(t, activeUsers, 1)
			assert.Equal(t, u1.ID, activeUsers[0].ID)

			// WithDeleted includes soft-deleted
			allUsers, err := txUsers.Order("id ASC").WithDeleted().Fetch(0, 10)
			require.NoError(t, err)
			require.Len(t, allUsers, 2)

			// KeepItem pagination returns full requested limit (2) skipping inactive rows
			page, err := txItems.Order("id ASC").Fetch(0, 2)
			require.NoError(t, err)
			require.Len(t, page, 2)
			assert.Equal(t, "item-2", page[0].Name)
			assert.Equal(t, "item-4", page[1].Name)

			// CountPrecise inside tx applies KeepItem and sees uncommitted ACTIVE insert (3 -> 4)
			item6 := &keepItemTxModel{Name: "item-6-active", Active: true}
			require.NoError(t, txItems.Save(item6))
			item7 := &keepItemTxModel{Name: "item-7-inactive", Active: false}
			require.NoError(t, txItems.Save(item7))
			cnt, err := txItems.Query(thing.QueryParams{}).CountPrecise()
			require.NoError(t, err)
			assert.Equal(t, int64(4), cnt)

			// IN + Fetch edge cases: empty, duplicate, missing, pagination
			emptyIN, err := txUsers.Where("id IN (?)", []int64{}).Fetch(0, 10)
			require.NoError(t, err)
			assert.Empty(t, emptyIN)

			dupMissingIN, err := txUsers.Where("id IN (?)", []int64{u1.ID, u1.ID, 99999}).Order("id ASC").Fetch(0, 10)
			require.NoError(t, err)
			require.Len(t, dupMissingIN, 1)
			assert.Equal(t, u1.ID, dupMissingIN[0].ID)
			return nil
		})
		require.NoError(t, err)

		// Shared cache bypass counter check + multi-batch KeepItem pagination (>100 rows)
		mockCache := thingtest.NewMockCache()
		require.NoError(t, thing.Configure(db, mockCache, time.Minute))
		manyItems := make([]*keepItemTxModel, 120)
		for i := range manyItems {
			manyItems[i] = &keepItemTxModel{Name: fmt.Sprintf("bulk-%d", i), Active: i%3 == 0}
		}
		require.NoError(t, items.SaveMany(manyItems))
		mockCache.ResetCounters()

		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txItems, err := thing.UseTx[*keepItemTxModel](tx)
			require.NoError(t, err)
			page, err := txItems.Order("id ASC").Fetch(0, 40)
			require.NoError(t, err)
			assert.Len(t, page, 40)
			for _, it := range page {
				assert.True(t, it.Active)
			}
			return nil
		})
		require.NoError(t, err)
		snap := mockCache.CounterSnapshot()
		assert.Zero(t, snap["GetModel"], "tx reads must bypass shared model cache")
		assert.Zero(t, snap["MGetModel"], "tx reads must bypass shared model cache")
		assert.Zero(t, snap["GetQueryIDs"], "tx reads must bypass shared query cache")
	})
}
