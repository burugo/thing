package schema

import (
	"errors"
	"reflect"

	log "github.com/burugo/thing/internal/logging"
)

// FindChangedFieldsSimple compares two structs (original and updated) using cached metadata
// for optimized comparison.
func FindChangedFieldsSimple[T any](original, updated *T, info *ModelInfo) (map[string]interface{}, error) {
	changed := make(map[string]interface{})

	// Robust nil pointer checks
	origVal := reflect.ValueOf(original)
	updVal := reflect.ValueOf(updated)
	if origVal.Kind() == reflect.Pointer && origVal.IsNil() {
		return changed, errors.New("find changed fields: original is nil pointer")
	}
	if updVal.Kind() == reflect.Pointer && updVal.IsNil() {
		return changed, errors.New("find changed fields: updated is nil pointer")
	}

	originalVal := origVal.Elem()
	updatedVal := updVal.Elem()

	if originalVal.Type() != updatedVal.Type() {
		return nil, errors.New("original and updated values must be of the same type")
	}

	for _, fieldInfo := range info.CompareFields {
		// Skip ignored fields, the PK field
		if fieldInfo.IgnoreInDiff || fieldInfo.DBColumn == info.PkName {
			continue
		}

		oVal := originalVal
		uVal := updatedVal
		if oVal.Kind() == reflect.Pointer {
			if oVal.IsNil() {
				continue // Skip nil pointer fields
			}
			oVal = oVal.Elem()
		}
		if uVal.Kind() == reflect.Pointer {
			if uVal.IsNil() {
				continue // Skip nil pointer fields
			}
			uVal = uVal.Elem()
		}

		// *** Add robustness check for FieldByIndex ***
		if oVal.Kind() != reflect.Struct || uVal.Kind() != reflect.Struct || len(fieldInfo.Index) == 0 {
			continue
		}
		if fieldInfo.Index[0] >= oVal.NumField() || fieldInfo.Index[0] >= uVal.NumField() {
			continue
		}

		oField := oVal.FieldByIndex(fieldInfo.Index)
		uField := uVal.FieldByIndex(fieldInfo.Index)

		if !oField.IsValid() || !uField.IsValid() {
			log.Warnf("Field %s (DB: %s) not valid during simple change detection", fieldInfo.GoName, fieldInfo.DBColumn)
			continue
		}

		if !reflect.DeepEqual(oField.Interface(), uField.Interface()) {
			changed[fieldInfo.DBColumn] = uField.Interface()
		}
	}

	return changed, nil
}
