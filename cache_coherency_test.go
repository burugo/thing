package thing

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing/common"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/internal/dbscan"
)

type coherencyDialector struct{}

func (coherencyDialector) Quote(ident string) string { return `"` + ident + `"` }
func (coherencyDialector) Placeholder(_ int) string  { return "?" }

type coherencySQLiteAdapter struct {
	db      *sql.DB
	builder SQLBuilder
}

type coherencySQLiteTx struct {
	tx *sql.Tx
}

func newCoherencySQLite(t *testing.T) DBAdapter {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "coherency.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`CREATE TABLE coherency_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		created_at DATETIME,
		updated_at DATETIME,
		deleted BOOLEAN DEFAULT FALSE,
		last_seq INTEGER
	);`)
	require.NoError(t, err)
	return &coherencySQLiteAdapter{db: db, builder: NewSQLBuilder(coherencyDialector{})}
}

func (a *coherencySQLiteAdapter) DB() *sql.DB         { return a.db }
func (a *coherencySQLiteAdapter) Builder() SQLBuilder { return a.builder }
func (a *coherencySQLiteAdapter) DialectName() string { return "sqlite" }
func (a *coherencySQLiteAdapter) Close() error        { return a.db.Close() }

func (a *coherencySQLiteAdapter) GetCount(ctx context.Context, table, where string, args []interface{}) (int64, error) {
	q := a.builder.BuildCountSQL(table, where)
	var c int64
	if err := a.db.QueryRowContext(ctx, q, args...).Scan(&c); err != nil {
		return 0, err
	}
	return c, nil
}

func (a *coherencySQLiteAdapter) BeginTx(ctx context.Context, opts *sql.TxOptions) (Tx, error) {
	tx, err := a.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &coherencySQLiteTx{tx: tx}, nil
}

func (a *coherencySQLiteAdapter) Exec(ctx context.Context, q string, args ...interface{}) (sql.Result, error) {
	return a.db.ExecContext(ctx, q, args...)
}

func (a *coherencySQLiteAdapter) Get(ctx context.Context, dest interface{}, q string, args ...interface{}) error {
	return scanOne(a.db.QueryContext(ctx, q, args...))(dest)
}

func (a *coherencySQLiteAdapter) Select(ctx context.Context, dest interface{}, q string, args ...interface{}) error {
	return scanMany(a.db.QueryContext(ctx, q, args...))(dest)
}

func (t *coherencySQLiteTx) Exec(ctx context.Context, q string, args ...interface{}) (sql.Result, error) {
	return t.tx.ExecContext(ctx, q, args...)
}

func (t *coherencySQLiteTx) Get(ctx context.Context, dest interface{}, q string, args ...interface{}) error {
	return scanOne(t.tx.QueryContext(ctx, q, args...))(dest)
}

func (t *coherencySQLiteTx) Select(ctx context.Context, dest interface{}, q string, args ...interface{}) error {
	return scanMany(t.tx.QueryContext(ctx, q, args...))(dest)
}
func (t *coherencySQLiteTx) Commit() error   { return t.tx.Commit() }
func (t *coherencySQLiteTx) Rollback() error { return t.tx.Rollback() }

func scanOne(rows *sql.Rows, qErr error) func(interface{}) error {
	return func(dest interface{}) error {
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		sd, err := dbscan.PrepareScanDest(reflect.ValueOf(dest).Elem(), cols)
		if err != nil {
			return err
		}
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return common.ErrNotFound
		}
		if err := rows.Scan(sd...); err != nil {
			return err
		}
		return rows.Err()
	}
}

func scanMany(rows *sql.Rows, qErr error) func(interface{}) error {
	return func(dest interface{}) error {
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		sliceVal := reflect.ValueOf(dest).Elem()
		elemType := sliceVal.Type().Elem()
		basic := dbscan.IsBasicType(elemType)
		for rows.Next() {
			if basic {
				ep := reflect.New(elemType)
				if err := rows.Scan(ep.Interface()); err != nil {
					return err
				}
				sliceVal.Set(reflect.Append(sliceVal, ep.Elem()))
				continue
			}
			ep := reflect.New(elemType)
			sd, err := dbscan.PrepareScanDest(ep.Elem(), cols)
			if err != nil {
				return err
			}
			if err := rows.Scan(sd...); err != nil {
				return err
			}
			sliceVal.Set(reflect.Append(sliceVal, ep.Elem()))
		}
		return rows.Err()
	}
}

type coherencyRun struct {
	BaseModel
	LastSeq int64 `db:"last_seq"`
}

func (coherencyRun) TableName() string { return "coherency_runs" }

func setupCoherencyEnv(t *testing.T) (DBAdapter, *Thing[*coherencyRun]) {
	t.Helper()
	db := newCoherencySQLite(t)
	lc := &localCache{}
	cache.ResetGlobalCacheIndex()
	require.NoError(t, Configure(db, lc, time.Minute))
	runs, err := Use[*coherencyRun]()
	require.NoError(t, err)
	t.Cleanup(func() {
		testHookAfterTxCommit = nil
		testHookBeforeBackfillCache = nil
		testHookAfterSaveDBBeforeFinalize = nil
		testHookBeforeQueryCacheSet = nil
		cache.ResetGlobalCacheIndex()
	})
	return db, runs
}

func TestCacheCoherency_DeterministicRaces(t *testing.T) {
	t.Run("late tx commit finalize must not regress cache from 25 to 23", func(t *testing.T) {
		db, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 21}
		require.NoError(t, runs.Save(r))

		t1Committed := make(chan struct{})
		t1Resume := make(chan struct{})
		type hookKey struct{}
		ctx1 := context.WithValue(context.Background(), hookKey{}, true)
		testHookAfterTxCommit = func(ctx context.Context) {
			if ctx.Value(hookKey{}) != nil {
				close(t1Committed)
				<-t1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Transaction(ctx1, func(tx *TxSession) error {
				txRuns, err := UseTx[*coherencyRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(r.ID)
				if err != nil {
					return err
				}
				cur.LastSeq = 23
				return txRuns.Save(cur)
			})
			assert.NoError(t, err)
		}()

		<-t1Committed
		// T2 commits LastSeq=25 and finalizes BEFORE T1 finalizes
		err := Transaction(context.Background(), func(tx *TxSession) error {
			txRuns, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			cur, err := txRuns.ByID(r.ID)
			if err != nil {
				return err
			}
			cur.LastSeq = 25
			return txRuns.Save(cur)
		})
		require.NoError(t, err)

		close(t1Resume)
		wg.Wait()

		var rawSeq int64
		require.NoError(t, db.DB().QueryRow(`SELECT last_seq FROM coherency_runs WHERE id = ?`, r.ID).Scan(&rawSeq))
		assert.Equal(t, int64(25), rawSeq)

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), got.LastSeq, "late tx finalize must not regress cache to 23")
	})

	t.Run("overlapping rolled-back tx must not leave stale 21 in cache", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 21}
		require.NoError(t, runs.Save(r))

		t1Committed := make(chan struct{})
		t1Resume := make(chan struct{})
		type hookKey struct{}
		ctx1 := context.WithValue(context.Background(), hookKey{}, true)
		testHookAfterTxCommit = func(ctx context.Context) {
			if ctx.Value(hookKey{}) != nil {
				close(t1Committed)
				<-t1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Transaction(ctx1, func(tx *TxSession) error {
				txRuns, err := UseTx[*coherencyRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(r.ID)
				if err != nil {
					return err
				}
				cur.LastSeq = 23
				return txRuns.Save(cur)
			})
			assert.NoError(t, err)
		}()

		<-t1Committed
		// T2 modifies same row then rolls back while T1 is paused before finalize
		rbErr := errors.New("t2 rollback")
		err := Transaction(context.Background(), func(tx *TxSession) error {
			txRuns, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			cur, err := txRuns.ByID(r.ID)
			if err != nil {
				return err
			}
			cur.LastSeq = 99
			if err := txRuns.Save(cur); err != nil {
				return err
			}
			return rbErr
		})
		require.ErrorIs(t, err, rbErr)

		close(t1Resume)
		wg.Wait()

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(23), got.LastSeq, "cache must reflect committed 23 after overlapping rollback")
	})

	t.Run("late save finalize must not resurrect deleted row", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 1}
		require.NoError(t, runs.Save(r))

		t1Committed := make(chan struct{})
		t1Resume := make(chan struct{})
		type hookKey struct{}
		ctx1 := context.WithValue(context.Background(), hookKey{}, true)
		testHookAfterTxCommit = func(ctx context.Context) {
			if ctx.Value(hookKey{}) != nil {
				close(t1Committed)
				<-t1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Transaction(ctx1, func(tx *TxSession) error {
				txRuns, err := UseTx[*coherencyRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(r.ID)
				if err != nil {
					return err
				}
				cur.LastSeq = 2
				return txRuns.Save(cur)
			})
			assert.NoError(t, err)
		}()

		<-t1Committed
		require.NoError(t, runs.Delete(r))
		close(t1Resume)
		wg.Wait()

		_, err := runs.ByID(r.ID)
		assert.ErrorIs(t, err, common.ErrNotFound, "late save finalize must not resurrect deleted row")
	})

	t.Run("stale read backfill must not overwrite newer committed value", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 23}
		require.NoError(t, runs.Save(r))
		require.NoError(t, runs.ClearCacheByID(context.Background(), r.ID))

		r1Read := make(chan struct{})
		r1Resume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeBackfillCache = func(ctx context.Context, tableName string) {
			if tableName == "coherency_runs" && hooked.CompareAndSwap(false, true) {
				close(r1Read)
				<-r1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.ByID(r.ID)
			assert.NoError(t, err)
		}()

		<-r1Read
		err := Transaction(context.Background(), func(tx *TxSession) error {
			txRuns, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			cur, err := txRuns.ByID(r.ID)
			if err != nil {
				return err
			}
			cur.LastSeq = 25
			return txRuns.Save(cur)
		})
		require.NoError(t, err)

		close(r1Resume)
		wg.Wait()

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), got.LastSeq, "stale read backfill must not overwrite 25 with 23")
	})

	t.Run("non-tx save out-of-order finalize must not regress cache", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 21}
		require.NoError(t, runs.Save(r))

		s1Paused := make(chan struct{})
		s1Resume := make(chan struct{})
		type hookKey struct{}
		ctx1 := context.WithValue(context.Background(), hookKey{}, true)
		testHookAfterSaveDBBeforeFinalize = func(ctx context.Context, tableName string) {
			if ctx.Value(hookKey{}) != nil {
				close(s1Paused)
				<-s1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			r1 := *r
			r1.LastSeq = 23
			assert.NoError(t, runs.WithContext(ctx1).Save(&r1))
		}()

		<-s1Paused
		r2 := *r
		r2.LastSeq = 25
		require.NoError(t, runs.Save(&r2))

		close(s1Resume)
		wg.Wait()

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), got.LastSeq, "non-tx save late finalize must not regress 25 to 23")
	})

	t.Run("stale list query backfill must not cache old IDs after concurrent insert", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 1}))

		params := QueryParams{Order: "id ASC"}
		q1Paused := make(chan struct{})
		q1Resume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeQueryCacheSet = func(ctx context.Context, tableName string) {
			if tableName == "coherency_runs" && hooked.CompareAndSwap(false, true) {
				close(q1Paused)
				<-q1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.Query(params).Fetch(0, 10)
			assert.NoError(t, err)
		}()

		<-q1Paused
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 2}))
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 3}))
		close(q1Resume)
		wg.Wait()

		after, err := runs.Query(params).Fetch(0, 10)
		require.NoError(t, err)
		assert.Len(t, after, 3, "stale list query backfill must not pin old 1-item list after concurrent inserts")
	})

	t.Run("stale NoneResult backfill must not hide concurrently inserted row", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		const missingID = int64(42)

		r1Read := make(chan struct{})
		r1Resume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeBackfillCache = func(ctx context.Context, tableName string) {
			if tableName == "coherency_runs" && hooked.CompareAndSwap(false, true) {
				close(r1Read)
				<-r1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.ByID(missingID)
			assert.ErrorIs(t, err, common.ErrNotFound)
		}()

		<-r1Read
		// Insert row with exact missingID while R1 is paused before caching NoneResult
		r := &coherencyRun{LastSeq: 7}
		r.ID = missingID
		_, err := runs.db.Exec(context.Background(), `INSERT INTO coherency_runs (id, created_at, updated_at, deleted, last_seq) VALUES (?, ?, ?, ?, ?)`,
			missingID, time.Now(), time.Now(), false, int64(7))
		require.NoError(t, err)
		require.NoError(t, InvalidateTableCaches(context.Background(), "coherency_runs"))

		close(r1Resume)
		wg.Wait()

		got, err := runs.ByID(missingID)
		require.NoError(t, err)
		assert.Equal(t, int64(7), got.LastSeq, "stale NoneResult must not hide inserted row")
	})

	t.Run("stale count backfill must not pin old count after concurrent insert", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 1}))

		params := QueryParams{Order: "id ASC"}
		q1Paused := make(chan struct{})
		q1Resume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeQueryCacheSet = func(ctx context.Context, tableName string) {
			if tableName == "coherency_runs" && hooked.CompareAndSwap(false, true) {
				close(q1Paused)
				<-q1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.Query(params).Count()
			assert.NoError(t, err)
		}()

		<-q1Paused
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 2}))
		require.NoError(t, runs.Save(&coherencyRun{LastSeq: 3}))
		close(q1Resume)
		wg.Wait()

		cnt, err := runs.Query(params).Count()
		require.NoError(t, err)
		assert.Equal(t, int64(3), cnt, "stale count backfill must not pin count at 1")
	})

	t.Run("ClearCacheByID invalidates epoch so stale reader cannot backfill", func(t *testing.T) {
		db, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 10}
		require.NoError(t, runs.Save(r))
		require.NoError(t, runs.ClearCacheByID(context.Background(), r.ID))

		r1Read := make(chan struct{})
		r1Resume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeBackfillCache = func(ctx context.Context, tableName string) {
			if tableName == "coherency_runs" && hooked.CompareAndSwap(false, true) {
				close(r1Read)
				<-r1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.ByID(r.ID)
			assert.NoError(t, err)
		}()

		<-r1Read
		_, err := db.Exec(context.Background(), `UPDATE coherency_runs SET last_seq = 99 WHERE id = ?`, r.ID)
		require.NoError(t, err)
		require.NoError(t, runs.ClearCacheByID(context.Background(), r.ID))

		close(r1Resume)
		wg.Wait()

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(99), got.LastSeq, "stale reader must not backfill 10 after ClearCacheByID")
	})

	t.Run("double save in tx racing with concurrent commit must not regress cache", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		r := &coherencyRun{LastSeq: 1}
		require.NoError(t, runs.Save(r))

		t1Committed := make(chan struct{})
		t1Resume := make(chan struct{})
		type hookKey struct{}
		ctx1 := context.WithValue(context.Background(), hookKey{}, true)
		testHookAfterTxCommit = func(ctx context.Context) {
			if ctx.Value(hookKey{}) != nil {
				close(t1Committed)
				<-t1Resume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Transaction(ctx1, func(tx *TxSession) error {
				txRuns, err := UseTx[*coherencyRun](tx)
				if err != nil {
					return err
				}
				cur, err := txRuns.ByID(r.ID)
				if err != nil {
					return err
				}
				cur.LastSeq = 2
				if err := txRuns.Save(cur); err != nil {
					return err
				}
				cur.LastSeq = 3
				return txRuns.Save(cur)
			})
			assert.NoError(t, err)
		}()

		<-t1Committed
		err := Transaction(context.Background(), func(tx *TxSession) error {
			txRuns, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			cur, err := txRuns.ByID(r.ID)
			if err != nil {
				return err
			}
			cur.LastSeq = 4
			return txRuns.Save(cur)
		})
		require.NoError(t, err)

		close(t1Resume)
		wg.Wait()

		got, err := runs.ByID(r.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(4), got.LastSeq, "double-save late tx finalize must not regress 4 to 3")
	})

	t.Run("tx Touch invalidation vs delayed model writeback must not regress cache", func(t *testing.T) {
		db, runs := setupCoherencyEnv(t)
		u := &coherencyRun{LastSeq: 21}
		require.NoError(t, runs.Save(u))

		ctx := context.Background()
		var rawErr error
		testHookAfterTxCommit = func(hookCtx context.Context) {
			testHookAfterTxCommit = nil
			rawErr = Transaction(hookCtx, func(tx *TxSession) error {
				_, e := tx.Exec(`UPDATE coherency_runs SET last_seq = 25 WHERE id = ?`, u.ID)
				tx.Touch("coherency_runs")
				return e
			})
		}

		require.NoError(t, Transaction(ctx, func(tx *TxSession) error {
			q, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			u.LastSeq = 23
			return q.Save(u)
		}))
		require.NoError(t, rawErr)

		var disk int64
		require.NoError(t, db.DB().QueryRow(`SELECT last_seq FROM coherency_runs WHERE id = ?`, u.ID).Scan(&disk))
		got, err := runs.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), disk)
		assert.Equal(t, disk, got.LastSeq, "delayed model writeback must not overwrite newer tx.Touch invalidation")
	})

	t.Run("tx Save vs direct InvalidateTableCaches must not regress cache", func(t *testing.T) {
		db, runs := setupCoherencyEnv(t)
		u := &coherencyRun{LastSeq: 21}
		require.NoError(t, runs.Save(u))

		ctx := context.Background()
		var invErr error
		testHookAfterTxCommit = func(hookCtx context.Context) {
			testHookAfterTxCommit = nil
			_, err := db.Exec(hookCtx, `UPDATE coherency_runs SET last_seq = 25 WHERE id = ?`, u.ID)
			require.NoError(t, err)
			invErr = InvalidateTableCaches(hookCtx, "coherency_runs")
		}

		require.NoError(t, Transaction(ctx, func(tx *TxSession) error {
			q, err := UseTx[*coherencyRun](tx)
			if err != nil {
				return err
			}
			u.LastSeq = 23
			return q.Save(u)
		}))
		require.NoError(t, invErr)

		got, err := runs.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), got.LastSeq)
	})

	t.Run("non-tx Save update and create vs InvalidateTableCaches must not regress cache", func(t *testing.T) {
		db, runs := setupCoherencyEnv(t)

		// Update case
		u := &coherencyRun{LastSeq: 1}
		require.NoError(t, runs.Save(u))
		testHookAfterSaveDBBeforeFinalize = func(hookCtx context.Context, tableName string) {
			testHookAfterSaveDBBeforeFinalize = nil
			_, err := db.Exec(hookCtx, `UPDATE coherency_runs SET last_seq = 10 WHERE id = ?`, u.ID)
			require.NoError(t, err)
			require.NoError(t, InvalidateTableCaches(hookCtx, tableName))
		}
		u.LastSeq = 2
		require.NoError(t, runs.Save(u))
		got, err := runs.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(10), got.LastSeq)

		// Create case (ID unknown before INSERT)
		created := &coherencyRun{LastSeq: 50}
		testHookAfterSaveDBBeforeFinalize = func(hookCtx context.Context, tableName string) {
			testHookAfterSaveDBBeforeFinalize = nil
			_, err := db.Exec(hookCtx, `UPDATE coherency_runs SET last_seq = 99 WHERE id = ?`, created.ID)
			require.NoError(t, err)
			require.NoError(t, InvalidateTableCaches(hookCtx, tableName))
		}
		require.NoError(t, runs.Save(created))
		gotCreated, err := runs.ByID(created.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(99), gotCreated.LastSeq)
	})

	t.Run("SaveMany vs tx Touch and mixed ORM Save with raw SQL Touch in same tx", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		ctx := context.Background()

		// Same tx mixing ORM Save + raw SQL + Touch
		u := &coherencyRun{LastSeq: 1}
		require.NoError(t, runs.Save(u))
		require.NoError(t, Transaction(ctx, func(tx *TxSession) error {
			q, err := UseTx[*coherencyRun](tx)
			require.NoError(t, err)
			u.LastSeq = 2
			require.NoError(t, q.Save(u))
			_, err = tx.Exec(`UPDATE coherency_runs SET last_seq = 7 WHERE id = ?`, u.ID)
			require.NoError(t, err)
			tx.Touch("coherency_runs")
			return nil
		}))
		got, err := runs.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(7), got.LastSeq)

		// SaveMany vs Touch in concurrent tx
		r2 := &coherencyRun{LastSeq: 10}
		require.NoError(t, runs.Save(r2))
		r2.LastSeq = 11
		var touchErr error
		testHookAfterTxCommit = func(hookCtx context.Context) {
			testHookAfterTxCommit = nil
			touchErr = Transaction(hookCtx, func(tx *TxSession) error {
				_, e := tx.Exec(`UPDATE coherency_runs SET last_seq = 30 WHERE id = ?`, r2.ID)
				tx.Touch("coherency_runs")
				return e
			})
		}
		require.NoError(t, Transaction(ctx, func(tx *TxSession) error {
			q, err := UseTx[*coherencyRun](tx)
			require.NoError(t, err)
			return q.SaveMany([]*coherencyRun{r2})
		}))
		require.NoError(t, touchErr)
		got2, err := runs.ByID(r2.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(30), got2.LastSeq)
	})

	t.Run("delayed read backfill vs tx Touch must not repopulate stale value", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		ctx := context.Background()
		u := &coherencyRun{LastSeq: 11}
		require.NoError(t, runs.Save(u))
		require.NoError(t, runs.ClearCacheByID(ctx, u.ID))

		readPaused := make(chan struct{})
		readResume := make(chan struct{})
		var hooked atomic.Bool
		testHookBeforeBackfillCache = func(context.Context, string) {
			if hooked.CompareAndSwap(false, true) {
				close(readPaused)
				<-readResume
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runs.ByID(u.ID)
			assert.NoError(t, err)
		}()

		<-readPaused
		require.NoError(t, Transaction(ctx, func(tx *TxSession) error {
			_, e := tx.Exec(`UPDATE coherency_runs SET last_seq = 44 WHERE id = ?`, u.ID)
			tx.Touch("coherency_runs")
			return e
		}))
		close(readResume)
		wg.Wait()

		got, err := runs.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(44), got.LastSeq)
	})

	t.Run("rolled back tx Touch releases modelInvActive and distinct ID writes still warm cache", func(t *testing.T) {
		_, runs := setupCoherencyEnv(t)
		ctx := context.Background()

		u1 := &coherencyRun{LastSeq: 1}
		u2 := &coherencyRun{LastSeq: 2}
		require.NoError(t, runs.Save(u1))
		require.NoError(t, runs.Save(u2))

		rbErr := errors.New("abort touch")
		err := Transaction(ctx, func(tx *TxSession) error {
			tx.Touch("coherency_runs")
			return rbErr
		})
		require.ErrorIs(t, err, rbErr)

		// After rollback, normal saves to distinct IDs on the same table must still
		// warm the cache (modelInvActive == 0 and no cross-ID invalidation).
		u1.LastSeq = 10
		u2.LastSeq = 20
		require.NoError(t, runs.Save(u1))
		require.NoError(t, runs.Save(u2))

		var cached1, cached2 coherencyRun
		require.NoError(t, runs.cache.GetModel(ctx, generateCacheKey("coherency_runs", u1.ID), &cached1))
		require.NoError(t, runs.cache.GetModel(ctx, generateCacheKey("coherency_runs", u2.ID), &cached2))
		assert.Equal(t, int64(10), cached1.LastSeq)
		assert.Equal(t, int64(20), cached2.LastSeq)
	})
}
