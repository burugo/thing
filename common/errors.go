// Package common provides shared error sentinels and constants used across
// the thing ORM and its drivers.
package common

import "errors"

// ErrNotFound is returned when a requested item (e.g., cache key, database record) is not found.
var ErrNotFound = errors.New("thing: requested item not found")

// Additional package-level errors
var (
	ErrLockNotAcquired = errors.New("thing: could not acquire lock")
	// ErrCacheNoneResult indicates the cache key exists but holds the NoneResult marker.
	ErrCacheNoneResult = errors.New("thing: cache indicates record does not exist (NoneResult marker found)")
	// ErrQueryCacheNoneResult indicates that the cache holds the marker for an empty query result set.
	ErrQueryCacheNoneResult = errors.New("thing: cached query result indicates no matching records")
)

// NoneResult is a marker value for cache indicating a known-missing record.
// Used to differentiate between "key not in cache" and "key exists, but represents no record".
const NoneResult = "__thing_none__"
