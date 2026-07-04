package redis

import (
	"context"
	"testing"
)

func TestMGetModelRejectsMismatchedInputs(t *testing.T) {
	cache := &client{}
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
