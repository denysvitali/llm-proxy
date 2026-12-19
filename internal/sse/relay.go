package sse

import "io"

// relayBufferSize is the read size used when relaying an upstream
// body verbatim; each read is flushed, bounding SSE event latency.
const relayBufferSize = 32 << 10

// Relay relays bytes verbatim and flushes each read while a bounded decoder
// inspects complete frames for completion. Client write failures stop immediately.
// Relay keeps forwarding after a terminal event. The return values report
// bytes written, whether done matched, and the final error (including EOF).
func Relay(w io.Writer, flush func(), body io.Reader, done func(Event) bool) (relayed int64, complete bool, err error) {
	buffer := make([]byte, relayBufferSize)
	decoder := NewDecoder(func(event Event) (bool, error) {
		if done != nil && done(event) {
			complete = true
		}
		return complete, nil
	})
	for {
		read, readErr := body.Read(buffer)
		if read > 0 {
			written, writeErr := w.Write(buffer[:read])
			relayed += int64(written)
			if writeErr == nil && written < read {
				writeErr = io.ErrShortWrite
			}
			if writeErr != nil {
				return relayed, complete, writeErr
			}
			if flush != nil {
				flush()
			}
			if _, decodeErr := decoder.Feed(buffer[:read]); decodeErr != nil {
				return relayed, complete, decodeErr
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				if _, endErr := decoder.End(); endErr != nil {
					return relayed, complete, endErr
				}
			}
			return relayed, complete, readErr
		}
	}
}
