package thing_test

import (
	"context"
	"testing"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestThing_ByID_Found(t *testing.T) {
	// Set up test DB and cache
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Create a test user
	user := &User{Name: "Test User", Email: "test@example.com"}

	// Save the user to get an ID
	err := th.Save(user)
	require.NoError(t, err)
	require.NotZero(t, user.ID, "User ID should be set after Save")

	// Retrieve the user by ID
	foundUser, err := th.ByID(user.ID)
	require.NoError(t, err)
	assert.Equal(t, user.ID, foundUser.ID)
	assert.Equal(t, user.Name, foundUser.Name)
	assert.Equal(t, user.Email, foundUser.Email)
}

func TestThing_ByID_NotFound(t *testing.T) {
	// Set up test DB and cache
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Try to retrieve a non-existent user
	nonExistentID := int64(999)
	_, err := th.ByID(nonExistentID)
	assert.Error(t, err)
	assert.Equal(t, common.ErrNotFound, err)
}

func TestThing_Save_Create(t *testing.T) {
	// Set up test DB and cache
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Create a new user
	user := &User{
		Name:  "New User",
		Email: "new@example.com",
	}

	// Verify user has no ID yet
	assert.Zero(t, user.ID, "New user should have zero ID")

	// Save the user (create operation)
	err := th.Save(user)
	require.NoError(t, err)

	// Verify ID was assigned
	assert.NotZero(t, user.ID, "User should have non-zero ID after create")

	// Verify user was actually saved to the database
	foundUser, err := th.ByID(user.ID)
	require.NoError(t, err)
	assert.Equal(t, user.ID, foundUser.ID)
	assert.Equal(t, user.Name, foundUser.Name)
	assert.Equal(t, user.Email, foundUser.Email)
}

func TestThing_Save_Update(t *testing.T) {
	// Set up test DB and cache
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Create a new user
	user := &User{
		Name:  "Original Name",
		Email: "original@example.com",
	}

	// Save the user initially
	err := th.Save(user)
	require.NoError(t, err)
	originalID := user.ID
	require.NotZero(t, originalID, "User should have ID after initial save")

	// Update the user
	user.Name = "Updated Name"
	user.Email = "updated@example.com"

	// Save the changes
	err = th.Save(user)
	require.NoError(t, err)

	// Verify ID didn't change
	assert.Equal(t, originalID, user.ID, "User ID should not change after update")

	// Verify changes were saved to the database
	foundUser, err := th.ByID(user.ID)
	require.NoError(t, err)
	assert.Equal(t, "Updated Name", foundUser.Name)
	assert.Equal(t, "updated@example.com", foundUser.Email)
}

func TestThing_SaveManyCreatesAndUpdatesInTransaction(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	alice := &User{Name: "Batch Alice", Email: "batch-alice@example.com"}
	bob := &User{Name: "Batch Bob", Email: "batch-bob@example.com"}
	err := th.SaveMany([]*User{alice, bob})
	require.NoError(t, err)
	require.NotZero(t, alice.ID)
	require.NotZero(t, bob.ID)

	alice.Name = "Batch Alice Updated"
	bob.Name = "Batch Bob Updated"
	err = th.SaveMany([]*User{alice, bob})
	require.NoError(t, err)

	foundAlice, err := th.ByID(alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "Batch Alice Updated", foundAlice.Name)
	foundBob, err := th.ByID(bob.ID)
	require.NoError(t, err)
	assert.Equal(t, "Batch Bob Updated", foundBob.Name)
}

func TestThing_SaveManyRollsBackWhenItemFails(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	first := &User{Name: "Batch Rollback", Email: "batch-rollback@example.com"}
	err := th.SaveMany([]*User{first, nil})
	require.Error(t, err)
	require.NotZero(t, first.ID, "insert ran before rollback and assigned an ID")

	_, err = th.ByID(first.ID)
	assert.ErrorIs(t, err, common.ErrNotFound)
}

func TestThing_Save_UnchangedExistingDoesNotTouchUpdatedAt(t *testing.T) {
	th, _, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	mockDB := db.(*mockDBAdapter)
	user := &User{Name: "Stable User", Email: "stable@example.com"}
	err := th.Save(user)
	require.NoError(t, err)
	originalUpdatedAt := user.UpdatedAt
	require.False(t, originalUpdatedAt.IsZero(), "create should set UpdatedAt")

	mockDB.ResetCounts()
	time.Sleep(time.Millisecond)
	err = th.Save(user)
	require.NoError(t, err)

	assert.Equal(t, 0, mockDB.ExecCount, "unchanged existing Save should not execute SQL")
	assert.Equal(t, 0, mockDB.SelectCount, "unchanged existing Save should not execute SQL")
	assert.Equal(t, originalUpdatedAt, user.UpdatedAt, "unchanged existing Save should not change UpdatedAt")
}

func TestThing_Save_ChangedExistingRefreshesUpdatedAt(t *testing.T) {
	th, _, db, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	mockDB := db.(*mockDBAdapter)
	user := &User{Name: "Changing User", Email: "changing@example.com"}
	err := th.Save(user)
	require.NoError(t, err)
	originalUpdatedAt := user.UpdatedAt
	require.False(t, originalUpdatedAt.IsZero(), "create should set UpdatedAt")

	mockDB.ResetCounts()
	time.Sleep(time.Millisecond)
	user.Name = "Changed User"
	err = th.Save(user)
	require.NoError(t, err)

	assert.Equal(t, 1, mockDB.ExecCount, "changed existing Save should execute SQL")
	assert.True(t, user.UpdatedAt.After(originalUpdatedAt), "changed existing Save should refresh UpdatedAt")
}

func TestThing_Delete(t *testing.T) {
	// Set up test DB and cache
	th, mockCache, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Create a new user
	user := &User{
		Name:  "Delete Me",
		Email: "delete@example.com",
	}

	// Save the user
	err := th.Save(user)
	require.NoError(t, err)
	require.NotZero(t, user.ID, "User should have ID after save")

	// Verify user exists
	_, err = th.ByID(user.ID)
	require.NoError(t, err, "User should exist before deletion")

	// Define query params used for caching tests
	countParams := thing.QueryParams{Where: "name = ?", Args: []interface{}{user.Name}}
	listParams := thing.QueryParams{Where: "email LIKE ?", Args: []interface{}{"%example.com"}}

	// --- Populate caches BEFORE delete ---
	// Perform a count query to cache it
	countResult := th.Query(countParams)
	count, err := countResult.Count()
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)

	// Perform a list query to cache it
	listResult := th.Query(listParams)
	list, err := listResult.Fetch(0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Equal(t, user.ID, list[0].ID)
	// --- End cache population ---

	// Reset calls *after* populating caches but *before* the action being tested (Delete)
	mockCache.ResetCalls() // Reset counters to isolate Delete actions

	// Delete the user
	err = th.Delete(user)
	require.NoError(t, err)

	// Verify user no longer exists
	_, err = th.ByID(user.ID)
	assert.Error(t, err)
	assert.Equal(t, common.ErrNotFound, err, "User should not exist after deletion")

	// Access the Counters map directly
	// Check counts *after* the Delete operation.
	assert.Equal(t, 0, mockCache.Counters["DeleteModel"], "Expected 0 DeleteModel calls")
	// Expect 4 deletes: 1 for the model itself, 1 for the invalidated list cache,
	// and 2 for affected count caches.
	assert.Equal(t, 4, mockCache.Counters["Delete"], "Expected 4 Delete calls (model + list + count invalidation)")

	// Cache invalidation reads list cache only; count caches are deleted without reading.
	// We now DELETE the list cache instead of setting it.
	assert.Equal(t, 0, mockCache.Counters["Get"], "Expected 0 Gets (count caches are invalidated without reading)")
	// Expect 1 GetQueryIDs: During the initial read in handleDeleteInQueryCaches Phase 2.
	assert.Equal(t, 1, mockCache.Counters["GetQueryIDs"], "Expected 1 GetQueryIDs (initial read in Delete)")
	assert.Equal(t, 0, mockCache.Counters["SetQueryIDs"], "Expected 0 SetQueryIDs (list email is now deleted)")
	// Expect 1 set: NoneResult caching by post-delete ByID check.
	assert.Equal(t, 1, mockCache.Counters["Set"], "Expected 1 Set (NoneResult only)")

	// Verify user is actually gone from DB
	_, _ = th.ByID(1)
}

func TestThing_DeleteManyDeletesInTransaction(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	alice := &User{Name: "DeleteMany Alice", Email: "delete-many-alice@example.com"}
	bob := &User{Name: "DeleteMany Bob", Email: "delete-many-bob@example.com"}
	require.NoError(t, th.SaveMany([]*User{alice, bob}))

	require.NoError(t, th.DeleteMany([]*User{alice, bob}))

	_, err := th.ByID(alice.ID)
	assert.ErrorIs(t, err, common.ErrNotFound)
	_, err = th.ByID(bob.ID)
	assert.ErrorIs(t, err, common.ErrNotFound)
}

func TestThing_DeleteManyRollsBackWhenItemMissing(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	alice := &User{Name: "DeleteMany Rollback", Email: "delete-many-rollback@example.com"}
	require.NoError(t, th.Save(alice))

	missing := &User{BaseModel: thing.BaseModel{ID: 999999}}
	err := th.DeleteMany([]*User{alice, missing})
	assert.ErrorIs(t, err, common.ErrNotFound)

	// Check the rolled-back row in SQLite even if the pre-delete model is cached.
	require.NoError(t, th.ClearCacheByID(context.Background(), alice.ID))
	found, err := th.ByID(alice.ID)
	require.NoError(t, err)
	assert.Equal(t, alice.ID, found.ID)
}

func TestThing_DeleteManyRejectsNilAndRollsBack(t *testing.T) {
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	alice := &User{Name: "DeleteMany Nil Rollback", Email: "delete-many-nil-rollback@example.com"}
	require.NoError(t, th.Save(alice))

	err := th.DeleteMany([]*User{alice, nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "item 1")

	// Check the rolled-back row in SQLite even if the pre-delete model is cached.
	require.NoError(t, th.ClearCacheByID(context.Background(), alice.ID))
	found, err := th.ByID(alice.ID)
	require.NoError(t, err)
	assert.Equal(t, alice.ID, found.ID)
}

func TestThing_Query(t *testing.T) {
	// Set up test DB and cache
	th, _, _, cleanup := setupCacheTest[*User](t)
	defer cleanup()

	// Create multiple users
	users := []*User{
		{Name: "Alice", Email: "alice@example.com"},
		{Name: "Bob", Email: "bob@example.com"},
		{Name: "Charlie", Email: "charlie@example.com"},
	}

	for _, u := range users {
		err := th.Save(u)
		require.NoError(t, err)
		require.NotZero(t, u.ID)
	}

	// Query for all users (original API)
	params := thing.QueryParams{
		Where: "",
	}
	allUsersResult := th.Query(params)
	allUsersFetched, fetchErr := allUsersResult.Fetch(0, 100)
	require.NoError(t, fetchErr)
	assert.GreaterOrEqual(t, len(allUsersFetched), 3, "Should find at least the 3 users we created")

	// Query with a filter (original API)
	filterParams := thing.QueryParams{
		Where: "name = ?",
		Args:  []interface{}{"Bob"},
	}
	bobUsersResult := th.Query(filterParams)
	bobUsersFetched, fetchErrBob := bobUsersResult.Fetch(0, 10)
	require.NoError(t, fetchErrBob)
	assert.Equal(t, 1, len(bobUsersFetched), "Should find only Bob")
	assert.Equal(t, "Bob", bobUsersFetched[0].Name)

	// --- New: Chainable API ---
	// All users (no filter)
	allUsersChained, err := th.Where("").Fetch(0, 100)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(allUsersChained), 3, "Chained: Should find at least the 3 users we created")

	// Filtered by name
	bobUsersChained, err := th.Where("name = ?", "Bob").Fetch(0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, len(bobUsersChained), "Chained: Should find only Bob")
	assert.Equal(t, "Bob", bobUsersChained[0].Name)

	// Chained Where + Order
	orderedUsers, err := th.Where("").Order("id DESC").Fetch(0, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, len(orderedUsers))
	assert.True(t, orderedUsers[0].ID > orderedUsers[1].ID)

	// Chained Where + Order (filtered)
	bobOrdered, err := th.Where("name = ?", "Bob").Order("id DESC").Fetch(0, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, len(bobOrdered))
	assert.Equal(t, "Bob", bobOrdered[0].Name)
}

func TestSaveAfterBeforeSavePanicStillWarmsCache(t *testing.T) {
	db, cleanup := setupSaveManyBatchDB(t, false)
	defer cleanup()
	users, err := thing.Use[*User]()
	require.NoError(t, err)
	user := &User{Name: "original"}
	require.NoError(t, users.Save(user))

	fail := func(context.Context, thing.EventType, any, any) error { panic("before save") }
	require.PanicsWithValue(t, "before save", func() {
		thing.RegisterListener(thing.EventTypeBeforeSave, fail)
		defer thing.UnregisterListener(thing.EventTypeBeforeSave, fail)
		_ = users.Save(user)
	})

	user.Name = "updated"
	require.NoError(t, users.Save(user))
	db.resetAll()
	got, err := users.ByID(user.ID)
	require.NoError(t, err)
	require.Equal(t, "updated", got.Name)
	selects, gets, _ := db.counts()
	require.Zero(t, selects+gets, "a recovered hook panic must not disable model cache writes")
}
