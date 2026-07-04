package thingtest

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	"github.com/burugo/thing/internal/listeners"
)

// MockCache is an in-memory CacheClient test double with real storage behavior
// and operation counters for assertions.
type MockCache struct {
	store       sync.Map // map[string][]byte
	expiryStore sync.Map // map[string]time.Time
	mu          sync.RWMutex

	// Counters tracks cache operation calls for test assertions.
	Counters map[string]int

	DeleteByPrefixCalls int
}

// NewMockCache returns an initialized in-memory CacheClient test double.
func NewMockCache() *MockCache {
	m := &MockCache{}
	m.Reset()
	return m
}

// ResetListeners clears all registered Thing lifecycle event listeners.
func ResetListeners() {
	listeners.Reset()
}

func (m *MockCache) Reset() {
	m.store.Range(func(key, value interface{}) bool {
		m.store.Delete(key)
		return true
	})
	m.expiryStore.Range(func(key, value interface{}) bool {
		m.expiryStore.Delete(key)
		return true
	})
	m.ResetCounters()
}

func (m *MockCache) ResetCounters() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Counters = make(map[string]int)
	m.DeleteByPrefixCalls = 0
}

// ResetCalls is an alias for ResetCounters, matching the legacy test helper name.
func (m *MockCache) ResetCalls() { m.ResetCounters() }

// ResetCounts is an alias for ResetCounters, matching the legacy test helper name.
func (m *MockCache) ResetCounts() { m.ResetCounters() }

// CounterSnapshot returns a copy of operation counters.
func (m *MockCache) CounterSnapshot() map[string]int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]int, len(m.Counters))
	for key, value := range m.Counters {
		out[key] = value
	}
	return out
}

func (m *MockCache) incrementCounter(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Counters == nil {
		m.Counters = make(map[string]int)
	}
	m.Counters[name]++
}

func (m *MockCache) Get(ctx context.Context, key string) (string, error) {
	m.incrementCounter("Get")
	raw, ok := m.loadBytes(key)
	if !ok {
		m.incrementCounter("GetMiss")
		return "", common.ErrNotFound
	}
	m.incrementCounter("GetHit")
	return string(raw), nil
}

func (m *MockCache) Set(ctx context.Context, key string, value string, expiration time.Duration) error {
	if value == common.NoneResult {
		if raw, ok := m.store.Load(key); ok {
			if bytesValue, ok := raw.([]byte); ok && string(bytesValue) == common.NoneResult {
				return nil
			}
		}
	}
	m.incrementCounter("Set")
	m.store.Store(key, []byte(value))
	m.setExpiration(key, expiration)
	return nil
}

func (m *MockCache) Delete(ctx context.Context, key string) error {
	m.incrementCounter("Delete")
	m.store.Delete(key)
	m.expiryStore.Delete(key)
	return nil
}

func (m *MockCache) GetModel(ctx context.Context, key string, dest interface{}) error {
	m.incrementCounter("GetModel")
	raw, ok := m.loadBytes(key)
	if !ok {
		m.incrementCounter("GetModelMiss")
		return common.ErrNotFound
	}
	if string(raw) == common.NoneResult {
		m.incrementCounter("GetModelNoneResult")
		return common.ErrCacheNoneResult
	}
	if err := unmarshalModel(raw, dest); err != nil {
		m.incrementCounter("GetModelError")
		return err
	}
	m.incrementCounter("GetModelHit")
	return nil
}

func (m *MockCache) SetModel(ctx context.Context, key string, model interface{}, fieldsToCache []string, expiration time.Duration) error {
	m.incrementCounter("SetModel")
	raw, err := marshalModel(model, fieldsToCache)
	if err != nil {
		return err
	}
	m.store.Store(key, raw)
	m.setExpiration(key, expiration)
	return nil
}

func (m *MockCache) DeleteModel(ctx context.Context, key string) error {
	m.incrementCounter("DeleteModel")
	m.store.Delete(key)
	m.expiryStore.Delete(key)
	return nil
}

func (m *MockCache) GetQueryIDs(ctx context.Context, queryKey string) ([]int64, error) {
	m.incrementCounter("GetQueryIDs")
	raw, ok := m.loadBytes(queryKey)
	if !ok {
		m.incrementCounter("GetQueryIDsMiss")
		return nil, common.ErrNotFound
	}
	if string(raw) == common.NoneResult {
		m.incrementCounter("GetQueryIDsNoneResult")
		return nil, common.ErrQueryCacheNoneResult
	}
	var ids []int64
	if err := gob.NewDecoder(bytes.NewBuffer(raw)).Decode(&ids); err != nil {
		m.incrementCounter("GetQueryIDsError")
		return nil, fmt.Errorf("mock cache GetQueryIDs decode failed for key %q: %w", queryKey, err)
	}
	m.incrementCounter("GetQueryIDsHit")
	return ids, nil
}

func (m *MockCache) SetQueryIDs(ctx context.Context, queryKey string, ids []int64, expiration time.Duration) error {
	m.incrementCounter("SetQueryIDs")
	if ids == nil {
		ids = []int64{}
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(ids); err != nil {
		return fmt.Errorf("mock cache SetQueryIDs encode failed for key %q: %w", queryKey, err)
	}
	m.store.Store(queryKey, buf.Bytes())
	m.setExpiration(queryKey, expiration)
	return nil
}

func (m *MockCache) DeleteQueryIDs(ctx context.Context, queryKey string) error {
	m.incrementCounter("DeleteQueryIDs")
	m.store.Delete(queryKey)
	m.expiryStore.Delete(queryKey)
	return nil
}

func (m *MockCache) AcquireLock(ctx context.Context, lockKey string, expiration time.Duration) (bool, error) {
	m.incrementCounter("AcquireLock")
	if _, loaded := m.store.LoadOrStore(lockKey, []byte("LOCK")); loaded && !m.isExpired(lockKey) {
		return false, nil
	}
	m.store.Store(lockKey, []byte("LOCK"))
	m.setExpiration(lockKey, expiration)
	return true, nil
}

func (m *MockCache) ReleaseLock(ctx context.Context, lockKey string) error {
	m.incrementCounter("ReleaseLock")
	m.store.Delete(lockKey)
	m.expiryStore.Delete(lockKey)
	return nil
}

func (m *MockCache) Incr(ctx context.Context, key string) (int64, error) {
	m.incrementCounter("Incr")
	raw, _ := m.store.LoadOrStore(key, []byte("0"))
	current, _ := strconv.ParseInt(string(raw.([]byte)), 10, 64)
	current++
	m.store.Store(key, []byte(strconv.FormatInt(current, 10)))
	return current, nil
}

func (m *MockCache) Expire(ctx context.Context, key string, expiration time.Duration) error {
	m.incrementCounter("Expire")
	if _, ok := m.store.Load(key); !ok {
		return common.ErrNotFound
	}
	m.setExpiration(key, expiration)
	return nil
}

func (m *MockCache) GetCacheStats(ctx context.Context) thing.CacheStats {
	return thing.CacheStats{Counters: m.CounterSnapshot()}
}

func (m *MockCache) MGetModel(ctx context.Context, keys []string, dests []interface{}) []error {
	errs := make([]error, len(keys))
	if len(keys) != len(dests) {
		err := fmt.Errorf("mget model: keys and dests length mismatch: %d keys, %d dests", len(keys), len(dests))
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	for i, key := range keys {
		errs[i] = m.GetModel(ctx, key, dests[i])
	}
	return errs
}

// DeleteByPrefix removes all keys whose name starts with prefix.
func (m *MockCache) DeleteByPrefix(ctx context.Context, prefix string) error {
	m.incrementCounter("DeleteByPrefix")
	m.mu.Lock()
	m.DeleteByPrefixCalls++
	m.mu.Unlock()
	m.store.Range(func(key, value interface{}) bool {
		keyStr, ok := key.(string)
		if ok && strings.HasPrefix(keyStr, prefix) {
			m.store.Delete(keyStr)
			m.expiryStore.Delete(keyStr)
		}
		return true
	})
	return nil
}

func (m *MockCache) Exists(key string) bool {
	if _, ok := m.store.Load(key); !ok {
		return false
	}
	return !m.isExpired(key)
}

// GetValue retrieves raw cached bytes for tests.
func (m *MockCache) GetValue(key string) ([]byte, bool) {
	return m.loadBytes(key)
}

// FormatID formats model IDs the same way object cache keys do.
func (m *MockCache) FormatID(id int64) string {
	return strconv.FormatInt(id, 10)
}

func (m *MockCache) FlushAll(ctx context.Context) error {
	m.Reset()
	return nil
}

func (m *MockCache) SetCount(ctx context.Context, key string, count int64, expiration time.Duration) error {
	m.incrementCounter("SetCount")
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(count); err != nil {
		return fmt.Errorf("mock cache SetCount encode failed for key %q: %w", key, err)
	}
	m.store.Store(key, buf.Bytes())
	m.setExpiration(key, expiration)
	return nil
}

func (m *MockCache) GetCount(ctx context.Context, key string) (int64, error) {
	m.incrementCounter("GetCount")
	raw, ok := m.loadBytes(key)
	if !ok {
		return 0, common.ErrNotFound
	}
	var count int64
	if err := gob.NewDecoder(bytes.NewBuffer(raw)).Decode(&count); err != nil {
		return 0, fmt.Errorf("mock cache GetCount decode failed for key %q: %w", key, err)
	}
	return count, nil
}

// GetModelCount returns the number of currently stored keys.
func (m *MockCache) GetModelCount() int {
	count := 0
	m.store.Range(func(_, _ interface{}) bool {
		count++
		return true
	})
	return count
}

func (m *MockCache) AssertSetCalls(t interface {
	Helper()
	Errorf(string, ...interface{})
}, expected int, msgAndArgs ...interface{},
) {
	t.Helper()
	if got := m.Counters["Set"]; got != expected {
		t.Errorf("expected Set calls %d, got %d: %v", expected, got, msgAndArgs)
	}
}

func (m *MockCache) AssertSetModelCalls(t interface {
	Helper()
	Errorf(string, ...interface{})
}, expected int, msgAndArgs ...interface{},
) {
	t.Helper()
	if got := m.Counters["SetModel"]; got != expected {
		t.Errorf("expected SetModel calls %d, got %d: %v", expected, got, msgAndArgs)
	}
}

func (m *MockCache) loadBytes(key string) ([]byte, bool) {
	if m.isExpired(key) {
		m.store.Delete(key)
		m.expiryStore.Delete(key)
		return nil, false
	}
	raw, ok := m.store.Load(key)
	if !ok {
		return nil, false
	}
	bytesValue, ok := raw.([]byte)
	return bytesValue, ok
}

func (m *MockCache) isExpired(key string) bool {
	raw, ok := m.expiryStore.Load(key)
	if !ok {
		return false
	}
	expiresAt, ok := raw.(time.Time)
	if !ok {
		return true
	}
	return time.Now().After(expiresAt)
}

func (m *MockCache) setExpiration(key string, expiration time.Duration) {
	if expiration > 0 {
		m.expiryStore.Store(key, time.Now().Add(expiration))
		return
	}
	m.expiryStore.Delete(key)
}

func marshalModel(model interface{}, fieldsToCache []string) ([]byte, error) {
	val := reflect.ValueOf(model)
	if val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return nil, fmt.Errorf("mock cache SetModel: model must be non-nil")
		}
		val = val.Elem()
	}
	if val.Kind() != reflect.Struct {
		return nil, fmt.Errorf("mock cache SetModel: model must be a struct or struct pointer, got %T", model)
	}
	data := make(map[string]interface{}, len(fieldsToCache))
	for _, fieldName := range fieldsToCache {
		field := val.FieldByName(fieldName)
		if field.IsValid() && field.CanInterface() {
			data[fieldName] = field.Interface()
		}
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(data); err != nil {
		return nil, fmt.Errorf("mock cache SetModel encode failed: %w", err)
	}
	return buf.Bytes(), nil
}

func unmarshalModel(raw []byte, dest interface{}) error {
	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() || destVal.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("mock cache GetModel: dest must be a non-nil pointer to struct, got %T", dest)
	}
	var data map[string]interface{}
	if err := gob.NewDecoder(bytes.NewBuffer(raw)).Decode(&data); err != nil {
		return fmt.Errorf("mock cache GetModel decode failed: %w", err)
	}
	destElem := destVal.Elem()
	for fieldName, value := range data {
		field := destElem.FieldByName(fieldName)
		if !field.IsValid() || !field.CanSet() || value == nil {
			continue
		}
		valueToSet := reflect.ValueOf(value)
		switch {
		case valueToSet.Type().AssignableTo(field.Type()):
			field.Set(valueToSet)
		case valueToSet.Type().ConvertibleTo(field.Type()):
			field.Set(valueToSet.Convert(field.Type()))
		}
	}
	return nil
}

var _ thing.CacheClient = (*MockCache)(nil)
