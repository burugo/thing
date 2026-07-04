package thing_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/thingtest"
)

func TestTransaction_CommitsAcrossModelsAndInvalidatesCaches(t *testing.T) {
	users, mockCache, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	require.NoError(t, thing.Configure(db, mockCache, time.Minute))

	books, err := thing.New[*Book](db, mockCache)
	require.NoError(t, err)

	ctx := context.Background()
	params := thing.QueryParams{Where: "name = ?", Args: []interface{}{"Tx Created"}, Order: "id ASC"}
	initial, err := users.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Empty(t, initial)
	mockCache.ResetCalls()

	var createdID int64
	err = thing.Transaction(ctx, func(tx *thing.TxSession) error {
		txUsers, err := thing.UseTx[*User](tx)
		if err != nil {
			return err
		}
		txBooks, err := thing.UseTx[*Book](tx)
		if err != nil {
			return err
		}

		created := &User{Name: "Tx Created", Email: "tx-created@example.com"}
		if err := txUsers.Save(created); err != nil {
			return err
		}
		createdID = created.ID
		if err := txBooks.Save(&Book{Title: "Tx Book", UserID: created.ID}); err != nil {
			return err
		}

		inTx, err := txUsers.ByID(created.ID)
		if err != nil {
			return err
		}
		assert.Equal(t, "Tx Created", inTx.Name)
		return nil
	})
	require.NoError(t, err)
	require.NotZero(t, createdID)
	assert.Greater(t, mockCache.Counters["SetModel"], 0, "commit should finalize model cache writes")

	afterCommit, err := users.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, afterCommit, 1)
	assert.Equal(t, createdID, afterCommit[0].ID)

	createdBooks, err := books.Query(thing.QueryParams{Where: "user_id = ?", Args: []interface{}{createdID}}).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, createdBooks, 1)
	assert.Equal(t, "Tx Book", createdBooks[0].Title)
}

func TestTransaction_RollbackSkipsCacheFinalization(t *testing.T) {
	users, mockCache, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	require.NoError(t, thing.Configure(db, mockCache, time.Minute))

	ctx := context.Background()
	params := thing.QueryParams{Where: "name = ?", Args: []interface{}{"Tx Rolled Back"}, Order: "id ASC"}
	initial, err := users.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Empty(t, initial)
	mockCache.ResetCalls()

	expected := errors.New("rollback requested")
	err = thing.Transaction(ctx, func(tx *thing.TxSession) error {
		txUsers, err := thing.UseTx[*User](tx)
		if err != nil {
			return err
		}
		if err := txUsers.Save(&User{Name: "Tx Rolled Back", Email: "tx-rollback@example.com"}); err != nil {
			return err
		}
		return expected
	})
	require.ErrorIs(t, err, expected)
	assert.Zero(t, mockCache.Counters["SetModel"], "rolled-back transaction must not write model cache")
	assert.Zero(t, mockCache.Counters["Delete"], "rolled-back transaction must not invalidate query caches")

	afterRollback, err := users.Query(params).Fetch(0, 10)
	require.NoError(t, err)
	require.Empty(t, afterRollback)
}

func TestTransaction_TouchInvalidatesRawSQLTableCaches(t *testing.T) {
	users, mockCache, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	require.NoError(t, thing.Configure(db, mockCache, time.Minute))

	ctx := context.Background()
	user := &User{Name: "Touch User", Email: "touch-old@example.com"}
	require.NoError(t, users.Save(user))

	oldParams := thing.QueryParams{Where: "email = ?", Args: []interface{}{"touch-old@example.com"}, Order: "id ASC"}
	warm, err := users.Query(oldParams).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, warm, 1)
	mockCache.ResetCalls()

	err = thing.Transaction(ctx, func(tx *thing.TxSession) error {
		_, err := tx.Exec("UPDATE users SET email = ? WHERE id = ?", "touch-new@example.com", user.ID)
		if err != nil {
			return err
		}
		tx.Touch("users")
		return nil
	})
	require.NoError(t, err)
	assert.Greater(t, mockCache.Counters["Delete"], 0, "Touch should delete registered query caches")
	assert.Greater(t, mockCache.DeleteByPrefixCalls, 0, "Touch should delete object cache entries by table prefix")

	oldResults, err := users.Query(oldParams).Fetch(0, 10)
	require.NoError(t, err)
	assert.Empty(t, oldResults)

	newResults, err := users.Query(thing.QueryParams{Where: "email = ?", Args: []interface{}{"touch-new@example.com"}}).Fetch(0, 10)
	require.NoError(t, err)
	require.Len(t, newResults, 1)
	assert.Equal(t, "touch-new@example.com", newResults[0].Email)
}

func TestTransaction_RejectsNestedTransactions(t *testing.T) {
	_, mockCache, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	require.NoError(t, thing.Configure(db, mockCache, time.Minute))

	err := thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
		return thing.Transaction(tx.Context(), func(_ *thing.TxSession) error {
			return nil
		})
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nested transaction")
}

func TestTransaction_RollbackSkipsSoftDeleteAfterHook(t *testing.T) {
	users, mockCache, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()
	require.NoError(t, thing.Configure(db, mockCache, time.Minute))
	thingtest.ResetListeners()
	defer thingtest.ResetListeners()

	user := &User{Name: "SoftDelete Tx", Email: "soft-delete-tx@example.com"}
	require.NoError(t, users.Save(user))

	var afterSoftDeleteCalls int64
	thing.RegisterListener(thing.EventTypeAfterSoftDelete, func(ctx context.Context, eventType thing.EventType, model interface{}, eventData interface{}) error {
		if _, ok := model.(*User); ok {
			atomic.AddInt64(&afterSoftDeleteCalls, 1)
		}
		return nil
	})

	expected := errors.New("rollback requested")
	err := thing.Transaction(context.Background(), func(tx *thing.TxSession) error {
		txUsers, err := thing.UseTx[*User](tx)
		if err != nil {
			return err
		}
		if err := txUsers.SoftDelete(user); err != nil {
			return err
		}
		return expected
	})
	require.ErrorIs(t, err, expected)
	assert.Zero(t, atomic.LoadInt64(&afterSoftDeleteCalls), "rolled-back soft delete must not fire AfterSoftDelete")
}
