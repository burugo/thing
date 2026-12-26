// Package cache implements the query cache index, query-match predicate
// evaluation, and cache key lock management used internally by the thing ORM.
package cache

import (
	"fmt"
	"strings"
	"sync"

	log "github.com/burugo/thing/internal/logging"

	"github.com/burugo/thing/internal/types"
)

const uncertainDependencyField = "*"

// Global instance of the cache index.
// This should be initialized once, potentially during application startup.
var GlobalCacheIndex = NewCacheIndex()

// QueryDependencies records which DB columns a cached query depends on.
type QueryDependencies struct {
	WhereFields       map[string]bool
	OrderFields       map[string]bool
	HasUncertainOrder bool
}

// CacheIndex tracks which query cache keys might be affected by changes to a specific table.
// It maintains a map from table names to a set of cache keys, and a map from cache keys
// back to their corresponding QueryParams.
// EXPORTED
type CacheIndex struct {
	// keyToParams maps a query cache key (string) back to the QueryParams used to generate it.
	// This is needed to evaluate if a changed model matches the query conditions.
	keyToParams map[string]types.QueryParams
	// keyToDependencies maps a query cache key to the fields it depends on.
	keyToDependencies map[string]QueryDependencies
	// keyToPredicate caches the parsed query predicate for each cache key,
	// avoiding re-parsing the WHERE clause on every CheckQueryMatch call.
	keyToPredicate map[string]*queryPredicate
	// tableToQueryKeys maps table -> all registered list/count query cache keys.
	tableToQueryKeys map[string]map[string]bool

	// dependencyIndex maps table -> DB column -> cache keys for all query dependencies.
	dependencyIndex map[string]map[string]map[string]bool

	// valueIndex maps table -> field -> value (as string) -> set of cache keys.
	// Only for exact match ("=", "IN") queries. Used for efficient invalidation location.
	// Example: valueIndex["users"]["user_id"]["42"] = {"list:users:hash1": true, ...}
	valueIndex map[string]map[string]map[string]map[string]bool

	// fieldIndex maps table -> field -> set of cache keys (for fallback, e.g. range queries)
	// Example: fieldIndex["users"]["age"] = {"list:users:hash2": true, ...}
	fieldIndex map[string]map[string]map[string]bool

	// fullTableListKeys records all list cache keys with empty where clause (i.e., full table cache)
	fullTableListKeys map[string]map[string]bool

	// fullTableCountKeys records all count/count_precise cache keys with empty where clause.
	fullTableCountKeys map[string]map[string]bool

	// keyLocations is a reverse index: for each registered cache key it records
	// exactly which index slots the key was inserted into, so DeregisterQuery can
	// remove it in O(entries-for-this-key) instead of scanning every table's
	// value/field maps.
	keyLocations map[string]*keyLocation

	unsupportedWhereWarnings map[string]bool

	mu sync.RWMutex // Protects access to all maps
}

// valueIndexEntry identifies one (field, value) slot in valueIndex[table].
type valueIndexEntry struct {
	field string
	value string
}

// keyLocation records every index slot a single cache key occupies, enabling
// O(1)-per-key deregistration instead of a full index scan.
type keyLocation struct {
	table          string
	template       string
	depFields      []string          // fields added to dependencyIndex[table]
	fieldIdxFields []string          // fields added to fieldIndex[table]
	valueEntries   []valueIndexEntry // (field,value) slots added to valueIndex[table]
	fullTableList  bool              // present in fullTableListKeys[table]
	fullTableCount bool              // present in fullTableCountKeys[table]
}

// NewCacheIndex creates and initializes a new CacheIndex.
func NewCacheIndex() *CacheIndex {
	return &CacheIndex{
		keyToParams:              make(map[string]types.QueryParams),
		keyToDependencies:        make(map[string]QueryDependencies),
		keyToPredicate:           make(map[string]*queryPredicate),
		tableToQueryKeys:         make(map[string]map[string]bool),
		dependencyIndex:          make(map[string]map[string]map[string]bool),
		valueIndex:               make(map[string]map[string]map[string]map[string]bool),
		fieldIndex:               make(map[string]map[string]map[string]bool),
		fullTableListKeys:        make(map[string]map[string]bool),
		fullTableCountKeys:       make(map[string]map[string]bool),
		keyLocations:             make(map[string]*keyLocation),
		unsupportedWhereWarnings: make(map[string]bool),
	}
}

// RegisterQuery registers a query cache key (and its associated QueryParams) as being
// associated with a specific table.
// This should be called when a query result (list or count) is cached.
// It is safe for concurrent use.
func (idx *CacheIndex) RegisterQuery(tableName, cacheKey string, params types.QueryParams) {
	if tableName == "" || cacheKey == "" {
		return // Ignore invalid input
	}

	// Fast path: the cache key is a hash of (prefix, version, table, params),
	// so an already-registered key carries identical params and index entries.
	// Re-registering would re-parse the WHERE clause and rebuild every index
	// under the write lock for no benefit. A read-lock existence check lets
	// hot queries that re-cache the same key skip all of that.
	idx.mu.RLock()
	_, alreadyRegistered := idx.keyToParams[cacheKey]
	idx.mu.RUnlock()
	if alreadyRegistered {
		return
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()

	// Another goroutine may have registered this key between the RUnlock above
	// and acquiring the write lock; re-check to keep the work idempotent.
	if _, ok := idx.keyToParams[cacheKey]; ok {
		return
	}

	// Track every slot this key occupies so DeregisterQuery can undo them
	// without scanning the whole index.
	tmpl, isRange := buildQueryTemplate(extractKeyPrefix(cacheKey), tableName, params)
	loc := &keyLocation{table: tableName, template: tmpl}

	// Register key -> params mapping
	idx.keyToParams[cacheKey] = params
	if _, ok := idx.tableToQueryKeys[tableName]; !ok {
		idx.tableToQueryKeys[tableName] = make(map[string]bool)
	}
	idx.tableToQueryKeys[tableName][cacheKey] = true

	// Parse and cache the query predicate for efficient CheckQueryMatch later.
	pred, predErr := parseQueryPredicate(params)
	if predErr != nil {
		idx.warnUnsupportedWhereLocked(tableName, params.Where, predErr)
	}
	idx.keyToPredicate[cacheKey] = pred

	// Parse the WHERE clause once and reuse the result for dependency,
	// value, and field indexing below.
	whereFields, uncertainWhere, exactFields := parseQueryForIndex(params)

	deps := buildQueryDependencies(whereFields, uncertainWhere, params.Order, strings.HasPrefix(cacheKey, "list:"))
	idx.keyToDependencies[cacheKey] = deps
	for field := range deps.WhereFields {
		if idx.addDependencyLocked(tableName, field, cacheKey) {
			loc.depFields = append(loc.depFields, field)
		}
	}
	for field := range deps.OrderFields {
		if idx.addDependencyLocked(tableName, field, cacheKey) {
			loc.depFields = append(loc.depFields, field)
		}
	}
	if deps.HasUncertainOrder {
		if idx.addDependencyLocked(tableName, uncertainDependencyField, cacheKey) {
			loc.depFields = append(loc.depFields, uncertainDependencyField)
		}
	}

	// --- 新增: 注册全表 list cache key ---
	if params.Where == "" && strings.HasPrefix(cacheKey, "list:") {
		if _, ok := idx.fullTableListKeys[tableName]; !ok {
			idx.fullTableListKeys[tableName] = make(map[string]bool)
		}
		idx.fullTableListKeys[tableName][cacheKey] = true
		loc.fullTableList = true
	}

	// --- 新增: 注册全表 count cache key ---
	if params.Where == "" && (strings.HasPrefix(cacheKey, "count:") || strings.HasPrefix(cacheKey, "count_precise:")) {
		if _, ok := idx.fullTableCountKeys[tableName]; !ok {
			idx.fullTableCountKeys[tableName] = make(map[string]bool)
		}
		idx.fullTableCountKeys[tableName][cacheKey] = true
		loc.fullTableCount = true
	}

	// --- 新增: 注册值级索引 ---
	for field, vals := range exactFields {
		if _, ok := idx.valueIndex[tableName]; !ok {
			idx.valueIndex[tableName] = make(map[string]map[string]map[string]bool)
		}
		if _, ok := idx.valueIndex[tableName][field]; !ok {
			idx.valueIndex[tableName][field] = make(map[string]map[string]bool)
		}
		for _, v := range vals {
			valStr := toIndexValueString(v)
			if _, ok := idx.valueIndex[tableName][field][valStr]; !ok {
				idx.valueIndex[tableName][field][valStr] = make(map[string]bool)
			}
			idx.valueIndex[tableName][field][valStr][cacheKey] = true
			loc.valueEntries = append(loc.valueEntries, valueIndexEntry{field: field, value: valStr})
		}
	}

	// --- 新增: 注册字段级索引 ---
	for _, field := range whereFields {
		if _, ok := idx.fieldIndex[tableName]; !ok {
			idx.fieldIndex[tableName] = make(map[string]map[string]bool)
		}
		if _, ok := idx.fieldIndex[tableName][field]; !ok {
			idx.fieldIndex[tableName][field] = make(map[string]bool)
		}
		idx.fieldIndex[tableName][field][cacheKey] = true
		loc.fieldIdxFields = append(loc.fieldIdxFields, field)
	}

	idx.keyLocations[cacheKey] = loc
	GlobalQueryAdmission.OnRegister(tmpl, isRange)
}

func (idx *CacheIndex) warnUnsupportedWhereLocked(tableName, where string, err error) {
	if strings.TrimSpace(where) == "" {
		return
	}
	warningKey := tableName + "\x00" + where
	if idx.unsupportedWhereWarnings[warningKey] {
		return
	}
	idx.unsupportedWhereWarnings[warningKey] = true
	log.Warnf("query cache for table %q cannot replay WHERE %q (%v); cache invalidation will fall back to table-level behavior. Recommended: use simple predicates and id IN (?); see usage-guide Improving Cache Utilization", tableName, where, err)
}

// addDependencyLocked inserts (tableName, field, cacheKey) into dependencyIndex.
// It returns true when the field was non-empty and therefore actually indexed,
// so the caller can record the slot for later deregistration.
func (idx *CacheIndex) addDependencyLocked(tableName, field, cacheKey string) bool {
	if field == "" {
		return false
	}
	if _, ok := idx.dependencyIndex[tableName]; !ok {
		idx.dependencyIndex[tableName] = make(map[string]map[string]bool)
	}
	if _, ok := idx.dependencyIndex[tableName][field]; !ok {
		idx.dependencyIndex[tableName][field] = make(map[string]bool)
	}
	idx.dependencyIndex[tableName][field][cacheKey] = true
	return true
}

func buildQueryDependencies(whereFields []string, uncertainWhere bool, order string, isListKey bool) QueryDependencies {
	deps := QueryDependencies{
		WhereFields: make(map[string]bool),
		OrderFields: make(map[string]bool),
	}
	for _, field := range whereFields {
		deps.WhereFields[field] = true
	}
	if uncertainWhere {
		deps.WhereFields[uncertainDependencyField] = true
	}
	if isListKey && order != "" {
		orderFields, uncertain := ParseOrderFields(order)
		for _, field := range orderFields {
			deps.OrderFields[field] = true
		}
		deps.HasUncertainOrder = uncertain
	}
	return deps
}

// parseQueryForIndex parses the WHERE clause of params a single time and returns
// the data needed to populate every index: the set of referenced fields, whether
// parsing was uncertain (fell back to the legacy heuristic), and the exact-match
// (=, IN) candidate values. This avoids parsing the same WHERE clause multiple
// times during RegisterQuery.
func parseQueryForIndex(params types.QueryParams) (whereFields []string, uncertainWhere bool, exactFields map[string][]interface{}) {
	predicate, err := parseQueryPredicate(params)
	if err == nil {
		return predicate.Fields(), false, predicate.ExactMatches()
	}
	return legacyExtractAllWhereFields(params), true, legacyparseExactMatchFields(params)
}

// toIndexValueString converts an index value to string for use as a map key
func toIndexValueString(v interface{}) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	case float64:
		return fmt.Sprintf("%g", x)
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprintf("%v", x)
	}
}

// legacyExtractAllWhereFields extracts all field names from the WHERE clause
// using a simple heuristic, used as a fallback when the predicate parser fails.
func legacyExtractAllWhereFields(params types.QueryParams) []string {
	var fields []string
	where := params.Where
	if where == "" {
		return fields
	}
	conditions := splitAndConditions(where)
	for _, cond := range conditions {
		cond = trimSpace(cond)
		if cond == "" {
			continue
		}
		parts := splitFields(cond)
		if len(parts) >= 1 {
			fields = append(fields, parts[0])
		}
	}
	return fields
}

// getQueryParamsForKey returns the QueryParams associated with a given cache key.
// It returns the QueryParams and true if the key was found, otherwise zero QueryParams and false.
// It is safe for concurrent use.
func (idx *CacheIndex) getQueryParamsForKey(cacheKey string) (types.QueryParams, bool) {
	if cacheKey == "" {
		return types.QueryParams{}, false
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	params, found := idx.keyToParams[cacheKey]
	return params, found
}

// getQueryDependenciesForKey returns the parsed dependency metadata for a cache key.
func (idx *CacheIndex) getQueryDependenciesForKey(cacheKey string) (QueryDependencies, bool) {
	if cacheKey == "" {
		return QueryDependencies{}, false
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	deps, found := idx.keyToDependencies[cacheKey]
	return deps, found
}

// getCachedPredicate returns the pre-parsed query predicate for a cache key, if available.
func (idx *CacheIndex) getCachedPredicate(cacheKey string) *queryPredicate {
	if cacheKey == "" {
		return nil
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	return idx.keyToPredicate[cacheKey]
}

// GetQueryKeysForTable returns all registered list/count query cache keys for a table.
func (idx *CacheIndex) GetQueryKeysForTable(tableName string) []string {
	if tableName == "" {
		return nil
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	keysForTable, ok := idx.tableToQueryKeys[tableName]
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(keysForTable))
	for key := range keysForTable {
		keys = append(keys, key)
	}
	return keys
}

// getKeysByChangedFields returns cache keys registered as dependent on any changed field.
func (idx *CacheIndex) getKeysByChangedFields(changedFields map[string]bool) []string {
	if len(changedFields) == 0 {
		return nil
	}

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	keySet := make(map[string]bool)
	for _, tableDeps := range idx.dependencyIndex {
		for field := range changedFields {
			for key := range tableDeps[field] {
				keySet[key] = true
			}
		}
		for key := range tableDeps[uncertainDependencyField] {
			keySet[key] = true
		}
	}

	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	return keys
}

// InvalidationContext holds all data needed for cache invalidation, gathered in a single lock acquisition.
type InvalidationContext struct {
	// CacheKeys is the deduplicated set of all cache keys that may need invalidation.
	CacheKeys []string
	// KeyToParams maps cache key to its QueryParams.
	KeyToParams map[string]types.QueryParams
	// KeyToDeps maps cache key to its QueryDependencies.
	KeyToDeps map[string]QueryDependencies
	// KeyToPredicate maps cache key to its pre-parsed predicate.
	KeyToPredicate map[string]*queryPredicate
}

// GetInvalidationContext gathers all invalidation-relevant data for a table in a single RLock,
// reducing lock acquisitions from 7+ to 1 per Save/Delete operation.
func (idx *CacheIndex) GetInvalidationContext(tableName string, fieldValues map[string]interface{}, candidateColumns map[string]bool) InvalidationContext {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	keySet := make(map[string]struct{})

	// 1. valueIndex: exact match fields
	if tbl, ok := idx.valueIndex[tableName]; ok {
		for col, val := range fieldValues {
			if !candidateColumns[col] {
				continue
			}
			valStr := toIndexValueString(val)
			if fld, ok := tbl[col]; ok {
				if valMap, ok := fld[valStr]; ok {
					for k := range valMap {
						keySet[k] = struct{}{}
					}
				}
			}
		}
	}

	// 2. fieldIndex: range/other queries
	if fieldMap, ok := idx.fieldIndex[tableName]; ok {
		for col := range candidateColumns {
			if keyMap, ok := fieldMap[col]; ok {
				for k := range keyMap {
					keySet[k] = struct{}{}
				}
			}
		}
	}

	// 3. Full table list keys
	if m, ok := idx.fullTableListKeys[tableName]; ok {
		for k := range m {
			keySet[k] = struct{}{}
		}
	}

	// 4. Full table count keys
	if m, ok := idx.fullTableCountKeys[tableName]; ok {
		for k := range m {
			keySet[k] = struct{}{}
		}
	}

	// 5. dependencyIndex: keys by changed fields
	if tableDeps, ok := idx.dependencyIndex[tableName]; ok {
		for field := range candidateColumns {
			for key := range tableDeps[field] {
				keySet[key] = struct{}{}
			}
		}
		for key := range tableDeps[uncertainDependencyField] {
			keySet[key] = struct{}{}
		}
	}

	if len(keySet) == 0 {
		return InvalidationContext{}
	}

	// Build result with per-key metadata
	keys := make([]string, 0, len(keySet))
	keyToParams := make(map[string]types.QueryParams, len(keySet))
	keyToDeps := make(map[string]QueryDependencies, len(keySet))
	keyToPred := make(map[string]*queryPredicate, len(keySet))

	for k := range keySet {
		keys = append(keys, k)
		if p, ok := idx.keyToParams[k]; ok {
			keyToParams[k] = p
		}
		if d, ok := idx.keyToDependencies[k]; ok {
			keyToDeps[k] = d
		}
		keyToPred[k] = idx.keyToPredicate[k]
	}

	return InvalidationContext{
		CacheKeys:      keys,
		KeyToParams:    keyToParams,
		KeyToDeps:      keyToDeps,
		KeyToPredicate: keyToPred,
	}
}

// ResetGlobalCacheIndex resets the global cache index to a new empty state.
// Primarily useful for testing purposes to ensure test isolation.
func ResetGlobalCacheIndex() {
	GlobalCacheIndex = NewCacheIndex()
	GlobalQueryAdmission.Reset()
	log.Debugf("Global Cache Index Reset") // Add log for visibility
}

// GetAllRegisteredKeys returns all cache keys currently tracked in the index.
// Used by periodic GC to check which keys are still alive in the cache.
func (idx *CacheIndex) GetAllRegisteredKeys() []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	keys := make([]string, 0, len(idx.keyToParams))
	for k := range idx.keyToParams {
		keys = append(keys, k)
	}
	return keys
}

// DeregisterQuery removes a cache key from all CacheIndex maps.
// Should be called when a cache key is deleted/expired to prevent memory leaks.
func (idx *CacheIndex) DeregisterQuery(cacheKey string) {
	if cacheKey == "" {
		return
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()

	// Remove the key-keyed maps (already O(1) each).
	delete(idx.keyToParams, cacheKey)
	delete(idx.keyToDependencies, cacheKey)
	delete(idx.keyToPredicate, cacheKey)

	loc, ok := idx.keyLocations[cacheKey]
	if !ok {
		// No recorded locations: either never registered, or registered before
		// the reverse index existed. Nothing further to clean up.
		return
	}
	delete(idx.keyLocations, cacheKey)
	GlobalQueryAdmission.OnDeregister(loc.template)
	table := loc.table

	// tableToQueryKeys
	if keys, ok := idx.tableToQueryKeys[table]; ok {
		delete(keys, cacheKey)
		if len(keys) == 0 {
			delete(idx.tableToQueryKeys, table)
		}
	}

	// dependencyIndex — only the fields this key registered under.
	if fieldMap, ok := idx.dependencyIndex[table]; ok {
		for _, field := range loc.depFields {
			if keys, ok := fieldMap[field]; ok {
				delete(keys, cacheKey)
				if len(keys) == 0 {
					delete(fieldMap, field)
				}
			}
		}
		if len(fieldMap) == 0 {
			delete(idx.dependencyIndex, table)
		}
	}

	// valueIndex — only the (field,value) slots this key registered under.
	if fieldMap, ok := idx.valueIndex[table]; ok {
		for _, ve := range loc.valueEntries {
			valMap, ok := fieldMap[ve.field]
			if !ok {
				continue
			}
			if keys, ok := valMap[ve.value]; ok {
				delete(keys, cacheKey)
				if len(keys) == 0 {
					delete(valMap, ve.value)
				}
			}
			if len(valMap) == 0 {
				delete(fieldMap, ve.field)
			}
		}
		if len(fieldMap) == 0 {
			delete(idx.valueIndex, table)
		}
	}

	// fieldIndex — only the fields this key registered under.
	if fieldMap, ok := idx.fieldIndex[table]; ok {
		for _, field := range loc.fieldIdxFields {
			if keys, ok := fieldMap[field]; ok {
				delete(keys, cacheKey)
				if len(keys) == 0 {
					delete(fieldMap, field)
				}
			}
		}
		if len(fieldMap) == 0 {
			delete(idx.fieldIndex, table)
		}
	}

	// fullTableListKeys
	if loc.fullTableList {
		if keys, ok := idx.fullTableListKeys[table]; ok {
			delete(keys, cacheKey)
			if len(keys) == 0 {
				delete(idx.fullTableListKeys, table)
			}
		}
	}

	// fullTableCountKeys
	if loc.fullTableCount {
		if keys, ok := idx.fullTableCountKeys[table]; ok {
			delete(keys, cacheKey)
			if len(keys) == 0 {
				delete(idx.fullTableCountKeys, table)
			}
		}
	}
}

// parseExactMatchFields parses QueryParams and returns candidate values for exact match (=, IN) conditions.
// The returned values are used as cache invalidation candidates; CheckQueryMatch still verifies the final match.
func parseExactMatchFields(params types.QueryParams) map[string][]interface{} {
	predicate, err := parseQueryPredicate(params)
	if err == nil {
		return predicate.ExactMatches()
	}
	return legacyparseExactMatchFields(params)
}

func legacyparseExactMatchFields(params types.QueryParams) map[string][]interface{} {
	result := make(map[string][]interface{})
	where := params.Where
	args := params.Args
	if where == "" || len(args) == 0 {
		return result
	}
	conditions := splitAndConditions(where)
	argIdx := 0
	for _, cond := range conditions {
		cond = trimSpace(cond)
		if cond == "" {
			continue
		}
		parts := splitFields(cond)
		switch {
		case len(parts) == 3 && parts[1] == "=" && parts[2] == "?" && argIdx < len(args):
			field := parts[0]
			result[field] = []interface{}{args[argIdx]}
			argIdx++
		case len(parts) == 3 && parts[1] == "IN" && parts[2] == "(?)" && argIdx < len(args):
			field := parts[0]
			arg := args[argIdx]
			var vals []interface{}
			switch v := arg.(type) {
			case []interface{}:
				vals = v
			case []int:
				for _, n := range v {
					vals = append(vals, n)
				}
			case []string:
				for _, s := range v {
					vals = append(vals, s)
				}
			default:
				// 不支持的类型，跳过
			}
			if len(vals) > 0 {
				result[field] = vals
			}
			argIdx++
		case argIdx < len(args):
			// 非 =/IN 条件，参数也要递增
			argIdx++
		}
	}
	return result
}

// ParseOrderFields parses a simple ORDER BY clause into DB column names.
// The boolean return is true when any order expression could not be parsed safely.
func ParseOrderFields(order string) ([]string, bool) {
	if strings.TrimSpace(order) == "" {
		return nil, false
	}

	fields := make([]string, 0)
	seen := make(map[string]bool)
	uncertain := false
	for _, clause := range strings.Split(order, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			uncertain = true
			continue
		}
		parts := strings.Fields(clause)
		if len(parts) == 0 {
			uncertain = true
			continue
		}
		if len(parts) > 2 {
			uncertain = true
		}
		if len(parts) == 2 && !strings.EqualFold(parts[1], "ASC") && !strings.EqualFold(parts[1], "DESC") {
			uncertain = true
		}

		field, ok := normalizeOrderIdentifier(parts[0])
		if !ok {
			uncertain = true
			continue
		}
		if !seen[field] {
			seen[field] = true
			fields = append(fields, field)
		}
	}
	return fields, uncertain
}

func normalizeOrderIdentifier(identifier string) (string, bool) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" || strings.ContainsAny(identifier, "()+-*/") {
		return "", false
	}
	parts := strings.Split(identifier, ".")
	identifier = strings.TrimSpace(parts[len(parts)-1])
	identifier = strings.Trim(identifier, "\"`")
	if strings.HasPrefix(identifier, "[") && strings.HasSuffix(identifier, "]") {
		identifier = strings.TrimPrefix(strings.TrimSuffix(identifier, "]"), "[")
	}
	if identifier == "" || strings.ContainsAny(identifier, " \t\n\r") {
		return "", false
	}
	return identifier, true
}

// splitAndConditions splits a WHERE string by AND (case-insensitive)
func splitAndConditions(where string) []string {
	var res []string
	for _, s := range splitByAND(where) {
		res = append(res, trimSpace(s))
	}
	return res
}

// splitFields splits a condition string by whitespace
func splitFields(s string) []string {
	var res []string
	curr := ""
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			if curr != "" {
				res = append(res, curr)
				curr = ""
			}
		} else {
			curr += string(s[i])
		}
	}
	if curr != "" {
		res = append(res, curr)
	}
	return res
}

// splitByAND splits by AND (case-insensitive)
func splitByAND(s string) []string {
	var res []string
	last := 0
	for i := 0; i+3 <= len(s); i++ {
		if (s[i] == 'A' || s[i] == 'a') && (s[i+1] == 'N' || s[i+1] == 'n') && (s[i+2] == 'D' || s[i+2] == 'd') {
			if (i == 0 || s[i-1] == ' ') && (i+3 == len(s) || s[i+3] == ' ') {
				res = append(res, s[last:i])
				last = i + 3
			}
		}
	}
	res = append(res, s[last:])
	return res
}

// trimSpace removes leading/trailing spaces/tabs
func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// getKeysByValue returns all cache keys registered for a given table, field, and value (as interface{}).
// If no keys are found, returns an empty slice.
func (idx *CacheIndex) getKeysByValue(table, field string, value interface{}) []string {
	if table == "" || field == "" {
		return nil
	}
	valStr := toIndexValueString(value)
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var keys []string
	if idx.valueIndex == nil {
		return keys
	}
	tbl, ok := idx.valueIndex[table]
	if !ok {
		return keys
	}
	fld, ok := tbl[field]
	if !ok {
		return keys
	}
	valMap, ok := fld[valStr]
	if !ok {
		return keys
	}
	for k := range valMap {
		keys = append(keys, k)
	}
	return keys
}

// getFullTableListKeys returns all list cache keys for the table with empty where clause (i.e., full table cache)
func (idx *CacheIndex) getFullTableListKeys(tableName string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var keys []string
	if m, ok := idx.fullTableListKeys[tableName]; ok {
		for k := range m {
			keys = append(keys, k)
		}
	}
	return keys
}

// getFullTableCountKeys returns all count cache keys for the table with empty where clause (i.e., full table count cache)
func (idx *CacheIndex) getFullTableCountKeys(tableName string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var keys []string
	if m, ok := idx.fullTableCountKeys[tableName]; ok {
		for k := range m {
			keys = append(keys, k)
		}
	}
	return keys
}
