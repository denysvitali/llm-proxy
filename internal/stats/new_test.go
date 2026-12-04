package stats

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	"github.com/denysvitali/llm-proxy/internal/config"
)

func quietLogger() logrus.FieldLogger {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return log
}

// New restores the persisted snapshot in file mode.
func TestNewRestoresPersistedSnapshot(t *testing.T) {
	cfg := config.StatsConfig{PersistFile: filepath.Join(t.TempDir(), "stats.json")}
	first := New(Options{Config: cfg, Registry: prometheus.NewRegistry(), Log: quietLogger()})
	recordStatus(first, "a", "m", "200", Usage{Input: 3})
	first.persist() // without a persist interval, nothing flushes on its own
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := New(Options{Config: cfg, Registry: prometheus.NewRegistry(), Log: quietLogger()})
	t.Cleanup(func() { _ = second.Close() })
	if rows := second.Snapshot(); len(rows) != 1 || rows[0].Requests != 1 || rows[0].InputTokens != 3 {
		t.Fatalf("restored rows = %+v", rows)
	}
}

// New relays other replicas' published events to Notify in shared mode, and
// local recordings notify directly.
func TestNewRelaysSharedUpdates(t *testing.T) {
	cfg := config.StatsConfig{RedisURL: "redis://" + miniredis.RunT(t).Addr()}
	events := make(chan []byte, 8)
	reader := New(Options{Config: cfg, Registry: prometheus.NewRegistry(), Log: quietLogger(),
		Notify: func(event []byte) { events <- event }})
	writer := New(Options{Config: cfg, Registry: prometheus.NewRegistry(), Log: quietLogger()})
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })

	deadline := time.After(5 * time.Second)
	for {
		// The subscription is asynchronous; publish until it is observed.
		writer.RecordToolErrors("a", "m", 1)
		select {
		case event := <-events:
			if string(event) != string(updatedEvent) {
				t.Fatalf("relayed event = %s", event)
			}
			return
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatal("shared update was not relayed")
		}
	}
}
