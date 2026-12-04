package stats

import (
	"strconv"
	"strings"
)

// Redis hash decoding is independent of transport and uses the same snapshots
// as memory/JSON storage. Keep field names compatible with existing stores:
// bucket:<window>:<counter> and bucket:<window>:<status|ttft|e2e|tps>:<key>.
func redisBuckets(fields map[string]string) map[int64]*bucket {
	buckets := make(map[int64]*bucket)
	for field, value := range fields {
		parts := strings.Split(field, ":")
		if len(parts) < 3 || parts[0] != "bucket" {
			continue
		}
		win, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		b, ok := buckets[win]
		if !ok {
			b = newBucket(win)
			buckets[win] = b
		}
		n := redisUint(value)
		if !b.setCounter(parts[2], n) && len(parts) == 4 {
			b.setKeyed(parts[2], parts[3], n)
		}
	}
	return buckets
}

// setCounter stores one plain bucket counter, reporting whether name is one.
func (b *bucket) setCounter(name string, n uint64) bool {
	var dst *uint64
	switch name {
	case "requests":
		dst = &b.Requests
	case "successes":
		dst = &b.Successes
	case "tokens_in":
		dst = &b.TokensIn
	case "tokens_out":
		dst = &b.TokensOut
	case "cache_read":
		dst = &b.CacheRead
	case "cache_write":
		dst = &b.CacheWrite
	case "tool_calls":
		dst = &b.ToolCalls
	case "tool_errors":
		dst = &b.ToolErrors
	default:
		return false
	}
	*dst = n
	return true
}

// setKeyed stores one keyed bucket field: a non-2xx status count or a
// histogram slot. Unknown kinds and out-of-range slots are ignored.
func (b *bucket) setKeyed(kind, key string, n uint64) {
	var hist []uint64
	switch kind {
	case "status":
		if n == 0 {
			return
		}
		if b.StatusCodes == nil {
			b.StatusCodes = map[string]uint64{}
		}
		b.StatusCodes[key] += n
		return
	case "ttft":
		hist = b.TTFTBuckets
	case "e2e":
		hist = b.E2EBuckets
	case "tps":
		hist = b.ThroughputBuckets
	default:
		return
	}
	if idx, err := strconv.Atoi(key); err == nil && idx >= 0 && idx < len(hist) {
		hist[idx] = n
	}
}

func redisUint(value string) uint64 {
	n, _ := strconv.ParseUint(value, 10, 64)
	return n
}

func decodeRedisModel(fields map[string]string) modelSnapshot {
	buckets := redisBuckets(fields)
	snapshot := modelSnapshot{
		Requests: redisUint(fields["requests"]), Successes: redisUint(fields["successes"]),
		TokensIn: redisUint(fields["tokens_in"]), TokensOut: redisUint(fields["tokens_out"]),
		CacheRead: redisUint(fields["cache_read"]), CacheWrite: redisUint(fields["cache_write"]),
		ToolCalls: redisUint(fields["tool_calls"]), ToolErrors: redisUint(fields["tool_errors"]),
		Statuses: map[string]uint64{}, Buckets: make([]bucket, 0, len(buckets)),
	}
	for field, value := range fields {
		if status, ok := strings.CutPrefix(field, "status:"); ok {
			if n := redisUint(value); n > 0 {
				snapshot.Statuses[status] = n
			}
		}
	}
	for _, b := range buckets {
		snapshot.Buckets = append(snapshot.Buckets, *b)
	}
	return snapshot
}
