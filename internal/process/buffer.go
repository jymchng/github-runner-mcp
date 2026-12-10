// Package process contains the bounded output buffer used by the registry.
package process

import (
	"io"
	"sync"
)

// limitedBuffer is a thread-safe, size-capped buffer. Writes beyond the cap
// keep the most recent bytes (ring behavior) and set the truncated flag.
type limitedBuffer struct {
	mu    sync.Mutex
	buf   []byte
	max   int64
	trunc bool
}

func newLimitedBuffer(max int64) *limitedBuffer {
	return &limitedBuffer{max: max}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	b.buf = append(b.buf, p...)
	if int64(len(b.buf)) > b.max {
		overflow := int64(len(b.buf)) - b.max
		b.buf = b.buf[overflow:]
		b.trunc = true
	}
	return n, nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func (b *limitedBuffer) truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trunc
}

// compile-time interface check
var _ io.Writer = (*limitedBuffer)(nil)
