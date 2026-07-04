// Package redis provides a Thing CacheClient implementation backed by Redis
// via the redis/go-redis/v9 client library.
package redis

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	redislib "github.com/redis/go-redis/v9"

	"github.com/burugo/thing"
	"github.com/burugo/thing/common"
	log "github.com/burugo/thing/internal/logging"
)

func init() {
	gob.Register(time.Time{})
}

// client implements thing.CacheClient using Redis.
// The counters field tracks operation statistics for monitoring (thread-safe).
type client struct {
	redisClient       *redislib.Client // Underlying Redis client
	mu                sync.Mutex       // Protects counters map
	counters          map[string]int   // Operation counters for stats (e.g., "Get", "GetMiss")
	createdInternally bool             // Indicates whether redisClient was created by this struct
}

// Ensure client implements thing.CacheClient and io.Closer.
var (
	_ thing.CacheClient = (*client)(nil)
	_ io.Closer         = (*client)(nil)
)

// incrementCounter safely increments a named operation counter.
func (c *client) incrementCounter(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counters == nil {
		c.counters = make(map[string]int)
	}
	c.counters[name]++
}

// Options holds configuration for the Redis client.
type Options struct {
	Addr     string
	Password string
	DB       int
}

// Close implements io.Closer. Only closes redisClient if client.createdInternally is true.
func (c *client) Close() error {
	if c.createdInternally && c.redisClient != nil {
		return c.redisClient.Close()
	}
	return nil
}

// NewClient creates a new Redis cache client wrapper.
// If client is not nil, it will be used directly. Otherwise, opts will be used to create a new client.
func NewClient(redisCli *redislib.Client, opts *Options) (thing.CacheClient, error) {
	var rdb *redislib.Client
	var createdInternally bool

	if redisCli != nil {
		rdb = redisCli
		createdInternally = false
	} else {
		if opts == nil {
			opts = &Options{}
		}
		redisOpts := &redislib.Options{
			Addr:     opts.Addr,
			Password: opts.Password,
			DB:       opts.DB,
		}
		rdb = redislib.NewClient(redisOpts)
		createdInternally = true

		// Ping Redis to check connection
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status := rdb.Ping(ctx)
		if err := status.Err(); err != nil {
			return nil, fmt.Errorf("failed to ping redis: %w", err)
		}
	}

	log.Infof("redis cache client initialized successfully")
	return &client{redisClient: rdb, counters: make(map[string]int), createdInternally: createdInternally}, nil
}

// Get retrieves a raw string value from Redis.
func (c *client) Get(ctx context.Context, key string) (string, error) {
	c.incrementCounter("Get") // total calls
	val, err := c.redisClient.Get(ctx, key).Result()
	if err == redislib.Nil {
		c.incrementCounter("GetMiss")
		return "", common.ErrNotFound
	} else if err != nil {
		c.incrementCounter("GetError")
		return "", fmt.Errorf("redis Get error for key '%s': %w", key, err)
	}
	c.incrementCounter("GetHit")
	return val, nil
}

// Set stores a raw string value in Redis.
func (c *client) Set(ctx context.Context, key string, value string, expiration time.Duration) error {
	c.incrementCounter("Set")
	err := c.redisClient.Set(ctx, key, value, expiration).Err()
	if err != nil {
		return fmt.Errorf("redis Set error for key '%s': %w", key, err)
	}
	return nil
}

// Delete removes a key from Redis.
func (c *client) Delete(ctx context.Context, key string) error {
	c.incrementCounter("Delete")
	err := c.redisClient.Del(ctx, key).Err()
	if err != nil && err != redislib.Nil { // Don't error if key didn't exist
		return fmt.Errorf("redis Del error for key '%s': %w", key, err)
	}
	return nil
}

// GetModel retrieves a model from Redis.
func (c *client) GetModel(ctx context.Context, key string, dest interface{}) error {
	c.incrementCounter("GetModel")
	val, err := c.redisClient.Get(ctx, key).Bytes() // Get as bytes for Gob
	if err == redislib.Nil {
		c.incrementCounter("GetModelMiss")
		return common.ErrNotFound
	} else if err != nil {
		c.incrementCounter("GetModelError")
		return fmt.Errorf("redis Get error for key '%s': %w", key, err)
	}

	// Check for NoneResult marker - for Gob, this would be a specific byte pattern if we choose to implement it.
	// For now, assume if we get bytes, it's a Gob-encoded map or a direct Gob encoding of simple types.
	// If `string(val) == common.NoneResult` was used, it might misinterpret Gob data.
	// Let's assume for now that NoneResult is handled by Get/Set for simple strings, not GetModel/SetModel with Gob.
	c.incrementCounter("GetModelHit")

	// Unmarshal using Gob (similar to unmarshalFromMockWithGob)
	destVal := reflect.ValueOf(dest)
	if destVal.Kind() != reflect.Pointer || destVal.IsNil() {
		return fmt.Errorf("GetModel: dest must be a non-nil pointer, got %T", dest)
	}
	destElem := destVal.Elem()
	if destElem.Kind() != reflect.Struct {
		return fmt.Errorf("GetModel: dest must point to a struct, got %T", dest)
	}

	var dataMap map[string]interface{}
	buf := bytes.NewBuffer(val)
	decoder := gob.NewDecoder(buf)
	if err := decoder.Decode(&dataMap); err != nil {
		// If Gob decoding to map fails, it might be that a simple type (like int64 for GetCount)
		// was directly Gob-encoded. Try decoding directly into dest if it's not a struct.
		// This is a fallback for non-map Gob data that might be stored by SetQueryIDs/SetCount if they use Gob directly.
		// However, for SetModel, we expect a map.
		log.Warnf("GetModel failed to decode Gob to map for key '%s', trying direct decode: %v. Data len: %d", key, err, len(val))

		// Attempt direct Gob decode into dest if it's not a map that GetModel typically expects.
		// This makes GetModel more versatile if other methods (like SetCount) use Gob directly.
		buf.Reset() // Reset buffer to re-read
		buf.Write(val)
		decoder = gob.NewDecoder(buf)
		if directDecodeErr := decoder.Decode(dest); directDecodeErr != nil {
			log.Errorf("GetModel direct Gob decode also failed for key '%s': %v", key, directDecodeErr)
			return fmt.Errorf("redis Gob Unmarshal error for key '%s' (map decode error: %v, direct decode error: %w)", key, err, directDecodeErr)
		}
		// If direct decode succeeded, return.
		return nil
	}

	for k, v := range dataMap {
		field := destElem.FieldByName(k)
		if field.IsValid() && field.CanSet() {
			valueToSet := reflect.ValueOf(v)
			switch {
			case valueToSet.Type().AssignableTo(field.Type()):
				field.Set(valueToSet)
			case valueToSet.Type().ConvertibleTo(field.Type()):
				field.Set(valueToSet.Convert(field.Type()))
			default:
				// Attempt common numeric conversion from float64 (if map came from JSON originally) or int64 (from Gob)
				if (valueToSet.Kind() == reflect.Float64 || valueToSet.Kind() == reflect.Int64) && (field.Kind() >= reflect.Int && field.Kind() <= reflect.Uint64) {
					var numericVal int64
					if valueToSet.Kind() == reflect.Float64 {
						numericVal = int64(valueToSet.Float())
					} else {
						numericVal = valueToSet.Int()
					}
					switch field.Kind() {
					case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
						field.SetInt(numericVal)
					case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
						if numericVal < 0 {
							log.Warnf("GetModel: trying to set negative value %d to unsigned field %s", numericVal, k)
							continue
						}
						uintVal := uint64(numericVal)
						if field.OverflowUint(uintVal) {
							log.Warnf("GetModel: unsigned value %d overflows field %s", uintVal, k)
							continue
						}
						field.SetUint(uintVal)
					}
				}
				log.Warnf("GetModel: Unhandled type mismatch for field %s: map type %T, struct field type %s", k, v, field.Type())
			}
		}
	}
	return nil
}

// MGetModel retrieves multiple models from Redis in a single MGET call,
// reducing N network round-trips to 1.
func (c *client) MGetModel(ctx context.Context, keys []string, dests []interface{}) []error {
	c.incrementCounter("MGetModel")
	errs := make([]error, len(keys))
	if len(keys) != len(dests) {
		err := fmt.Errorf("mget model: keys and dests length mismatch: %d keys, %d dests", len(keys), len(dests))
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	if len(keys) == 0 {
		return errs
	}

	vals, err := c.redisClient.MGet(ctx, keys...).Result()
	if err != nil {
		c.incrementCounter("MGetModelError")
		for i := range errs {
			errs[i] = fmt.Errorf("redis MGet error: %w", err)
		}
		return errs
	}
	if len(vals) != len(keys) {
		c.incrementCounter("MGetModelError")
		for i := range errs {
			errs[i] = fmt.Errorf("redis MGet returned %d values for %d keys", len(vals), len(keys))
		}
		return errs
	}

	for i, val := range vals {
		//nolint:gosec // len(vals), len(keys), and len(dests) are checked above.
		key := keys[i]
		//nolint:gosec // len(vals), len(keys), and len(dests) are checked above.
		dest := dests[i]
		if val == nil {
			c.incrementCounter("GetModelMiss")
			errs[i] = common.ErrNotFound
			continue
		}

		var b []byte
		switch v := val.(type) {
		case string:
			b = []byte(v)
		case []byte:
			b = v
		default:
			c.incrementCounter("GetModelError")
			errs[i] = fmt.Errorf("redis MGet: unexpected type %T for key '%s'", val, key)
			continue
		}

		c.incrementCounter("GetModelHit")

		destVal := reflect.ValueOf(dest)
		if destVal.Kind() != reflect.Pointer || destVal.IsNil() {
			errs[i] = fmt.Errorf("MGetModel: dest[%d] must be a non-nil pointer, got %T", i, dest)
			continue
		}
		destElem := destVal.Elem()
		if destElem.Kind() != reflect.Struct {
			errs[i] = fmt.Errorf("MGetModel: dest[%d] must point to a struct, got %T", i, dest)
			continue
		}

		var dataMap map[string]interface{}
		buf := bytes.NewBuffer(b)
		decoder := gob.NewDecoder(buf)
		if decErr := decoder.Decode(&dataMap); decErr != nil {
			buf.Reset()
			buf.Write(b)
			decoder = gob.NewDecoder(buf)
			if directDecodeErr := decoder.Decode(dest); directDecodeErr != nil {
				errs[i] = fmt.Errorf("redis Gob Unmarshal error for key '%s': %w", key, directDecodeErr)
			}
			continue
		}

		for k, v := range dataMap {
			field := destElem.FieldByName(k)
			if field.IsValid() && field.CanSet() {
				valueToSet := reflect.ValueOf(v)
				switch {
				case valueToSet.Type().AssignableTo(field.Type()):
					field.Set(valueToSet)
				case valueToSet.Type().ConvertibleTo(field.Type()):
					field.Set(valueToSet.Convert(field.Type()))
				default:
					if (valueToSet.Kind() == reflect.Float64 || valueToSet.Kind() == reflect.Int64) && (field.Kind() >= reflect.Int && field.Kind() <= reflect.Uint64) {
						var numericVal int64
						if valueToSet.Kind() == reflect.Float64 {
							numericVal = int64(valueToSet.Float())
						} else {
							numericVal = valueToSet.Int()
						}
						switch field.Kind() {
						case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
							field.SetInt(numericVal)
						case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
							if numericVal < 0 {
								continue
							}
							uintVal := uint64(numericVal)
							if field.OverflowUint(uintVal) {
								continue
							}
							field.SetUint(uintVal)
						}
					}
				}
			}
		}
	}
	return errs
}

// SetModel stores a model in Redis using Gob encoding based on fieldsToCache.
func (c *client) SetModel(ctx context.Context, key string, model interface{}, fieldsToCache []string, expiration time.Duration) error {
	c.incrementCounter("SetModel")

	val := reflect.ValueOf(model)
	if val.Kind() == reflect.Pointer {
		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		// If it's not a struct, we might be trying to cache a simple type (e.g. from SetCount via mock client pattern)
		// For Redis, we can Gob encode it directly. Client of GetModel needs to be aware.
		log.Warnf("SetModel called with non-struct type %T for key '%s'. Attempting direct Gob encode.", model, key)
		var buf bytes.Buffer
		encoder := gob.NewEncoder(&buf)
		if err := encoder.Encode(model); err != nil {
			return fmt.Errorf("redis Gob direct encode error for key '%s': %w", key, err)
		}
		errRedis := c.redisClient.Set(ctx, key, buf.Bytes(), expiration).Err()
		if errRedis != nil {
			return fmt.Errorf("redis Set error for key '%s': %w", key, errRedis)
		}
		return nil
	}

	dataMap := make(map[string]interface{})
	for _, fieldName := range fieldsToCache {
		fieldVal := val.FieldByName(fieldName)
		if fieldVal.IsValid() && fieldVal.CanInterface() {
			dataMap[fieldName] = fieldVal.Interface()
		} else {
			log.Warnf("SetModel: Field '%s' not found or not exportable in type %s for key '%s'", fieldName, val.Type().Name(), key)
		}
	}

	var buf bytes.Buffer
	encoder := gob.NewEncoder(&buf)
	if err := encoder.Encode(dataMap); err != nil {
		return fmt.Errorf("redis Gob map encode error for key '%s': %w", key, err)
	}

	err := c.redisClient.Set(ctx, key, buf.Bytes(), expiration).Err()
	if err != nil {
		return fmt.Errorf("redis Set error for key '%s': %w", key, err)
	}
	return nil
}

// DeleteModel removes a model from Redis.
func (c *client) DeleteModel(ctx context.Context, key string) error {
	c.incrementCounter("DeleteModel")
	err := c.redisClient.Del(ctx, key).Err()
	if err != nil && err != redislib.Nil { // Don't error if key didn't exist
		return fmt.Errorf("redis Del error for key '%s': %w", key, err)
	}
	return nil
}

// GetQueryIDs retrieves a list of IDs from Redis.
// It now checks for the NoneResult marker and returns ErrQueryCacheNoneResult if found.
func (c *client) GetQueryIDs(ctx context.Context, queryKey string) ([]int64, error) {
	c.incrementCounter("GetQueryIDs")
	val, err := c.redisClient.Get(ctx, queryKey).Bytes() // Get as bytes
	if err == redislib.Nil {
		c.incrementCounter("GetQueryIDsMiss")
		return nil, common.ErrNotFound
	} else if err != nil {
		c.incrementCounter("GetQueryIDsError")
		return nil, fmt.Errorf("redis Get error for query key '%s': %w", queryKey, err)
	}
	c.incrementCounter("GetQueryIDsHit")

	var ids []int64
	// Assuming SetQueryIDs now uses Gob for consistency
	buf := bytes.NewBuffer(val)
	decoder := gob.NewDecoder(buf)
	if err := decoder.Decode(&ids); err != nil {
		return nil, fmt.Errorf("redis Gob Unmarshal error for query key '%s': %w", queryKey, err)
	}
	return ids, nil
}

// SetQueryIDs stores a list of IDs in Redis.
func (c *client) SetQueryIDs(ctx context.Context, queryKey string, ids []int64, expiration time.Duration) error {
	c.incrementCounter("SetQueryIDs")
	if ids == nil {
		ids = []int64{}
	}
	// Use Gob for consistency
	var buf bytes.Buffer
	encoder := gob.NewEncoder(&buf)
	if err := encoder.Encode(ids); err != nil {
		return fmt.Errorf("redis Gob Marshal error for query key '%s': %w", queryKey, err)
	}

	err := c.redisClient.Set(ctx, queryKey, buf.Bytes(), expiration).Err()
	if err != nil {
		return fmt.Errorf("redis Set error for query key '%s': %w", queryKey, err)
	}
	return nil
}

// DeleteQueryIDs removes a list of IDs from Redis.
func (c *client) DeleteQueryIDs(ctx context.Context, queryKey string) error {
	c.incrementCounter("DeleteQueryIDs")
	err := c.redisClient.Del(ctx, queryKey).Err()
	if err != nil && err != redislib.Nil {
		return fmt.Errorf("redis Del error for query key '%s': %w", queryKey, err)
	}
	return nil
}

// AcquireLock tries to acquire a lock using Redis SETNX.
func (c *client) AcquireLock(ctx context.Context, lockKey string, expiration time.Duration) (bool, error) {
	c.incrementCounter("AcquireLock")
	// Use a unique value for the lock holder if needed for more complex scenarios,
	// but for simple lock/unlock, a placeholder is fine.
	lockValue := "1"
	acquired, err := c.redisClient.SetNX(ctx, lockKey, lockValue, expiration).Result()
	if err != nil {
		return false, fmt.Errorf("redis SetNX error for lock key '%s': %w", lockKey, err)
	}
	return acquired, nil
}

// ReleaseLock releases a lock by deleting the key.
// Consider using Lua script for atomic check-and-delete if lock value matters.
func (c *client) ReleaseLock(ctx context.Context, lockKey string) error {
	c.incrementCounter("ReleaseLock")
	err := c.redisClient.Del(ctx, lockKey).Err()
	// Ignore redislib.Nil error, as it means the lock might have expired or already released.
	if err != nil && err != redislib.Nil {
		return fmt.Errorf("redis Del error for lock key '%s': %w", lockKey, err)
	}
	return nil
}

// Incr atomically increments the value of a key by 1 and returns the new value.
// If the key does not exist, it is set to 0 before performing the operation.
func (c *client) Incr(ctx context.Context, key string) (int64, error) {
	c.incrementCounter("Incr")
	val, err := c.redisClient.Incr(ctx, key).Result()
	if err != nil {
		return 0, fmt.Errorf("redis Incr error for key '%s': %w", key, err)
	}
	return val, nil
}

// Expire sets a timeout on a key. After the timeout has expired, the key will automatically be deleted.
func (c *client) Expire(ctx context.Context, key string, expiration time.Duration) error {
	c.incrementCounter("Expire")
	success, err := c.redisClient.Expire(ctx, key, expiration).Result()
	if err != nil {
		return fmt.Errorf("redis Expire error for key '%s': %w", key, err)
	}
	if !success {
		// Key does not exist or timeout could not be set
		log.Warnf("Redis Expire failed for key '%s' - key may not exist", key)
	}
	return nil
}

// DeleteByPrefix removes all cache entries whose keys match the given prefix.
// Uses SCAN for safe iteration over keys.
func (c *client) DeleteByPrefix(ctx context.Context, prefix string) error {
	c.incrementCounter("DeleteByPrefix")
	var cursor uint64
	var keysToDelete []string
	const scanCount = 100 // How many keys to fetch per SCAN iteration

	matchPattern := prefix + "*" // Add wildcard for SCAN

	for {
		var keys []string
		var err error
		keys, cursor, err = c.redisClient.Scan(ctx, cursor, matchPattern, scanCount).Result()
		if err != nil {
			log.Errorf("Redis SCAN error during DeleteByPrefix (prefix: %s): %v", prefix, err)
			return fmt.Errorf("redis SCAN error for prefix '%s': %w", prefix, err)
		}

		if len(keys) > 0 {
			keysToDelete = append(keysToDelete, keys...)
		}

		// Check if SCAN iteration is complete
		if cursor == 0 {
			break
		}
	}

	// If keys were found, delete them
	if len(keysToDelete) > 0 {
		log.Debugf("Redis cache deleting %d keys with prefix '%s'", len(keysToDelete), prefix)
		err := c.redisClient.Del(ctx, keysToDelete...).Err()
		if err != nil && err != redislib.Nil {
			log.Errorf("Redis DEL error during DeleteByPrefix (prefix: %s): %v", prefix, err)
			return fmt.Errorf("redis DEL error for prefix '%s': %w", prefix, err)
		}
	} else {
		log.Debugf("Redis cache found no keys matching prefix '%s' to delete", prefix)
	}

	return nil
}

// GetCacheStats returns a snapshot of cache operation counters for monitoring.
// The returned map is a copy and safe for concurrent use.
// Typical keys: "Get", "GetMiss", "GetModel", "GetModelMiss", etc.
func (c *client) GetCacheStats(ctx context.Context) thing.CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := make(map[string]int, len(c.counters))
	for k, v := range c.counters {
		stats[k] = v
	}
	return thing.CacheStats{Counters: stats}
}
