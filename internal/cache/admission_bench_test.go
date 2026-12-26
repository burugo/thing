package cache

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/burugo/thing/internal/types"
)

func BenchmarkQueryAdmission_SameTemplateParallel(b *testing.B) {
	ctrl := NewQueryAdmissionController()
	var seq atomic.Int64
	params := types.QueryParams{Where: "id < ?", Args: []interface{}{100}, Order: "id ASC"}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			key := fmt.Sprintf("list:users:same:%d", n%4096)
			_ = ctrl.ShouldAdmit("users", "list", key, params)
		}
	})
}

func BenchmarkQueryAdmission_DistinctTemplatesParallel(b *testing.B) {
	ctrl := NewQueryAdmissionController()
	var seq atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			tmplID := n % 1024
			params := types.QueryParams{
				Where: fmt.Sprintf("col_%d = ?", tmplID),
				Args:  []interface{}{n},
			}
			key := fmt.Sprintf("list:users:d:%d", n)
			_ = ctrl.ShouldAdmit("users", "list", key, params)
		}
	})
}

func BenchmarkQueryAdmission_TemplateChurnAboveCapParallel(b *testing.B) {
	ctrl := NewQueryAdmissionController()
	var seq atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			params := types.QueryParams{
				Where: fmt.Sprintf("churn_%d = ?", n),
				Args:  []interface{}{n},
			}
			key := fmt.Sprintf("list:users:c:%d", n)
			_ = ctrl.ShouldAdmit("users", "list", key, params)
		}
	})
}
