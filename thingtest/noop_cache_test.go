package thingtest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	"github.com/burugo/thing/thingtest"
)

func TestNoOpCacheAlwaysMissesAndAcceptsWrites(t *testing.T) {
	cache := thingtest.NewNoOpCache()
	var _ thing.CacheClient = cache

	ctx := context.Background()
	err := cache.Set(ctx, "key", "value", time.Minute)
	require.NoError(t, err)
	_, err = cache.Get(ctx, "key")
	assert.True(t, errors.Is(err, common.ErrNotFound))

	err = cache.SetModel(ctx, "model", &struct{ ID int }{ID: 1}, []string{"ID"}, time.Minute)
	require.NoError(t, err)
	err = cache.GetModel(ctx, "model", &struct{ ID int }{})
	assert.True(t, errors.Is(err, common.ErrNotFound))

	err = cache.SetQueryIDs(ctx, "query", []int64{1, 2}, time.Minute)
	require.NoError(t, err)
	_, err = cache.GetQueryIDs(ctx, "query")
	assert.True(t, errors.Is(err, common.ErrNotFound))

	locked, err := cache.AcquireLock(ctx, "lock", time.Minute)
	require.NoError(t, err)
	assert.True(t, locked)
	require.NoError(t, cache.ReleaseLock(ctx, "lock"))
}

func TestNoOpCacheMGetModelRejectsMismatchedInputs(t *testing.T) {
	cache := thingtest.NewNoOpCache()
	errs := cache.MGetModel(context.Background(), []string{"one", "two"}, []interface{}{&struct{ ID int }{}})
	require.Len(t, errs, 2)
	for _, err := range errs {
		require.Error(t, err)
	}
}
