---
name: thing-orm
description: Use when developing or reviewing Go data access with github.com/burugo/thing, designing models and migrations, or diagnosing SQL counts, cache misses, stale reads and transaction costs in Thing ORM projects.
---

# Thing ORM

## Start with the installed version

In the consuming Go module, run `go list -m -f '{{.Version}} {{.Dir}}' github.com/burugo/thing`. Respect local replacements and workspace modules. When working inside Thing, use the checked-out source. Read the relevant sections of `docs/usage-guide-CN.md` or `docs/usage-guide-EN.md` under that directory. For data access, start with cache utilization and transactions. If the module archive omits docs, use the matching Thing checkout. Check version-sensitive behavior against the actual source.

## Choose the access path

- **Develop.** Identify repeated entities across screens, stable list filters, ownership boundaries and which writes invalidate each list. Prefer the model and query caches together. For a page of tasks referencing a handful of users, page the tasks, collect distinct user IDs and hydrate from the model cache while preserving task order. Compare with the documented preload path. Account for missing associations and revoked access.
- **Decide on atomicity.** Prefer ordinary cached reads and single-model writes. Name the specific failure that requires a shared snapshot or all-or-nothing writes. Consider uniqueness or a conditional write for a single invariant. Keep multi-model transactions short and publish events after commit. For raw writes follow the manual’s cache invalidation rules and check hook behavior.
- **Review.** Trace one request from caller through the ORM to the executor. Look for per-row queries, redundant saves, high-cardinality query keys, repeated invalidations and transaction reads that bypass caches. Check `crud.go`, `query.go`, `transaction.go` and `cache.go` before predicting SQL counts. For example, v0.2.1 loops over IDs inside transactional `ByIDs` and over saves in transactional `SaveMany`. Compare a bounded transactional `IN` query when appropriate. Recheck on upgrades.
- **Diagnose performance.** Use the project's real database engine and runtime cache in an isolated fixture. Compare cold, repeated warm, and post-mutation reads with identical data. Measure SQL calls, latency and hit rates where observable. Validate cache behavior across lists after commit, rollback and changes to visibility. Distinguish measured results from estimates.

If the bottleneck belongs to Thing itself, record the version, minimal call path, dataset size, observed SQL and expected behavior so the maintainer can reproduce it. Keep changes scoped to the requested repository.
