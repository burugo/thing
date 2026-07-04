// Package thingtest provides official test doubles for Thing's CacheClient.
//
// Use NewNoOpCache when a test must deliberately disable caching, and
// NewMockCache when a test should exercise cache behavior with assertions.
// Third-party CacheClient implementations can break when the interface grows;
// this package is the compatibility layer intended for tests.
package thingtest
