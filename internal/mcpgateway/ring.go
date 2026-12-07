package mcpgateway

import "sync"

// ByteRing keeps the most recent bytes written to it. MCP runtimes use it
// for a container's stderr so a failed start can be reported without
// retaining the whole stream.
type ByteRing struct {
	mu  sync.Mutex
	buf []byte
	max int
}

// NewByteRing limits retained bytes to max.
func NewByteRing(max int) *ByteRing {
	if max <= 0 {
		max = 8 << 10
	}
	return &ByteRing{max: max}
}

func (w *ByteRing) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.max:]...)
	}
	return len(p), nil
}

// Text is the retained bytes.
func (w *ByteRing) Text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}
