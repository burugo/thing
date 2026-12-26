package thing

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/burugo/thing/common"
	log "github.com/burugo/thing/internal/logging"
	"github.com/burugo/thing/internal/schema"
)

// ByIDBatchSize limits the number of IDs in each database read.
const ByIDBatchSize = 100

func deduplicateInt64s(ids []int64) []int64 {
	if len(ids) <= 1 {
		return ids
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// fetchModelsByIDsInternal is the core logic for fetching models by their primary keys,
// handling cache checks, database queries for misses, and caching results.
// It requires the concrete modelType to instantiate objects and slices correctly.
func fetchModelsByIDsInternal(ctx context.Context, cache CacheClient, db DBAdapter, modelInfo *schema.ModelInfo, modelType reflect.Type, ids []int64) (map[int64]reflect.Value, error) {
	resultMap := make(map[int64]reflect.Value)
	if len(ids) == 0 {
		return resultMap, nil
	}

	// Ensure modelType is a pointer type (e.g., *User)
	if modelType.Kind() != reflect.Pointer {
		return nil, fmt.Errorf("fetchModelsByIDsInternal: modelType must be a pointer to struct, got %s", modelType.Kind())
	}

	missingIDs := []int64{} // Initialize explicitly

	// 1. Try fetching from cache
	if cache != nil {
		keys := make([]string, len(ids))
		dests := make([]interface{}, len(ids))
		for i, id := range ids {
			keys[i] = generateCacheKey(modelInfo.TableName, id)
			instanceVal := reflect.New(modelType.Elem()).Elem()
			dests[i] = instanceVal.Addr().Interface()
		}
		errs := cache.MGetModel(ctx, keys, dests)
		if len(errs) != len(ids) {
			return nil, fmt.Errorf("cache MGetModel returned %d errors for %d ids", len(errs), len(ids))
		}
		for i, err := range errs {
			//nolint:gosec // len(errs) == len(ids) is checked above.
			id := ids[i]
			switch {
			case err == nil:
				ptr := dests[i]
				setNewRecordFlagIfBaseModel(ptr, false)
				resultMap[id] = reflect.ValueOf(ptr)
			case errors.Is(err, common.ErrCacheNoneResult):
				// NoneResult marker — handled, skip
			case errors.Is(err, common.ErrNotFound):
				missingIDs = append(missingIDs, id)
			default:
				log.Warnf("Cache error during batch fetch for key %s: %v", keys[i], err)
				missingIDs = append(missingIDs, id)
			}
		}
	} else {
		missingIDs = ids // No cache, all IDs are missing
	}

	// 2. If all found in cache (or marked as NoneResult), return early
	if len(missingIDs) == 0 {
		return resultMap, nil
	}

	// 3. Fetch missing models from database (in batches if needed)
	type readSnapshot struct {
		stripeEpoch    uint64
		stripeActive   int64
		tableInvEpoch  uint64
		tableInvActive int64
	}
	missingIDs = deduplicateInt64s(missingIDs)
	quotedPK := quoteIdentifier(db.DialectName(), modelInfo.PkName)
	for i := 0; i < len(missingIDs); i += ByIDBatchSize {
		end := i + ByIDBatchSize
		if end > len(missingIDs) {
			end = len(missingIDs)
		}

		batchIDs := missingIDs[i:end]
		if len(batchIDs) == 0 {
			continue
		}

		// Snapshot coherency epochs BEFORE executing the DB read.
		var batchSnapshots map[int64]readSnapshot
		if cache != nil {
			batchSnapshots = make(map[int64]readSnapshot, len(batchIDs))
			for _, id := range batchIDs {
				se, sa, te, ta := globalModelCacheGuard.snapshotRead(modelInfo.TableName, generateCacheKey(modelInfo.TableName, id))
				batchSnapshots[id] = readSnapshot{stripeEpoch: se, stripeActive: sa, tableInvEpoch: te, tableInvActive: ta}
			}
		}

		// Keep track of IDs actually found in this batch DB query
		fetchedIDsInBatch := make(map[int64]bool)

		// Create placeholders for SQL IN clause
		placeholders := strings.Repeat("?,", len(batchIDs))
		placeholders = placeholders[:len(placeholders)-1] // Remove trailing comma

		// Convert IDs to interface{} for query args
		args := make([]interface{}, len(batchIDs))
		for j, id := range batchIDs {
			args[j] = id
		}

		// Build and execute query
		query := fmt.Sprintf("%s WHERE %s IN (%s)",
			db.Builder().BuildSelectSQL(modelInfo.TableName, modelInfo.Columns), // Use db.Builder()
			quotedPK,
			placeholders)

		// Create a slice of the concrete type (not pointer) for scanning
		sliceType := reflect.SliceOf(modelType.Elem()) // []User
		sliceVal := reflect.New(sliceType).Elem()

		err := db.Select(ctx, sliceVal.Addr().Interface(), query, args...)
		if err != nil {
			log.Errorf("fetching batch [%d:%d] (%d ids) for %s failed: %v", i, end, len(batchIDs), modelInfo.TableName, err)
			return nil, fmt.Errorf("fetch %s batch [%d:%d] (%d ids) failed: %w", modelInfo.TableName, i, end, len(batchIDs), err)
		}
		if testHookBeforeBackfillCache != nil {
			testHookBeforeBackfillCache(ctx, modelInfo.TableName)
		}

		// Add fetched models to result map and cache them
		for j := 0; j < sliceVal.Len(); j++ {
			modelVal := sliceVal.Index(j)           // User
			modelPtr := modelVal.Addr().Interface() // *User
			model, ok := modelPtr.(Model)
			if !ok {
				log.Warnf("Fetched model of type %s does not implement Model interface, cannot get ID", modelInfo.TableName)
				continue
			}

			id := model.GetID()
			if id == 0 {
				log.Warnf("Fetched model %s has zero ID", modelInfo.TableName)
				continue
			}

			setNewRecordFlagIfBaseModel(modelPtr, false)
			resultMap[id] = reflect.ValueOf(modelPtr) // Store the pointer

			// Cache the model only if no concurrent write or invalidation overlapped our read.
			if cache != nil {
				cacheKey := generateCacheKey(modelInfo.TableName, id)
				snap := batchSnapshots[id]
				globalModelCacheGuard.tryBackfill(modelInfo.TableName, cacheKey, snap.stripeEpoch, snap.stripeActive, snap.tableInvEpoch, snap.tableInvActive, func() {
					if errCache := cache.SetModel(ctx, cacheKey, modelPtr, modelInfo.Fields, getGlobalCacheTTL()); errCache != nil {
						log.Warnf("Failed to cache model %s:%d after batch fetch: %v", modelInfo.TableName, id, errCache)
					}
				})
			}
			// Mark this ID as successfully fetched from DB in this batch
			fetchedIDsInBatch[id] = true
		}

		// --- Cache NoneResult for IDs not found in this batch ---
		if cache != nil {
			for _, batchID := range batchIDs {
				if !fetchedIDsInBatch[batchID] {
					cacheKey := generateCacheKey(modelInfo.TableName, batchID)
					snap := batchSnapshots[batchID]
					globalModelCacheGuard.tryBackfill(modelInfo.TableName, cacheKey, snap.stripeEpoch, snap.stripeActive, snap.tableInvEpoch, snap.tableInvActive, func() {
						log.Debugf("database did not return %s; caching NoneResult", cacheKey)
						if errCacheSet := cache.Set(ctx, cacheKey, common.NoneResult, getGlobalCacheTTL()); errCacheSet != nil {
							log.Warnf("Failed to set NoneResult in cache for key %s: %v", cacheKey, errCacheSet)
						}
					})
				}
			}
		}
		// --- End Cache NoneResult ---
	}
	return resultMap, nil
}

// byIDsFromExecutor fetches models by primary key directly from the given
// transaction executor in deduplicated batches without touching shared cache
// or the global DB connection.
func (t *Thing[T]) byIDsFromExecutor(ctx context.Context, executor sqlExecutor, ids []int64) (map[int64]T, error) {
	results := make(map[int64]T, len(ids))
	if len(ids) == 0 {
		return results, nil
	}
	if executor == nil {
		return nil, errors.New("byIDsFromExecutor: executor is nil")
	}
	for _, id := range ids {
		if id <= 0 {
			return nil, errors.New("invalid ID provided (must be > 0)")
		}
	}

	uniqueIDs := deduplicateInt64s(ids)
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	if modelType.Kind() != reflect.Pointer {
		return nil, fmt.Errorf("byIDsFromExecutor: modelType must be a pointer to struct, got %s", modelType.Kind())
	}
	elemType := modelType.Elem()
	sliceType := reflect.SliceOf(elemType)
	baseSelect := t.db.Builder().BuildSelectSQL(t.info.TableName, t.info.Columns)
	quotedPK := quoteIdentifier(t.db.DialectName(), t.info.PkName)

	for i := 0; i < len(uniqueIDs); i += ByIDBatchSize {
		end := i + ByIDBatchSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		batchIDs := uniqueIDs[i:end]
		placeholders := strings.Repeat("?,", len(batchIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]interface{}, len(batchIDs))
		for j, id := range batchIDs {
			args[j] = id
		}

		query := fmt.Sprintf("%s WHERE %s IN (%s)", baseSelect, quotedPK, placeholders)
		sliceVal := reflect.New(sliceType).Elem()
		if err := executor.Select(ctx, sliceVal.Addr().Interface(), query, args...); err != nil {
			log.Errorf("tx fetching batch [%d:%d] (%d ids) for %s failed: %v", i, end, len(batchIDs), t.info.TableName, err)
			return nil, fmt.Errorf("tx fetch %s batch [%d:%d] (%d ids) failed: %w", t.info.TableName, i, end, len(batchIDs), err)
		}

		for j := 0; j < sliceVal.Len(); j++ {
			modelPtr := sliceVal.Index(j).Addr().Interface()
			model, ok := modelPtr.(T)
			if !ok {
				continue
			}
			id := model.GetID()
			if id == 0 {
				continue
			}
			setNewRecordFlagIfBaseModel(modelPtr, false)
			if t.inTransaction() {
				t.txSession.recordSnapshot(t.info, modelPtr)
			}
			results[id] = model
		}
	}
	return results, nil
}

// ByIDs retrieves multiple records by their primary keys and optionally preloads relations.
func (t *Thing[T]) ByIDs(ids []int64, preloads ...string) (map[int64]T, error) {
	if t.inTransaction() {
		return t.byIDsFromExecutor(t.ctx, t.txExecutor(), ids)
	}
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	resultsMapReflect, err := fetchModelsByIDsInternal(t.ctx, t.cache, t.db, t.info, modelType, ids)
	if err != nil {
		return nil, fmt.Errorf("ByIDs failed during internal fetch: %w", err)
	}

	// Convert map[int64]reflect.Value (containing T) to map[int64]T
	resultsMapTyped := make(map[int64]T, len(resultsMapReflect))
	var preloadModels []T
	if len(preloads) > 0 {
		preloadModels = make([]T, 0, len(resultsMapReflect))
	}
	for id, modelVal := range resultsMapReflect {
		if typedModel, ok := modelVal.Interface().(T); ok {
			resultsMapTyped[id] = typedModel
			if len(preloads) > 0 {
				preloadModels = append(preloadModels, typedModel)
			}
		} else {
			log.Warnf("ByIDs: Could not assert type for ID %d", id)
			log.Debugf("modelVal.Interface() type: %T, reflect.TypeOf((*T)(nil)).Elem(): %v", modelVal.Interface(), reflect.TypeOf((*T)(nil)).Elem())
		}
	}

	// Apply preloads if requested
	if len(preloadModels) > 0 {
		for _, preloadName := range preloads {
			if preloadErr := t.preloadRelations(t.ctx, preloadModels, preloadName); preloadErr != nil {
				return nil, fmt.Errorf("ByIDs preload %s failed: %w", preloadName, preloadErr)
			}
		}
	}

	return resultsMapTyped, nil
}
