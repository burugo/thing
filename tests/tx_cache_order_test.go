package thing_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/drivers/db/sqlite"
	"github.com/burugo/thing/internal/cache"
)

type stressRun struct {
	thing.BaseModel
	LastSeq int64 `db:"last_seq"`
}

func (stressRun) TableName() string { return "stress_runs" }

type stressEvent struct {
	thing.BaseModel
	RunID int64  `db:"run_id,index"`
	Seq   int64  `db:"seq"`
	Kind  string `db:"kind"`
}

func (stressEvent) TableName() string { return "stress_events" }

func setupStressDB(t testing.TB) (thing.DBAdapter, string, func()) {
	t.Helper()
	dbFile := filepath.Join(t.TempDir(), "stress.db")
	dsn := dbFile + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	adapter, err := sqlite.NewSQLiteAdapter(dsn)
	require.NoError(t, err)

	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE TABLE stress_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			last_seq INTEGER
		);`,
		`CREATE TABLE stress_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			run_id INTEGER,
			seq INTEGER,
			kind TEXT,
			UNIQUE(run_id, seq)
		);`,
	} {
		_, err = adapter.Exec(ctx, stmt)
		require.NoError(t, err)
	}

	cache.ResetGlobalCacheIndex()
	require.NoError(t, thing.Configure(adapter, thing.DefaultLocalCache, time.Minute))
	if cleaner, ok := thing.DefaultLocalCache.(prefixCleaner); ok {
		_ = cleaner.DeleteByPrefix(ctx, "stress_runs:")
		_ = cleaner.DeleteByPrefix(ctx, "stress_events:")
		_ = cleaner.DeleteByPrefix(ctx, "list:")
		_ = cleaner.DeleteByPrefix(ctx, "count:")
	}

	cleanup := func() {
		if cleaner, ok := thing.DefaultLocalCache.(prefixCleaner); ok {
			_ = cleaner.DeleteByPrefix(ctx, "stress_runs:")
			_ = cleaner.DeleteByPrefix(ctx, "stress_events:")
			_ = cleaner.DeleteByPrefix(ctx, "list:")
			_ = cleaner.DeleteByPrefix(ctx, "count:")
		}
		cache.ResetGlobalCacheIndex()
		_ = adapter.Close()
	}
	return adapter, dsn, cleanup
}

func TestConcurrentTxAppendBatches_WALImmediateRealLocalCache(t *testing.T) {
	_, dsn, cleanup := setupStressDB(t)
	defer cleanup()

	ctx := context.Background()
	runs, err := thing.Use[*stressRun]()
	require.NoError(t, err)
	events, err := thing.Use[*stressEvent]()
	require.NoError(t, err)

	run := &stressRun{LastSeq: 1}
	require.NoError(t, runs.Save(run))
	require.NoError(t, events.Save(&stressEvent{RunID: run.ID, Seq: 1, Kind: "run.accepted"}))

	// Warm run and event list cache
	warmRun, err := runs.ByID(run.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), warmRun.LastSeq)
	warmEvents, err := events.Where("run_id = ?", run.ID).Order("seq ASC").Fetch(0, 100)
	require.NoError(t, err)
	require.Len(t, warmEvents, 1)

	const workers = 12
	start := make(chan struct{})
	errs := make(chan error, workers)
	var ready sync.WaitGroup
	ready.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			ready.Done()
			<-start
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txRuns, err := thing.UseTx[*stressRun](tx)
				if err != nil {
					return err
				}
				txEvents, err := thing.UseTx[*stressEvent](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(run.ID)
				if err != nil {
					return err
				}
				e1 := &stressEvent{RunID: run.ID, Seq: cur.LastSeq + 1, Kind: "message.delta"}
				e2 := &stressEvent{RunID: run.ID, Seq: cur.LastSeq + 2, Kind: "message.delta"}
				if err := txEvents.Save(e1); err != nil {
					return err
				}
				if err := txEvents.Save(e2); err != nil {
					return err
				}
				cur.LastSeq += 2
				return txRuns.Save(cur)
			})
			errs <- err
		}()
	}
	ready.Wait()
	close(start)
	for i := 0; i < workers; i++ {
		require.NoError(t, <-errs)
	}

	// Independent raw connection read
	rawDB, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer rawDB.Close()

	var rawLastSeq int64
	require.NoError(t, rawDB.QueryRow(`SELECT last_seq FROM stress_runs WHERE id = ?`, run.ID).Scan(&rawLastSeq))
	rows, err := rawDB.Query(`SELECT seq FROM stress_events WHERE run_id = ? ORDER BY seq ASC`, run.ID)
	require.NoError(t, err)
	var rawSeqs []int64
	for rows.Next() {
		var s int64
		require.NoError(t, rows.Scan(&s))
		rawSeqs = append(rawSeqs, s)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	byID, err := runs.ByID(run.ID)
	require.NoError(t, err)
	byIDs, err := runs.ByIDs([]int64{run.ID})
	require.NoError(t, err)
	fetchedRuns, err := runs.Where("id = ?", run.ID).Fetch(0, 10)
	require.NoError(t, err)
	fetchedEvents, err := events.Where("run_id = ?", run.ID).Order("seq ASC").Fetch(0, 100)
	require.NoError(t, err)

	if rawLastSeq != 25 || byID.LastSeq != 25 || byIDs[run.ID].LastSeq != 25 ||
		len(fetchedRuns) != 1 || fetchedRuns[0].LastSeq != 25 || len(fetchedEvents) != 25 {
		fetchedLastSeq := int64(-1)
		if len(fetchedRuns) > 0 {
			fetchedLastSeq = fetchedRuns[0].LastSeq
		}
		t.Logf("DIAGNOSTIC: rawLastSeq=%d rawSeqs=%d byID=%d byIDs=%d fetchRuns=%d fetchRunSeq=%d fetchEvents=%d",
			rawLastSeq, len(rawSeqs), byID.LastSeq, byIDs[run.ID].LastSeq,
			len(fetchedRuns), fetchedLastSeq, len(fetchedEvents))
		_ = runs.ClearCacheByID(ctx, run.ID)
		cleared, cErr := runs.ByID(run.ID)
		t.Logf("DIAGNOSTIC after ClearCacheByID: lastSeq=%d err=%v", cleared.LastSeq, cErr)
	}

	assert.Equal(t, int64(25), rawLastSeq)
	assert.Len(t, rawSeqs, 25)
	assert.Equal(t, int64(25), byID.LastSeq)
	assert.Equal(t, int64(25), byIDs[run.ID].LastSeq)
	require.Len(t, fetchedRuns, 1)
	assert.Equal(t, int64(25), fetchedRuns[0].LastSeq)
	require.Len(t, fetchedEvents, 25)
	for i := 0; i < 25; i++ {
		assert.Equal(t, int64(i+1), rawSeqs[i])
		assert.Equal(t, int64(i+1), fetchedEvents[i].Seq)
	}
}

func BenchmarkConcurrentTxSameKey(b *testing.B) {
	_, _, cleanup := setupStressDB(b)
	defer cleanup()
	runs, err := thing.Use[*stressRun]()
	if err != nil {
		b.Fatal(err)
	}
	r := &stressRun{LastSeq: 1}
	if err := runs.Save(r); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txRuns, err := thing.UseTx[*stressRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(r.ID)
				if err != nil {
					return err
				}
				cur.LastSeq++
				return txRuns.Save(cur)
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkConcurrentTxDistinctKeys(b *testing.B) {
	_, _, cleanup := setupStressDB(b)
	defer cleanup()
	runs, err := thing.Use[*stressRun]()
	if err != nil {
		b.Fatal(err)
	}
	const keys = 64
	ids := make([]int64, keys)
	for i := 0; i < keys; i++ {
		r := &stressRun{LastSeq: 1}
		if err := runs.Save(r); err != nil {
			b.Fatal(err)
		}
		ids[i] = r.ID
	}
	ctx := context.Background()
	var counter sync.Mutex
	idx := 0
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		counter.Lock()
		id := ids[idx%keys]
		idx++
		counter.Unlock()
		for pb.Next() {
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txRuns, err := thing.UseTx[*stressRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(id)
				if err != nil {
					return err
				}
				cur.LastSeq++
				return txRuns.Save(cur)
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
