package stats

import (
	"fmt"
	"testing"
	"time"

	"github.com/denysvitali/llm-proxy/internal/config"
	"github.com/prometheus/client_golang/prometheus"
)

func BenchmarkDashboard(b *testing.B) {
	st := newStore(prometheus.NewRegistry(), config.StatsConfig{RetentionDays: 7}, nil)
	now := time.Now()
	for i := range 32 {
		model := fmt.Sprint(i)
		for j := 287; j >= 0; j-- {
			st.RecordAttempt(Attempt{At: now.Add(-time.Duration(j) * 5 * time.Minute), Backend: "mock", Model: model, Status: "200", Success: true, TTFT: 0.25, E2E: 3, Throughput: 45})
		}
	}
	b.Run("Summary", func(b *testing.B) {
		for b.Loop() {
			if len(st.Snapshot()) != 32 {
				b.Fatal("missing rows")
			}
		}
	})
	b.Run("RecordAndSummarize", func(b *testing.B) {
		for b.Loop() {
			st.RecordAttempt(Attempt{At: now, Backend: "mock", Model: "0", Status: "200", Success: true, TTFT: 0.5, E2E: 1, Throughput: 30})
			if len(st.Snapshot()) != 32 {
				b.Fatal("missing rows")
			}
		}
	})
	for _, model := range []string{"", "0"} {
		b.Run("Hourly/model="+model, func(b *testing.B) {
			for b.Loop() {
				if _, err := st.SeriesFor("1h", now, "mock", model); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
