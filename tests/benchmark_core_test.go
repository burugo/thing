package thing_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/burugo/thing"
	"github.com/burugo/thing/internal/cache"
)

func seedCoreBenchUsers(b *testing.B, th *thing.Thing[*User], n int) []int64 {
	b.Helper()
	users := makeNewUsers("core", n)
	if err := th.SaveMany(users); err != nil {
		b.Fatal(err)
	}
	ids := make([]int64, n)
	for i, u := range users {
		ids[i] = u.ID
	}
	return ids
}

func BenchmarkCore_ByIDHot(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	ids := seedCoreBenchUsers(b, users, 64)
	for _, id := range ids {
		if _, err := users.ByID(id); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := users.ByID(ids[i%len(ids)]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCore_ByIDsCold(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	ids := seedCoreBenchUsers(b, users, 100)
	ctx := context.Background()

	prefixDeleter, ok := thing.DefaultLocalCache.(interface {
		DeleteByPrefix(context.Context, string) error
	})
	if !ok {
		b.Fatal("DefaultLocalCache does not implement DeleteByPrefix")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = prefixDeleter.DeleteByPrefix(ctx, "users:")
		b.StartTimer()
		if _, err := users.ByIDs(ids); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCore_ByIDsMixed(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	ids := seedCoreBenchUsers(b, users, 100)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := 0; j < len(ids); j += 2 {
			_ = thing.DefaultLocalCache.DeleteModel(ctx, fmt.Sprintf("users:%d", ids[j]))
		}
		b.StartTimer()
		if _, err := users.ByIDs(ids); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCore_FetchHot(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	seedCoreBenchUsers(b, users, 100)
	params := thing.QueryParams{Order: "id ASC"}
	if _, err := users.Query(params).Fetch(0, 20); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := users.Query(params).Fetch(0, 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCore_FetchCursor(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	ids := seedCoreBenchUsers(b, users, 100)
	for _, id := range ids {
		if _, err := users.ByID(id); err != nil {
			b.Fatal(err)
		}
	}
	cache.GlobalQueryAdmission.Reset()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Distinct cursor predicates stay uncached once admitted as high-cardinality.
		cursor := int64(i + 50)
		params := thing.QueryParams{
			Where: "id < ?",
			Args:  []interface{}{cursor},
			Order: "id ASC",
		}
		if _, err := users.Query(params).Fetch(0, 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCore_SaveSingle(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("create", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			u := &User{Name: fmt.Sprintf("c-%d", i), Email: fmt.Sprintf("c%d@bench.dev", i)}
			if err := users.Save(u); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("update", func(b *testing.B) {
		u := &User{Name: "orig", Email: "orig@bench.dev"}
		if err := users.Save(u); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			u.Name = fmt.Sprintf("u-%d", i)
			if err := users.Save(u); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func runSaveManyCoreBench(b *testing.B, sizes []int) {
	b.Helper()
	for _, n := range sizes {
		b.Run(fmt.Sprintf("standalone_n=%d", n), func(b *testing.B) {
			db, cleanup := setupSaveManyBatchDB(b, false)
			defer cleanup()
			users, err := thing.New[*User](db, thing.DefaultLocalCache)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := users.SaveMany(makeNewUsers("sm", n)); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("in_tx_n=%d", n), func(b *testing.B) {
			_, cleanup := setupSaveManyBatchDB(b, false)
			defer cleanup()
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
					txUsers, err := thing.UseTx[*User](tx)
					if err != nil {
						return err
					}
					return txUsers.SaveMany(makeNewUsers("smtx", n))
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCore_SaveManySmall(b *testing.B) {
	runSaveManyCoreBench(b, []int{2, 8})
}

func BenchmarkCore_SaveManyLarge(b *testing.B) {
	runSaveManyCoreBench(b, []int{100, 1000})
}

func BenchmarkCore_TxReadModifyWrite(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	u := &User{Name: "rmw", Email: "rmw@bench.dev"}
	if err := users.Save(u); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	b.Run("single_row", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txUsers, err := thing.UseTx[*User](tx)
				if err != nil {
					return err
				}
				cur, err := txUsers.ByID(u.ID)
				if err != nil {
					return err
				}
				cur.Name = fmt.Sprintf("rmw-%d", i)
				return txUsers.Save(cur)
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	for _, appendN := range []int{2, 8} {
		b.Run(fmt.Sprintf("byid_append_%d_save", appendN), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
					txUsers, err := thing.UseTx[*User](tx)
					if err != nil {
						return err
					}
					cur, err := txUsers.ByID(u.ID)
					if err != nil {
						return err
					}
					if err := txUsers.SaveMany(makeNewUsers("ev", appendN)); err != nil {
						return err
					}
					cur.Name = fmt.Sprintf("rmw-%d-%d", appendN, i)
					return txUsers.Save(cur)
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCore_TxCrossBatchRead(b *testing.B) {
	db, cleanup := setupSaveManyBatchDB(b, false)
	defer cleanup()

	users, err := thing.New[*User](db, thing.DefaultLocalCache)
	if err != nil {
		b.Fatal(err)
	}
	ids := seedCoreBenchUsers(b, users, 250)
	ctx := context.Background()

	b.Run("byids_250", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txUsers, err := thing.UseTx[*User](tx)
				if err != nil {
					return err
				}
				_, err = txUsers.ByIDs(ids)
				return err
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("fetch_250", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			err := thing.Transaction(ctx, func(tx *thing.TxSession) error {
				txUsers, err := thing.UseTx[*User](tx)
				if err != nil {
					return err
				}
				_, err = txUsers.Order("id ASC").Fetch(0, 250)
				return err
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
