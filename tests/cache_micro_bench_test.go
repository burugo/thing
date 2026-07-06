package thing_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/internal/types"
)

// These micro-benchmarks target the in-process localCache paths and the
// CacheIndex registration path directly, which the higher-level ORM benchmarks
// bypass because they inject a mock CacheClient.

// BenchmarkLocalCache_QueryIDs exercises SetQueryIDs+GetQueryIDs on the default
// in-memory cache — the list-cache hot path for every query fetch/count.
func BenchmarkLocalCache_QueryIDs(b *testing.B) {
	ctx := context.Background()
	lc := thing.DefaultLocalCache
	key := "list:v0:bench_users:deadbeef"
	ids := make([]int64, 50)
	for i := range ids {
		ids[i] = int64(i + 1)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := lc.SetQueryIDs(ctx, key, ids, time.Minute); err != nil {
			b.Fatal(err)
		}
		got, err := lc.GetQueryIDs(ctx, key)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(ids) {
			b.Fatalf("expected %d ids, got %d", len(ids), len(got))
		}
	}
}

// BenchmarkLocalCache_Model exercises SetModel+GetModel on the default in-memory
// cache — the per-model hot path for ByID/ByIDs cache hits. User embeds
// BaseModel, so the cached fields include promoted fields (ID/CreatedAt/...).
func BenchmarkLocalCache_Model(b *testing.B) {
	ctx := context.Background()
	lc := thing.DefaultLocalCache
	key := "bench:model:user:1"
	fields := []string{"ID", "CreatedAt", "UpdatedAt", "Deleted", "Name", "Email"}
	u := &User{Name: "bench", Email: "bench@test.dev"}
	u.ID = 1
	u.CreatedAt = time.Unix(1700000000, 0)
	u.UpdatedAt = time.Unix(1700000001, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := lc.SetModel(ctx, key, u, fields, time.Minute); err != nil {
			b.Fatal(err)
		}
		var dst User
		if err := lc.GetModel(ctx, key, &dst); err != nil {
			b.Fatal(err)
		}
		if dst.Name != "bench" {
			b.Fatalf("unexpected name %q", dst.Name)
		}
	}
}

// BenchmarkCacheIndex_RegisterRepeat measures re-registering an already-known
// query key — the steady-state case when a hot query re-caches its result.
func BenchmarkCacheIndex_RegisterRepeat(b *testing.B) {
	idx := cache.NewCacheIndex()
	params := types.QueryParams{
		Where: "name = ? AND deleted = ?",
		Args:  []interface{}{"Alice", false},
		Order: "created_at DESC",
	}
	key := "list:v0:users:cafef00d"
	idx.RegisterQuery("users", key, params) // prime it once

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx.RegisterQuery("users", key, params)
	}
}

// BenchmarkCacheIndex_RegisterFresh measures registering distinct keys (the
// cold path that must fully parse+index). Kept as a reference point so the
// repeat-path speedup can be read in context.
func BenchmarkCacheIndex_RegisterFresh(b *testing.B) {
	params := types.QueryParams{
		Where: "name = ? AND deleted = ?",
		Args:  []interface{}{"Alice", false},
		Order: "created_at DESC",
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := cache.NewCacheIndex()
		idx.RegisterQuery("users", fmt.Sprintf("list:v0:users:%d", i), params)
	}
}

// BenchmarkCacheIndex_Deregister measures DeregisterQuery on an index already
// populated with many tables/fields — the GC/expiry hot path. The pre-scan
// implementation walked every table's nested value/field maps per removal;
// the reverse-index implementation touches only the removed key's own slots.
func BenchmarkCacheIndex_Deregister(b *testing.B) {
	idx := cache.NewCacheIndex()
	// Populate the index with many distinct tables and keys so a full scan is
	// expensive relative to a targeted removal.
	for t := 0; t < 200; t++ {
		table := fmt.Sprintf("table_%d", t)
		for k := 0; k < 5; k++ {
			key := fmt.Sprintf("list:v0:%s:key%d", table, k)
			idx.RegisterQuery(table, key, types.QueryParams{
				Where: "name = ? AND age = ?",
				Args:  []interface{}{"Alice", k},
				Order: "created_at DESC",
			})
		}
	}

	params := types.QueryParams{
		Where: "email = ?",
		Args:  []interface{}{"churn@test.dev"},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := fmt.Sprintf("list:v0:churn:key%d", i)
		idx.RegisterQuery("churn", key, params)
		idx.DeregisterQuery(key)
	}
}
