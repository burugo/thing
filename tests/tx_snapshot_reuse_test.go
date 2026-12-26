package thing_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
)

type dialectOverrideDB struct {
	*batchCountingDB
	dialect string
}

func (d *dialectOverrideDB) DialectName() string { return d.dialect }

func TestTxSnapshotReuse(t *testing.T) {
	t.Run("ByID then mutate then Save skips redundant getOriginalForSave", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "initial", Email: "init@example.com"}
		require.NoError(t, users.Save(u))

		db.resetAll()
		start := time.Now()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.ByID(u.ID)
			require.NoError(t, err)
			loaded.Name = "changed"
			return txUsers.Save(loaded)
		})
		elapsed := time.Since(start)
		require.NoError(t, err)

		sel, gets, execs := db.counts()
		t.Logf("ByID->Save in tx: select=%d get=%d exec=%d elapsed=%s", sel, gets, execs, elapsed)
		assert.Equal(t, 1, gets, "Save must reuse snapshot from ByID instead of re-reading")
		assert.Equal(t, 1, execs)

		after, err := users.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, "changed", after.Name)
	})

	t.Run("Fetch 100 then mutate then SaveMany skips all 100 getOriginalForSave reads", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		seed := makeNewUsers("snap", 100)
		require.NoError(t, users.SaveMany(seed))

		db.resetAll()
		start := time.Now()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.Order("id ASC").Fetch(0, 100)
			require.NoError(t, err)
			require.Len(t, loaded, 100)
			for _, u := range loaded {
				u.Name = "upd:" + u.Name
			}
			return txUsers.SaveMany(loaded)
		})
		elapsed := time.Since(start)
		require.NoError(t, err)

		sel, gets, execs := db.counts()
		t.Logf("Fetch(100)->SaveMany(100) in tx: select=%d get=%d exec=%d elapsed=%s", sel, gets, execs, elapsed)
		assert.Equal(t, 0, gets, "SaveMany must reuse snapshots from Fetch without any getOriginalForSave GET")
		assert.Equal(t, 2, sel, "Fetch(100) takes 1 ID SELECT + 1 batch entity SELECT")
		assert.Equal(t, 100, execs)

		got, err := users.ByID(seed[0].ID)
		require.NoError(t, err)
		assert.Equal(t, "upd:snap-0", got.Name)
	})

	t.Run("consecutive double Save invalidates old, middle, and final query caches", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "v1", Email: "double@example.com"}
		require.NoError(t, users.Save(u))

		qV1 := thing.QueryParams{Where: "name = ?", Args: []interface{}{"v1"}}
		qV2 := thing.QueryParams{Where: "name = ?", Args: []interface{}{"v2"}}
		qV3 := thing.QueryParams{Where: "name = ?", Args: []interface{}{"v3"}}

		r1, err := users.Query(qV1).Fetch(0, 10)
		require.NoError(t, err)
		require.Len(t, r1, 1)
		r2, err := users.Query(qV2).Fetch(0, 10)
		require.NoError(t, err)
		require.Empty(t, r2)
		r3, err := users.Query(qV3).Fetch(0, 10)
		require.NoError(t, err)
		require.Empty(t, r3)

		db.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			cur, err := txUsers.ByID(u.ID)
			require.NoError(t, err)

			cur.Name = "v2"
			require.NoError(t, txUsers.Save(cur))

			// Mutate same pointer again and save v3
			cur.Name = "v3"
			require.NoError(t, txUsers.Save(cur))

			// No-op save after v3 must issue 0 UPDATEs
			return txUsers.Save(cur)
		})
		require.NoError(t, err)

		_, gets, execs := db.counts()
		assert.Equal(t, 1, gets, "only initial ByID should GET; double Save + no-op Save reuse snapshots")
		assert.Equal(t, 2, execs, "v2 and v3 UPDATE only; third no-op Save must be skipped")

		afterV1, err := users.Query(qV1).Fetch(0, 10)
		require.NoError(t, err)
		assert.Empty(t, afterV1)
		afterV2, err := users.Query(qV2).Fetch(0, 10)
		require.NoError(t, err)
		assert.Empty(t, afterV2)
		afterV3, err := users.Query(qV3).Fetch(0, 10)
		require.NoError(t, err)
		require.Len(t, afterV3, 1)
		assert.Equal(t, "v3", afterV3[0].Name)

		afterModel, err := users.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, "v3", afterModel.Name)
	})

	t.Run("create-then-update and multi-handle snapshot sharing in same tx", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		db.resetAll()
		var createdID int64
		err := thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			h1, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			h2, err := thing.UseTx[*User](tx)
			require.NoError(t, err)

			u := &User{Name: "created", Email: "cu@example.com"}
			require.NoError(t, h1.Save(u))
			createdID = u.ID

			u.Name = "updated-via-h2"
			return h2.Save(u)
		})
		require.NoError(t, err)

		_, gets, execs := db.counts()
		assert.Equal(t, 0, gets, "create-then-update via second handle should reuse snapshot")
		assert.Equal(t, 2, execs)

		var name string
		require.NoError(t, db.DB().QueryRow(`SELECT name FROM users WHERE id = ?`, createdID).Scan(&name))
		assert.Equal(t, "updated-via-h2", name)
	})

	t.Run("tx.Exec and tx.Touch invalidate snapshots so Save re-reads DB", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "orig", Email: "exec@example.com"}
		require.NoError(t, users.Save(u))

		// Case 1: tx.Exec clears snapshots
		db.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.ByID(u.ID)
			require.NoError(t, err)

			_, err = tx.Exec(`UPDATE users SET name = ? WHERE id = ?`, "raw-sql-name", u.ID)
			require.NoError(t, err)

			// Caller still holds loaded.Name == "orig". Because snapshot was cleared,
			// Save must re-read DB ("raw-sql-name") and detect the change back to "orig".
			return txUsers.Save(loaded)
		})
		require.NoError(t, err)
		_, gets, _ := db.counts()
		assert.Equal(t, 2, gets, "Save after tx.Exec must re-read original from DB")
		var dbName string
		require.NoError(t, db.DB().QueryRow(`SELECT name FROM users WHERE id = ?`, u.ID).Scan(&dbName))
		assert.Equal(t, "orig", dbName)

		// Case 2: tx.Touch clears table snapshots
		db.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.ByID(u.ID)
			require.NoError(t, err)
			tx.Touch("users")
			loaded.Name = "after-touch"
			return txUsers.Save(loaded)
		})
		require.NoError(t, err)
		_, gets, _ = db.counts()
		assert.Equal(t, 2, gets, "Save after tx.Touch must re-read original from DB")
	})

	t.Run("delete then save and rollback do not reuse stale snapshot", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "del-me", Email: "del@example.com"}
		require.NoError(t, users.Save(u))

		db.resetAll()
		rbErr := errors.New("rollback")
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.ByID(u.ID)
			require.NoError(t, err)
			require.NoError(t, txUsers.Delete(loaded))

			loaded.Name = "after-delete"
			require.NoError(t, txUsers.Save(loaded))
			return rbErr
		})
		require.ErrorIs(t, err, rbErr)
		_, gets, _ := db.counts()
		assert.Equal(t, 2, gets, "Save after Delete must miss cleared snapshot and re-read DB")

		// Row still untouched after rollback
		after, err := users.ByID(u.ID)
		require.NoError(t, err)
		assert.Equal(t, "del-me", after.Name)
	})

	t.Run("non-sqlite dialect conservatively disables snapshot reuse", func(t *testing.T) {
		baseDB, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](baseDB, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "pg-orig", Email: "pg@example.com"}
		require.NoError(t, users.Save(u))

		pgDB := &dialectOverrideDB{batchCountingDB: baseDB, dialect: "postgres"}
		require.NoError(t, thing.Configure(pgDB, thing.DefaultLocalCache, time.Minute))

		baseDB.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			loaded, err := txUsers.ByID(u.ID)
			require.NoError(t, err)
			loaded.Name = fmt.Sprintf("pg-upd-%d", u.ID)
			return txUsers.Save(loaded)
		})
		require.NoError(t, err)

		_, gets, _ := baseDB.counts()
		assert.Equal(t, 2, gets, "non-sqlite dialect must re-read original from DB")
	})

	t.Run("diff-ignored persisted column stays populated in tx model cache", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		type secretModel struct {
			thing.BaseModel
			Name   string `db:"name"`
			Secret string `db:"secret" diff:"-"`
		}
		_, err := db.DB().Exec(`CREATE TABLE secret_models (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			name TEXT,
			secret TEXT
		);`)
		require.NoError(t, err)
		t.Cleanup(func() { clearLocalCacheTables(t, "secret_models") })

		secrets, err := thing.New[*secretModel](db, thing.DefaultLocalCache)
		require.NoError(t, err)

		var id int64
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txSecrets, err := thing.UseTx[*secretModel](tx)
			require.NoError(t, err)
			m := &secretModel{Name: "alpha", Secret: "top-secret"}
			if err := txSecrets.Save(m); err != nil {
				return err
			}
			id = m.ID
			return nil
		})
		require.NoError(t, err)

		// Read back from model cache (0 DB reads) and assert diff:"-" field was NOT zeroed
		db.resetAll()
		cached, err := secrets.ByID(id)
		require.NoError(t, err)
		sel, gets, _ := db.counts()
		assert.Zero(t, sel+gets, "post-commit read should hit model cache")
		assert.Equal(t, "top-secret", cached.Secret, "diff:- column must not be zeroed in model cache")
	})

	t.Run("direct ByIDs snapshot reuse, caller slice mutation isolation, and Touch scope", func(t *testing.T) {
		db, cleanup := setupSaveManyBatchDB(t, false)
		defer cleanup()

		users, err := thing.New[*User](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		u := &User{Name: "byids-orig", Email: "byids@example.com"}
		require.NoError(t, users.Save(u))

		// Direct ByIDs -> mutate -> Save skips getOriginalForSave
		db.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			got, err := txUsers.ByIDs([]int64{u.ID})
			require.NoError(t, err)
			got[u.ID].Name = "byids-upd"
			return txUsers.Save(got[u.ID])
		})
		require.NoError(t, err)
		sel, gets, execs := db.counts()
		assert.Equal(t, 1, sel)
		assert.Equal(t, 0, gets, "Save after direct ByIDs must reuse snapshot")
		assert.Equal(t, 1, execs)

		// Touching an unrelated table must preserve users snapshot
		db.resetAll()
		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txUsers, err := thing.UseTx[*User](tx)
			require.NoError(t, err)
			cur, err := txUsers.ByID(u.ID)
			require.NoError(t, err)
			tx.Touch("other_table")
			cur.Name = "after-unrelated-touch"
			return txUsers.Save(cur)
		})
		require.NoError(t, err)
		_, gets, _ = db.counts()
		assert.Equal(t, 1, gets, "touching unrelated table must not drop users snapshot")
		var dbName string
		require.NoError(t, db.DB().QueryRow(`SELECT name FROM users WHERE id = ?`, u.ID).Scan(&dbName))
		assert.Equal(t, "after-unrelated-touch", dbName)

		// Reference-type field isolation: mutating *Note in-place on the loaded struct
		// must NOT mutate the stored snapshot, so Save detects the change and updates DB.
		type noteModel struct {
			thing.BaseModel
			Note *string `db:"note"`
		}
		_, err = db.DB().Exec(`CREATE TABLE note_models (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME,
			updated_at DATETIME,
			deleted BOOLEAN DEFAULT FALSE,
			note TEXT
		);`)
		require.NoError(t, err)
		t.Cleanup(func() { clearLocalCacheTables(t, "note_models") })

		notes, err := thing.New[*noteModel](db, thing.DefaultLocalCache)
		require.NoError(t, err)
		initNote := "original-note"
		nm := &noteModel{Note: &initNote}
		require.NoError(t, notes.Save(nm))

		err = thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
			txNotes, err := thing.UseTx[*noteModel](tx)
			require.NoError(t, err)
			loaded, err := txNotes.ByID(nm.ID)
			require.NoError(t, err)
			require.NotNil(t, loaded.Note)
			*loaded.Note = "mutated-in-place"
			return txNotes.Save(loaded)
		})
		require.NoError(t, err)

		var dbNote string
		require.NoError(t, db.DB().QueryRow(`SELECT note FROM note_models WHERE id = ?`, nm.ID).Scan(&dbNote))
		assert.Equal(t, "mutated-in-place", dbNote, "in-place pointer mutation must still be detected as a diff against isolated snapshot")
	})
}
