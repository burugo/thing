package thing_test

import (
	"reflect"
	"testing"

	"github.com/burugo/thing/internal/cache"
	"github.com/burugo/thing/internal/schema"

	"github.com/stretchr/testify/require"

	// Import the package we are testing
	// Adjust the import path if your module structure is different
	"github.com/burugo/thing"
)

// Use a model defined within the main thing package or define one here if needed.
// Reusing setup_test.go models if possible is good practice.

// Mock Model for testing CheckQueryMatch
type MatchTestModel struct {
	thing.BaseModel
	Name    string  `db:"name"`
	Status  int     `db:"status"`
	Count   int64   `db:"count"`
	Amount  float64 `db:"amount"`
	Code    *string `db:"code"`  // Pointer type
	Flags   []int   `db:"flags"` // Slice type
	Deleted bool    `db:"deleted"`
}

func (m MatchTestModel) TableName() string {
	return "match_test_models"
}

func TestCheckQueryMatch(t *testing.T) {
	// Get ModelInfo for the test model
	modelInfo, err := schema.GetCachedModelInfo(reflect.TypeOf(MatchTestModel{}))
	require.NoError(t, err)
	require.NotNil(t, modelInfo)

	strPtr := func(s string) *string { return &s }

	model := MatchTestModel{
		Name:   "Test Name",
		Status: 1,
		Count:  100,
		Amount: 99.99,
		Code:   strPtr("ABC"),
		Flags:  []int{10, 20, 30},
	}

	// Define test cases
	tests := []struct {
		name        string
		params      thing.QueryParams // Use internal type
		expected    bool
		expectError bool
	}{
		{
			name: "Simple Equality Match",
			params: thing.QueryParams{
				Where: "status = ?",
				Args:  []interface{}{1},
			},
			expected: true,
		},
		{
			name: "Simple Equality Mismatch",
			params: thing.QueryParams{
				Where: "status = ?",
				Args:  []interface{}{2},
			},
			expected: false,
		},
		{
			name: "Equality Match String",
			params: thing.QueryParams{
				Where: "name = ?",
				Args:  []interface{}{"Test Name"},
			},
			expected: true,
		},
		{
			name: "Equality Mismatch String",
			params: thing.QueryParams{
				Where: "name = ?",
				Args:  []interface{}{"Wrong Name"},
			},
			expected: false,
		},
		{
			name: "Multiple AND Conditions Match",
			params: thing.QueryParams{
				Where: "status = ? AND name = ?",
				Args:  []interface{}{1, "Test Name"},
			},
			expected: true,
		},
		{
			name: "Multiple AND Conditions Mismatch (First)",
			params: thing.QueryParams{
				Where: "status = ? AND name = ?",
				Args:  []interface{}{0, "Test Name"},
			},
			expected: false,
		},
		{
			name: "Multiple AND Conditions Mismatch (Second)",
			params: thing.QueryParams{
				Where: "status = ? AND name = ?",
				Args:  []interface{}{1, "Wrong Name"},
			},
			expected: false,
		},
		{
			name: "OR Conditions Match First Branch",
			params: thing.QueryParams{
				Where: "status = ? OR name = ?",
				Args:  []interface{}{1, "Wrong Name"},
			},
			expected: true,
		},
		{
			name: "OR Conditions Match Second Branch",
			params: thing.QueryParams{
				Where: "status = ? OR name = ?",
				Args:  []interface{}{2, "Test Name"},
			},
			expected: true,
		},
		{
			name: "OR Conditions Mismatch",
			params: thing.QueryParams{
				Where: "status = ? OR name = ?",
				Args:  []interface{}{2, "Wrong Name"},
			},
			expected: false,
		},
		{
			name: "Grouped OR With AND Match",
			params: thing.QueryParams{
				Where: "(status = ? OR name = ?) AND count >= ?",
				Args:  []interface{}{2, "Test Name", int64(100)},
			},
			expected: true,
		},
		{
			name: "Grouped OR With AND Mismatch",
			params: thing.QueryParams{
				Where: "(status = ? OR name = ?) AND count > ?",
				Args:  []interface{}{2, "Test Name", int64(100)},
			},
			expected: false,
		},
		{
			name: "Nested Groups Respect Precedence",
			params: thing.QueryParams{
				Where: "status = ? OR (name = ? AND count > ?)",
				Args:  []interface{}{2, "Test Name", int64(50)},
			},
			expected: true,
		},
		{
			name: "LIKE Match End Wildcard",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"Test %"},
			},
			expected: true,
		},
		{
			name: "LIKE Match Start Wildcard",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"% Name"},
			},
			expected: true,
		},
		{
			name: "LIKE Match Both Wildcards",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"% Na%"},
			},
			expected: true,
		},
		{
			name: "LIKE Match No Wildcards (Exact)",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"Test Name"},
			},
			expected: true,
		},
		{
			name: "LIKE Mismatch",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"Non%"},
			},
			expected: false,
		},
		{
			name: "LIKE Case Sensitive Mismatch",
			params: thing.QueryParams{
				Where: "name LIKE ?",
				Args:  []interface{}{"test %"},
			},
			expected: false,
		},
		{
			name: "LIKE With Non-String Field (Error)",
			params: thing.QueryParams{
				Where: "status LIKE ?",
				Args:  []interface{}{"1%"},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Greater Than Match",
			params: thing.QueryParams{
				Where: "count > ?",
				Args:  []interface{}{50},
			},
			expected: true,
		},
		{
			name: "Greater Than Mismatch (Equal)",
			params: thing.QueryParams{
				Where: "count > ?",
				Args:  []interface{}{100},
			},
			expected: false,
		},
		{
			name: "Greater Than Mismatch (Less)",
			params: thing.QueryParams{
				Where: "count > ?",
				Args:  []interface{}{150},
			},
			expected: false,
		},
		{
			name: "Greater Than or Equal Match (Equal)",
			params: thing.QueryParams{
				Where: "count >= ?",
				Args:  []interface{}{100},
			},
			expected: true,
		},
		{
			name: "Greater Than or Equal Match (Greater)",
			params: thing.QueryParams{
				Where: "count >= ?",
				Args:  []interface{}{99},
			},
			expected: true,
		},
		{
			name: "Greater Than or Equal Mismatch",
			params: thing.QueryParams{
				Where: "count >= ?",
				Args:  []interface{}{101},
			},
			expected: false,
		},
		{
			name: "Less Than Match",
			params: thing.QueryParams{
				Where: "amount < ?",
				Args:  []interface{}{100.0},
			},
			expected: true,
		},
		{
			name: "Less Than Mismatch (Equal)",
			params: thing.QueryParams{
				Where: "amount < ?",
				Args:  []interface{}{99.99},
			},
			expected: false,
		},
		{
			name: "Less Than or Equal Match",
			params: thing.QueryParams{
				Where: "amount <= ?",
				Args:  []interface{}{99.99},
			},
			expected: true,
		},
		{
			name: "IN Match Integer",
			params: thing.QueryParams{
				Where: "status IN (?)",
				Args:  []interface{}{[]int{1, 2, 3}},
			},
			expected: true,
		},
		{
			name: "IN Match String",
			params: thing.QueryParams{
				Where: "name IN (?)",
				Args:  []interface{}{[]string{"Another Name", "Test Name"}},
			},
			expected: true,
		},
		{
			name: "IN Mismatch",
			params: thing.QueryParams{
				Where: "status IN (?)",
				Args:  []interface{}{[]int{5, 6, 7}},
			},
			expected: false,
		},
		{
			name: "IN Empty Slice Mismatch",
			params: thing.QueryParams{
				Where: "status IN (?)",
				Args:  []interface{}{[]int{}},
			},
			expected: false,
		},
		{
			name: "IN Invalid Arg Type (Error)",
			params: thing.QueryParams{
				Where: "status IN (?)",
				Args:  []interface{}{123},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "IN Incompatible Slice Type (Error)",
			params: thing.QueryParams{
				Where: "status IN (?)",
				Args:  []interface{}{[]string{"a", "b"}},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "IN Match Expanded Placeholders",
			params: thing.QueryParams{
				Where: "status IN (?, ?)",
				Args:  []interface{}{2, 1},
			},
			expected: true,
		},
		{
			name: "Quoted Boolean Literal Match",
			params: thing.QueryParams{
				Where: `"deleted" = false`,
			},
			expected: true,
		},
		{
			name: "Quoted Boolean Literal Mismatch",
			params: thing.QueryParams{
				Where: `"deleted" = true`,
			},
			expected: false,
		},
		{
			name: "Unsupported Operator (Error)",
			params: thing.QueryParams{
				Where: "status BETWEEN ? AND ?",
				Args:  []interface{}{0, 5},
			},
			expected:    false,
			expectError: true, // Expect error due to unsupported operator/format
		},
		{
			name: "Pointer Field Equality Match",
			params: thing.QueryParams{
				Where: "code = ?",
				Args:  []interface{}{"ABC"},
			},
			expected: true,
		},
		{
			name: "Pointer Field Equality Mismatch",
			params: thing.QueryParams{
				Where: "code = ?",
				Args:  []interface{}{"DEF"},
			},
			expected: false,
		},
		{
			name: "Pointer Field Equality Match (Nil Arg)",
			params: thing.QueryParams{
				Where: "code = ?",
				Args:  []interface{}{nil},
			},
			expected: false, // model.Code is not nil
		},
		{
			name: "Pointer String Field LIKE Match",
			params: thing.QueryParams{
				Where: "code LIKE ?",
				Args:  []interface{}{"AB%"},
			},
			expected: true,
		},
		{
			name: "Pointer String Field NOT LIKE Mismatch",
			params: thing.QueryParams{
				Where: "code NOT LIKE ?",
				Args:  []interface{}{"AB%"},
			},
			expected: false,
		},
		// --- Add tests for !=, <>, NOT LIKE, NOT IN ---
		{
			name: "Not Equal (!=) Match",
			params: thing.QueryParams{
				Where: "status != ?",
				Args:  []interface{}{2},
			},
			expected: true,
		},
		{
			name: "Not Equal (!=) Mismatch",
			params: thing.QueryParams{
				Where: "status != ?",
				Args:  []interface{}{1},
			},
			expected: false,
		},
		{
			name: "Not Equal (<>) Match String",
			params: thing.QueryParams{
				Where: "name <> ?",
				Args:  []interface{}{"Wrong Name"},
			},
			expected: true,
		},
		{
			name: "Not Equal (<>) Mismatch String",
			params: thing.QueryParams{
				Where: "name <> ?",
				Args:  []interface{}{"Test Name"},
			},
			expected: false,
		},
		{
			name: "NOT LIKE Match",
			params: thing.QueryParams{
				Where: "name NOT LIKE ?",
				Args:  []interface{}{"Non%"},
			},
			expected: true,
		},
		{
			name: "NOT LIKE Mismatch (End Wildcard)",
			params: thing.QueryParams{
				Where: "name NOT LIKE ?",
				Args:  []interface{}{"Test %"},
			},
			expected: false,
		},
		{
			name: "NOT LIKE Mismatch (Exact)",
			params: thing.QueryParams{
				Where: "name NOT LIKE ?",
				Args:  []interface{}{"Test Name"},
			},
			expected: false,
		},
		{
			name: "NOT LIKE With Non-String Field (Error)",
			params: thing.QueryParams{
				Where: "status NOT LIKE ?",
				Args:  []interface{}{"1%"},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "NOT IN Match Integer",
			params: thing.QueryParams{
				Where: "status NOT IN (?)",
				Args:  []interface{}{[]int{5, 6, 7}},
			},
			expected: true,
		},
		{
			name: "NOT IN Match String",
			params: thing.QueryParams{
				Where: "name NOT IN (?)",
				Args:  []interface{}{[]string{"Another Name", "Wrong Name"}},
			},
			expected: true,
		},
		{
			name: "NOT IN Mismatch",
			params: thing.QueryParams{
				Where: "status NOT IN (?)",
				Args:  []interface{}{[]int{1, 2, 3}},
			},
			expected: false,
		},
		{
			name: "NOT IN Empty Slice Match", // Value is not in empty slice
			params: thing.QueryParams{
				Where: "status NOT IN (?)",
				Args:  []interface{}{[]int{}},
			},
			expected: true,
		},
		{
			name: "NOT IN Invalid Arg Type (Error)",
			params: thing.QueryParams{
				Where: "status NOT IN (?)",
				Args:  []interface{}{123},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "NOT IN Incompatible Slice Type (Error)",
			params: thing.QueryParams{
				Where: "status NOT IN (?)",
				Args:  []interface{}{[]string{"a", "b"}},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Unsupported Operator (!~)",
			params: thing.QueryParams{
				Where: "status !~ ?",
				Args:  []interface{}{5},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Invalid WHERE Clause Format",
			params: thing.QueryParams{
				Where: "status =",
				Args:  []interface{}{},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Mismatched Args/Placeholders",
			params: thing.QueryParams{
				Where: "status = ? AND name = ?",
				Args:  []interface{}{1}, // Only one arg
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Column Not Found",
			params: thing.QueryParams{
				Where: "nonexistent_col = ?",
				Args:  []interface{}{1},
			},
			expected:    false,
			expectError: true,
		},
		{
			name: "Empty WHERE Clause",
			params: thing.QueryParams{
				Where: "",
				Args:  []interface{}{},
			},
			expected: true, // Empty WHERE matches everything
		},
	}

	// Run tests
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Pass the model by pointer as CheckQueryMatch expects an interface{} that can be Elem()'d
			// and pass the required info fields directly
			result, err := cache.CheckQueryMatch(&model, modelInfo.TableName, modelInfo.ColumnToFieldMap, toInternalQueryParams(tt.params))

			if tt.expectError {
				require.Error(t, err, "Expected an error but got none")
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestCheckQueryMatch_NilPointerFieldComparison(t *testing.T) {
	modelInfo, err := schema.GetCachedModelInfo(reflect.TypeOf(MatchTestModel{}))
	require.NoError(t, err)

	model := MatchTestModel{
		Name:   "Nil Code",
		Status: 1,
		Code:   nil,
	}

	tests := []struct {
		name     string
		params   thing.QueryParams
		expected bool
	}{
		{
			name:     "nil pointer equals non-nil value",
			params:   thing.QueryParams{Where: "code = ?", Args: []interface{}{"ABC"}},
			expected: false,
		},
		{
			name:     "nil pointer not equals non-nil value",
			params:   thing.QueryParams{Where: "code != ?", Args: []interface{}{"ABC"}},
			expected: true,
		},
		{
			name:     "nil pointer equals nil",
			params:   thing.QueryParams{Where: "code = ?", Args: []interface{}{nil}},
			expected: true,
		},
		{
			name:     "nil pointer not equals nil",
			params:   thing.QueryParams{Where: "code != ?", Args: []interface{}{nil}},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := cache.CheckQueryMatch(&model, modelInfo.TableName, modelInfo.ColumnToFieldMap, toInternalQueryParams(tt.params))
			require.NoError(t, err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestCheckQueryMatch_NilArgumentsReturnErrorsInsteadOfPanics(t *testing.T) {
	modelInfo, err := schema.GetCachedModelInfo(reflect.TypeOf(MatchTestModel{}))
	require.NoError(t, err)

	model := MatchTestModel{Name: "Nil Args", Status: 1}
	for _, params := range []thing.QueryParams{
		{Where: "status > ?", Args: []interface{}{nil}},
		{Where: "status IN (?)", Args: []interface{}{nil}},
	} {
		t.Run(params.Where, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := cache.CheckQueryMatch(&model, modelInfo.TableName, modelInfo.ColumnToFieldMap, toInternalQueryParams(params))
				require.Error(t, err)
			})
		})
	}
}
