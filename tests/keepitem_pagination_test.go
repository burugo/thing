package thing_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/internal/cache"
)

type keepItemPageRow struct {
	thing.BaseModel
	Name   string `db:"name"`
	Active bool   `db:"active"`
}

func (keepItemPageRow) TableName() string          { return "keepitem_page_rows" }
func (r keepItemPageRow) KeepItem() bool           { return r.Active && !r.Deleted }
func (r keepItemPageRow) KeepItemFields() []string { return []string{"active"} }

func setupKeepItemPageDB(t *testing.T) (*batchCountingDB, *thing.Thing[*keepItemPageRow], func()) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "keepitem_page.db") + "?_journal_mode=WAL"
	adapter, err := sqlite.NewSQLiteAdapter(dsn)
	require.NoError(t, err)

	wrapped := &batchCountingDB{faultInjectDB: &faultInjectDB{DBAdapter: adapter}}
	cache.ResetGlobalCacheIndex()
	clearLocalCacheTables(t, "keepitem_page_rows")
	require.NoError(t, thing.Configure(wrapped, thing.DefaultLocalCache, time.Minute))
	require.NoError(t, thing.AutoMigrate(&keepItemPageRow{}))
	require.NoError(t, thing.InvalidateTableCaches(context.Background(), "keepitem_page_rows"))

	rows, err := thing.Use[*keepItemPageRow]()
	require.NoError(t, err)

	cleanup := func() {
		clearLocalCacheTables(t, "keepitem_page_rows")
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return wrapped, rows, cleanup
}

func rowNames(items []*keepItemPageRow) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Name
	}
	return out
}

func TestKeepItemPagination_ConsistentAcrossPaths(t *testing.T) {
	t.Run("non-zero offset matches across ordinary cached, uncached cursor, admitted cursor, and tx", func(t *testing.T) {
		_, rows, cleanup := setupKeepItemPageDB(t)
		defer cleanup()

		// IDs 1..10; only even IDs are visible -> [2, 4, 6, 8, 10]
		for i := 1; i <= 10; i++ {
			require.NoError(t, rows.Save(&keepItemPageRow{Name: fmt.Sprint(i), Active: i%2 == 0}))
		}

		// Ordinary cached path
		items, err := rows.Where("id < ?", 100).Order("id ASC").Fetch(2, 2)
		require.NoError(t, err)
		assert.Equal(t, []string{"6", "8"}, rowNames(items), "ordinary cached Fetch(2,2)")

		// Exhaust range template direct limit (16) so id < 500 hits uncached path on 1st call
		for c := 101; c < 124; c++ {
			_, err := rows.Where("id < ?", c).Order("id ASC").Fetch(0, 2)
			require.NoError(t, err)
		}

		// High-cardinality 1st call (uncached)
		items, err = rows.Where("id < ?", 500).Order("id ASC").Fetch(2, 2)
		require.NoError(t, err)
		assert.Equal(t, []string{"6", "8"}, rowNames(items), "high-cardinality first (uncached) Fetch(2,2)")

		// High-cardinality 2nd call (admitted)
		items, err = rows.Where("id < ?", 500).Order("id ASC").Fetch(2, 2)
		require.NoError(t, err)
		assert.Equal(t, []string{"6", "8"}, rowNames(items), "high-cardinality second (admitted) Fetch(2,2)")

		// Transactional query
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txRows, err := thing.UseTx[*keepItemPageRow](tx)
			require.NoError(t, err)
			items, err := txRows.Where("id < ?", 500).Order("id ASC").Fetch(2, 2)
			require.NoError(t, err)
			assert.Equal(t, []string{"6", "8"}, rowNames(items), "transactional Fetch(2,2)")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("multi-batch scan, heavy filtering, offset past end, WithDeleted, and CountPrecise consistency", func(t *testing.T) {
		db, rows, cleanup := setupKeepItemPageDB(t)
		defer cleanup()

		// 260 rows: first 120 are inactive (heavy filtering), then every 2nd row is active (70 visible total: 122, 124, ..., 260)
		batch := make([]*keepItemPageRow, 260)
		var wantVisible []string
		for i := 1; i <= 260; i++ {
			active := i > 120 && i%2 == 0
			name := fmt.Sprint(i)
			batch[i-1] = &keepItemPageRow{Name: name, Active: active}
			if active {
				wantVisible = append(wantVisible, name)
			}
		}
		require.NoError(t, rows.SaveMany(batch))

		// Exhaust range template direct limit so uncached path is exercised too
		for c := 600; c < 620; c++ {
			_, err := rows.Where("id < ?", c).Order("id ASC").Fetch(0, 1)
			require.NoError(t, err)
		}

		// Heavy filtering + non-zero offset across batches
		wantSlice := wantVisible[25:35]
		uncached, err := rows.Where("id < ?", 999).Order("id ASC").Fetch(25, 10)
		require.NoError(t, err)
		assert.Equal(t, wantSlice, rowNames(uncached))

		// Model cache reuse check: reading returned row hits model cache (0 DB reads)
		db.resetAll()
		got, err := rows.ByID(uncached[0].ID)
		require.NoError(t, err)
		assert.Equal(t, uncached[0].ID, got.ID)
		sel, gets, _ := db.counts()
		assert.Zero(t, sel+gets, "custom KeepItem fetchUncached must reuse/warm model cache")

		// Offset exceeding visible count returns empty slice
		pastEnd, err := rows.Where("id < ?", 999).Order("id ASC").Fetch(len(wantVisible)+5, 10)
		require.NoError(t, err)
		assert.Empty(t, pastEnd)

		// IncludeDeleted via WithDeleted ignores KeepItem and returns raw rows
		withDel, err := rows.Where("id < ?", 999).Order("id ASC").WithDeleted().Fetch(0, 5)
		require.NoError(t, err)
		assert.Equal(t, []string{"1", "2", "3", "4", "5"}, rowNames(withDel))

		// CountPrecise matches full Fetch pagination both outside and inside tx
		preciseOutside, err := rows.Where("id < ?", 999).Order("id ASC").CountPrecise()
		require.NoError(t, err)
		assert.Equal(t, int64(len(wantVisible)), preciseOutside)

		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txRows, err := thing.UseTx[*keepItemPageRow](tx)
			require.NoError(t, err)
			inTxPage, err := txRows.Where("id < ?", 999).Order("id ASC").Fetch(25, 10)
			require.NoError(t, err)
			assert.Equal(t, wantSlice, rowNames(inTxPage))

			inTxPastEnd, err := txRows.Where("id < ?", 999).Order("id ASC").Fetch(len(wantVisible), 10)
			require.NoError(t, err)
			assert.Empty(t, inTxPastEnd)

			preciseTx, err := txRows.Where("id < ?", 999).Order("id ASC").CountPrecise()
			require.NoError(t, err)
			assert.Equal(t, int64(len(wantVisible)), preciseTx)
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("pagination beyond cacheListCountLimit (200 visible rows) stays exact", func(t *testing.T) {
		_, rows, cleanup := setupKeepItemPageDB(t)
		defer cleanup()

		// 220 visible rows (even IDs from 1..440)
		batch := make([]*keepItemPageRow, 440)
		var wantVisible []string
		for i := 1; i <= 440; i++ {
			active := i%2 == 0
			name := fmt.Sprint(i)
			batch[i-1] = &keepItemPageRow{Name: name, Active: active}
			if active {
				wantVisible = append(wantVisible, name)
			}
		}
		require.NoError(t, rows.SaveMany(batch))

		q := rows.Where("id < ?", 1000).Order("id ASC")
		// Warm list cache (capped at 200 visible IDs)
		firstPage, err := q.Fetch(0, 5)
		require.NoError(t, err)
		assert.Equal(t, wantVisible[0:5], rowNames(firstPage))

		// Now paginate past visible index 200 (must NOT treat offset 205 as SQL OFFSET 205!)
		tailPage, err := q.Fetch(205, 5)
		require.NoError(t, err)
		assert.Equal(t, wantVisible[205:210], rowNames(tailPage))
	})
}
