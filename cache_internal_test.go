package thing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/burugo/thing/common"
)

func TestCacheCandidateColumnsUsesChangedColumnsForUpdates(t *testing.T) {
	fieldValues := map[string]interface{}{
		"name":  "Alice",
		"email": "alice@example.com",
	}
	changedColumns := map[string]bool{"email": true}

	got := cacheCandidateColumns(fieldValues, changedColumns, false, false, false)

	if len(got) != 1 || !got["email"] {
		t.Fatalf("expected only changed columns for update, got %#v", got)
	}
}

func TestCacheCandidateColumnsUsesAllModelColumnsForCreateAndDelete(t *testing.T) {
	fieldValues := map[string]interface{}{
		"name":  "Alice",
		"email": "alice@example.com",
	}
	changedColumns := map[string]bool{"email": true}

	createColumns := cacheCandidateColumns(fieldValues, changedColumns, true, false, false)
	deleteColumns := cacheCandidateColumns(fieldValues, changedColumns, false, true, false)

	for name, got := range map[string]map[string]bool{
		"create": createColumns,
		"delete": deleteColumns,
	} {
		if len(got) != len(fieldValues) || !got["name"] || !got["email"] {
			t.Fatalf("expected all model columns for %s, got %#v", name, got)
		}
	}
}

func TestCacheCandidateColumnsUsesAllModelColumnsWhenForced(t *testing.T) {
	fieldValues := map[string]interface{}{
		"name":  "Alice",
		"email": "alice@example.com",
	}
	changedColumns := map[string]bool{"email": true}

	got := cacheCandidateColumns(fieldValues, changedColumns, false, false, true)

	if len(got) != len(fieldValues) || !got["name"] || !got["email"] {
		t.Fatalf("expected all model columns when forced, got %#v", got)
	}
}

func TestLocalCacheGetQueryIDsNoneResult(t *testing.T) {
	cache := &localCache{}
	ctx := context.Background()
	key := "list:users:none"

	// The preload path negatively caches an empty related-ID set by writing
	// the NoneResult marker via Set (see relationships.go). GetQueryIDs must
	// report it as ErrQueryCacheNoneResult — matching the Redis driver and
	// MockCache — so callers treat it as a definitive empty result instead of
	// an error that forces a DB round-trip.
	if err := cache.Set(ctx, key, common.NoneResult, time.Minute); err != nil {
		t.Fatalf("Set NoneResult failed: %v", err)
	}
	ids, err := cache.GetQueryIDs(ctx, key)
	if !errors.Is(err, common.ErrQueryCacheNoneResult) {
		t.Fatalf("expected ErrQueryCacheNoneResult, got ids=%v err=%v", ids, err)
	}

	// A non-marker string is still a genuine type error.
	if err := cache.Set(ctx, key, "garbage", time.Minute); err != nil {
		t.Fatalf("Set garbage failed: %v", err)
	}
	if _, err := cache.GetQueryIDs(ctx, key); err == nil || errors.Is(err, common.ErrQueryCacheNoneResult) {
		t.Fatalf("expected type error for non-marker string, got %v", err)
	}
}

func TestLocalCacheMGetModelRejectsMismatchedInputs(t *testing.T) {
	cache := &localCache{}
	errs := cache.MGetModel(context.Background(), []string{"one", "two"}, []interface{}{&struct{ Name string }{}})
	if len(errs) != 2 {
		t.Fatalf("expected one error per key, got %d", len(errs))
	}
	for i, err := range errs {
		if err == nil {
			t.Fatalf("expected mismatch error at index %d", i)
		}
	}
}
