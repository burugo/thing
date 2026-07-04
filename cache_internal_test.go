package thing

import (
	"context"
	"testing"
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
