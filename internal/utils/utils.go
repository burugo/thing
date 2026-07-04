// Package utils provides internal helper functions for gob registration,
// value normalization, table name derivation, and ordered maps.
package utils

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// NormalizeValue recursively normalizes a value for consistent JSON marshaling.
// This is necessary to ensure a consistent cache key regardless of how the
// value was constructed.
func NormalizeValue(value interface{}) interface{} {
	if value == nil {
		return nil
	}

	switch v := value.(type) {
	case map[string]interface{}:
		// Sort map keys to ensure consistent ordering
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		result := make(map[string]interface{})
		for _, k := range keys {
			result[k] = NormalizeValue(v[k])
		}
		return result
	case []interface{}:
		// Make a copy to avoid modifying the original
		result := make([]interface{}, len(v))
		for i, item := range v {
			result[i] = NormalizeValue(item)
		}
		return result
	default:
		return v
	}
}

// NewPtr returns a non-nil, zero-initialized value of type T (where T is a pointer type).
func NewPtr[T any]() T {
	modelType := reflect.TypeOf((*T)(nil)).Elem()
	if modelType.Kind() == reflect.Ptr {
		return reflect.New(modelType.Elem()).Interface().(T)
	}
	return reflect.New(modelType).Interface().(T)
}

// IsZero checks if a reflect.Value is the zero value for its type.
// This handles various kinds including structs, slices, maps, pointers, and primitives.
func IsZero(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Array, reflect.String:
		return v.Len() == 0
	case reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		return v.IsNil()
	case reflect.Ptr:
		return v.IsNil() || IsZero(v.Elem()) // Recursively check pointed-to value
	case reflect.Struct:
		// Check if all fields are zero
		for i := 0; i < v.NumField(); i++ {
			if !IsZero(v.Field(i)) {
				return false
			}
		}
		return true
	default:
		// Compare with the zero value of the type
		zero := reflect.Zero(v.Type())
		return reflect.DeepEqual(v.Interface(), zero.Interface())
	}
}

// ToPtr returns a pointer to the given value (if not already a pointer)
func ToPtr[T any](v T) *T {
	if ptr, ok := any(v).(*T); ok {
		return ptr
	}
	return &v
}

// ToSnakeCase converts a string from CamelCase or PascalCase to snake_case.
func ToSnakeCase(str string) string {
	matchFirstCap := regexp.MustCompile("(.)([A-Z][a-z]+)")
	matchAllCap := regexp.MustCompile("([a-z0-9])([A-Z])")

	snake := matchFirstCap.ReplaceAllString(str, "${1}_${2}")
	snake = matchAllCap.ReplaceAllString(snake, "${1}_${2}")
	return strings.ToLower(snake)
}

// Use fully qualified type name as key: pkgPath + "." + typeName
var registeredTypeNames sync.Map // map[string]struct{}

// registerNamedType registers any named type (including type aliases) with gob.
// It skips anonymous types and built-in types that don't need explicit registration.
func registerNamedType(t reflect.Type) {
	if t == nil {
		return
	}

	// Skip if anonymous or built-in type (no package path means built-in)
	if t.PkgPath() == "" || t.Name() == "" {
		return
	}

	typeKey := t.PkgPath() + "." + t.Name()
	if typeKey == "." { // safety check for malformed key
		return
	}

	// Avoid duplicate registration
	if _, loaded := registeredTypeNames.LoadOrStore(typeKey, struct{}{}); loaded {
		return
	}

	// Register the type with gob, using safe registration to handle panics
	safeGobRegister := func(val interface{}) {
		defer func() {
			_ = recover() //nolint:staticcheck // intentionally suppress duplicate gob registration panics
		}()
		gob.Register(val)
	}

	// Register both the value and pointer versions
	safeGobRegister(reflect.New(t).Elem().Interface())
	if t.Kind() != reflect.Ptr {
		safeGobRegister(reflect.New(t).Interface()) // pointer version
	}
}

// registerFieldTypeRecursive recursively registers field types, including named types,
// slices, maps, and nested structs.
func registerFieldTypeRecursive(ft reflect.Type) {
	if ft == nil {
		return
	}

	// First, try to register the type itself if it's a named type
	registerNamedType(ft)

	// Dereference pointer types
	for ft.Kind() == reflect.Ptr {
		ft = ft.Elem()
		// Register the dereferenced type as well if it's named
		registerNamedType(ft)
	}

	// Handle different kinds of types
	switch ft.Kind() {
	case reflect.Slice, reflect.Array:
		// Recursively register element type
		registerFieldTypeRecursive(ft.Elem())

	case reflect.Map:
		// Recursively register both key and value types
		registerFieldTypeRecursive(ft.Key())
		registerFieldTypeRecursive(ft.Elem())

	case reflect.Struct:
		// Only recurse into non-Time structs to avoid infinite recursion
		if ft.PkgPath() != "" && ft.Name() != "Time" {
			RegisterTypeRecursive(ft)
		}
	}
}

// RegisterTypeRecursive registers the given type and all its fields recursively with gob.Register.
// It avoids duplicate registration by using the fully qualified type name as key.
// It also recovers from gob.Register panic to prevent test crash.
// Enhanced to register named type aliases found in struct fields.
func RegisterTypeRecursive(t reflect.Type) {
	if t == nil {
		return
	}

	// First, register the type itself if it's a named type
	registerNamedType(t)

	// Dereference pointer for field processing
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	// Only process struct fields if it's a struct
	if t.Kind() != reflect.Struct {
		return
	}

	// Generate type key for struct registration tracking
	typeKey := t.PkgPath() + "." + t.Name()
	if typeKey == "." { // anonymous or unnamed type
		return
	}

	// Avoid duplicate struct processing
	if _, loaded := registeredTypeNames.LoadOrStore(typeKey+"_processed", struct{}{}); loaded {
		return
	}

	// Register struct and pointer to struct using existing logic
	safeGobRegister := func(val interface{}) {
		defer func() {
			_ = recover() //nolint:staticcheck // intentionally suppress duplicate gob registration panics
		}()
		gob.Register(val)
	}
	safeGobRegister(reflect.New(t).Elem().Interface())
	safeGobRegister(reflect.New(t).Interface())

	// Register all field types recursively
	n := t.NumField()
	for i := 0; i < n; i++ {
		f := t.Field(i)
		ft := f.Type

		// Register the field type and all its nested types
		registerFieldTypeRecursive(ft)
	}
}

// CloneForCache returns a deep copy suitable for storing in or reading from the
// in-process cache. It preserves copy isolation for mutable values; if reflection
// cannot safely clone a type, it falls back to gob round-tripping.
func CloneForCache(value interface{}) (interface{}, error) {
	if value == nil {
		return nil, nil
	}
	cloned, ok := cloneReflectValue(reflect.ValueOf(value))
	if ok {
		return cloned.Interface(), nil
	}
	return gobCloneInterface(value)
}

func cloneReflectValue(v reflect.Value) (reflect.Value, bool) {
	if !v.IsValid() {
		return reflect.Value{}, true
	}
	switch v.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String:
		return v, true
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		clonedElem, ok := cloneReflectValue(v.Elem())
		if !ok {
			return reflect.Value{}, false
		}
		ptr := reflect.New(v.Type().Elem())
		ptr.Elem().Set(clonedElem)
		return ptr, true
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		clonedElem, ok := cloneReflectValue(v.Elem())
		if !ok {
			return reflect.Value{}, false
		}
		if clonedElem.Type().AssignableTo(v.Type()) {
			return clonedElem, true
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(clonedElem)
		return out, true
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			clonedElem, ok := cloneReflectValue(v.Index(i))
			if !ok {
				return reflect.Value{}, false
			}
			out.Index(i).Set(clonedElem)
		}
		return out, true
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			clonedElem, ok := cloneReflectValue(v.Index(i))
			if !ok {
				return reflect.Value{}, false
			}
			out.Index(i).Set(clonedElem)
		}
		return out, true
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type()), true
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			clonedKey, ok := cloneReflectValue(iter.Key())
			if !ok {
				return reflect.Value{}, false
			}
			clonedValue, ok := cloneReflectValue(iter.Value())
			if !ok {
				return reflect.Value{}, false
			}
			out.SetMapIndex(clonedKey, clonedValue)
		}
		return out, true
	case reflect.Struct:
		if v.Type().PkgPath() == "time" && v.Type().Name() == "Time" {
			return v, true
		}
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if !out.Field(i).CanSet() || !field.CanInterface() {
				return reflect.Value{}, false
			}
			clonedField, ok := cloneReflectValue(field)
			if !ok {
				return reflect.Value{}, false
			}
			out.Field(i).Set(clonedField)
		}
		return out, true
	default:
		return reflect.Value{}, false
	}
}

func gobCloneInterface(value interface{}) (interface{}, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&value); err != nil {
		return nil, fmt.Errorf("gob clone encode failed: %w", err)
	}
	var cloned interface{}
	if err := gob.NewDecoder(&buf).Decode(&cloned); err != nil {
		return nil, fmt.Errorf("gob clone decode failed: %w", err)
	}
	return cloned, nil
}
