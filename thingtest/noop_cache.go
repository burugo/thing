// Package thingtest provides official cache test doubles for Thing users.
package thingtest

import (
	"context"
	"fmt"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
)

type noOpCache struct{}

// NewNoOpCache returns a CacheClient that never stores data. Reads always miss,
// writes are accepted as no-ops, and locks are always acquired.
func NewNoOpCache() thing.CacheClient {
	return noOpCache{}
}

func (noOpCache) Get(ctx context.Context, key string) (string, error) { return "", common.ErrNotFound }

func (noOpCache) Set(ctx context.Context, key string, value string, expiration time.Duration) error {
	return nil
}
func (noOpCache) Delete(ctx context.Context, key string) error { return nil }

func (noOpCache) GetModel(ctx context.Context, key string, dest interface{}) error {
	return common.ErrNotFound
}

func (noOpCache) SetModel(ctx context.Context, key string, model interface{}, fieldsToCache []string, expiration time.Duration) error {
	return nil
}
func (noOpCache) DeleteModel(ctx context.Context, key string) error { return nil }

func (noOpCache) GetQueryIDs(ctx context.Context, queryKey string) ([]int64, error) {
	return nil, common.ErrNotFound
}

func (noOpCache) SetQueryIDs(ctx context.Context, queryKey string, ids []int64, expiration time.Duration) error {
	return nil
}
func (noOpCache) DeleteQueryIDs(ctx context.Context, queryKey string) error { return nil }

func (noOpCache) AcquireLock(ctx context.Context, lockKey string, expiration time.Duration) (bool, error) {
	return true, nil
}
func (noOpCache) ReleaseLock(ctx context.Context, lockKey string) error { return nil }

func (noOpCache) Incr(ctx context.Context, key string) (int64, error) { return 0, nil }
func (noOpCache) Expire(ctx context.Context, key string, expiration time.Duration) error {
	return nil
}

func (noOpCache) GetCacheStats(ctx context.Context) thing.CacheStats {
	return thing.CacheStats{Counters: map[string]int{}}
}

func (noOpCache) MGetModel(ctx context.Context, keys []string, dests []interface{}) []error {
	errs := make([]error, len(keys))
	if len(keys) != len(dests) {
		err := fmt.Errorf("mget model: keys and dests length mismatch: %d keys, %d dests", len(keys), len(dests))
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	for i := range keys {
		errs[i] = common.ErrNotFound
	}
	return errs
}

var _ thing.CacheClient = noOpCache{}
