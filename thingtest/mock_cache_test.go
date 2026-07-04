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

func TestMockCacheStoresValuesAndReportsCounters(t *testing.T) {
	cache := thingtest.NewMockCache()
	var _ thing.CacheClient = cache

	ctx := context.Background()
	require.NoError(t, cache.Set(ctx, "raw", "value", time.Minute))
	got, err := cache.Get(ctx, "raw")
	require.NoError(t, err)
	assert.Equal(t, "value", got)

	require.NoError(t, cache.SetQueryIDs(ctx, "query", []int64{3, 5}, time.Minute))
	ids, err := cache.GetQueryIDs(ctx, "query")
	require.NoError(t, err)
	assert.Equal(t, []int64{3, 5}, ids)

	require.NoError(t, cache.SetModel(ctx, "model", &struct{ Name string }{Name: "cached"}, []string{"Name"}, time.Minute))
	var model struct{ Name string }
	require.NoError(t, cache.GetModel(ctx, "model", &model))
	assert.Equal(t, "cached", model.Name)

	stats := cache.CounterSnapshot()
	assert.Equal(t, 1, stats["Set"])
	assert.Equal(t, 1, stats["Get"])
	assert.Equal(t, 1, stats["SetQueryIDs"])
	assert.Equal(t, 1, stats["GetQueryIDs"])
	assert.Equal(t, 1, stats["SetModel"])
	assert.Equal(t, 1, stats["GetModel"])

	cache.Reset()
	_, err = cache.Get(ctx, "raw")
	assert.True(t, errors.Is(err, common.ErrNotFound))
}

func TestMockCacheMGetModelRejectsMismatchedInputs(t *testing.T) {
	cache := thingtest.NewMockCache()
	errs := cache.MGetModel(context.Background(), []string{"one", "two"}, []interface{}{&struct{ Name string }{}})
	require.Len(t, errs, 2)
	for _, err := range errs {
		require.Error(t, err)
	}
}
