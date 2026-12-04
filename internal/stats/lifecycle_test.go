package stats

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/denysvitali/llm-proxy/internal/config"
)

func TestEvictionMarkClaim(t *testing.T) {
	var m evictionMark
	if m.claim(0) {
		t.Fatal("zero mark claimed window 0")
	}
	if !m.claim(5) || m != 5 {
		t.Fatalf("claim(5) on fresh mark: %d", m)
	}
	if m.claim(5) {
		t.Fatal("same window claimed twice")
	}
	if !m.claim(6) || m != 6 {
		t.Fatal("next window not claimed")
	}
}

func TestPersistLoopTransitions(t *testing.T) {
	var l persistLoop
	if l.halt() || l.state != persistIdle {
		t.Fatal("halt on idle loop asked for a flush")
	}
	stop, ok := l.begin()
	if !ok || l.state != persistRunning {
		t.Fatal("begin from idle failed")
	}
	if _, again := l.begin(); again {
		t.Fatal("begin twice succeeded")
	}
	if !l.halt() || l.state != persistStopped {
		t.Fatal("halt on running loop")
	}
	select {
	case <-stop:
	default:
		t.Fatal("stop channel not closed")
	}
	if !l.halt() {
		t.Fatal("repeated halt must still flush")
	}
	if persistStopped.String() != "stopped" {
		t.Fatal("persistLoopState String")
	}
}

func TestStatsStorageModeDerivation(t *testing.T) {
	mini := miniredis.RunT(t)
	cases := []struct {
		cfg  config.StatsConfig
		want statsStorageMode
	}{
		{config.StatsConfig{}, storageMetricsOnly},
		{config.StatsConfig{PersistFile: t.TempDir() + "/s.json"}, storageFile},
		{config.StatsConfig{RedisURL: "redis://" + mini.Addr(), PersistFile: "ignored.json"}, storageShared},
		{config.StatsConfig{RedisURL: "invalid://host"}, storageSharedFailed},
	}
	for _, tc := range cases {
		st := newStore(prometheus.NewRegistry(), tc.cfg, nil)
		if got := st.storageMode(); got != tc.want {
			t.Errorf("%+v: mode = %v, want %v", tc.cfg, got, tc.want)
		}
		_ = st.Close()
	}
	if storageSharedFailed.String() != "shared-failed" {
		t.Fatal("statsStorageMode String")
	}
}

func TestRedisLifecycleTransitions(t *testing.T) {
	mini := miniredis.RunT(t)
	r, err := newRedisStats("redis://"+mini.Addr(), "")
	if err != nil {
		t.Fatal(err)
	}
	if r.state != redisReady {
		t.Fatalf("new state = %v", r.state)
	}
	r.startUpdates(func([]byte) {})
	if r.state != redisListening {
		t.Fatalf("after startUpdates = %v", r.state)
	}
	r.close()
	r.close()
	if r.state != redisClosed {
		t.Fatalf("after close = %v", r.state)
	}
	select {
	case <-r.stop:
	default:
		t.Fatal("stop not signalled")
	}
	if r.client.Ping(t.Context()).Err() == nil {
		t.Fatal("client still open")
	}
	if redisClosed.String() != "closed" {
		t.Fatal("redisLifecycle String")
	}
}
