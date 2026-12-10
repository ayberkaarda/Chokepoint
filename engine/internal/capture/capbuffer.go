package capture

import "sync"

// CapBuffer is an io.Writer that keeps the first Limit bytes written to it
// and counts all of them, so a streamed body can be teed into a capture
// without unbounded memory. Writes never fail. The zero value keeps
// nothing; use NewCapBuffer.
//
// A CapBuffer is safe for concurrent use. Seal stops it: later writes are
// ignored, so a reader can take a consistent snapshot while a writer (such as
// an HTTP transport still sending a request body) may go on writing.
type CapBuffer struct {
	mu     sync.Mutex
	limit  int
	buf    []byte
	total  int64
	sealed bool
}

// NewCapBuffer returns a CapBuffer that keeps up to limit bytes. A negative
// limit is treated as zero.
func NewCapBuffer(limit int) *CapBuffer {
	return &CapBuffer{limit: max(limit, 0)}
}

// Write keeps what still fits under the limit and always reports len(p).
func (b *CapBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sealed {
		return n, nil
	}
	b.total += int64(n)
	if room := b.limit - len(b.buf); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		if b.buf == nil {
			// Start small: most bodies are far below the limit.
			b.buf = make([]byte, 0, min(b.limit, max(len(p), 512)))
		}
		b.buf = append(b.buf, p...)
	}
	return n, nil
}

// Grow reserves room for n more bytes (never beyond the limit), so a body
// of known length is copied into one allocation.
func (b *CapBuffer) Grow(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n = min(n, b.limit-len(b.buf))
	if n > 0 && cap(b.buf)-len(b.buf) < n {
		nb := make([]byte, len(b.buf), len(b.buf)+n)
		copy(nb, b.buf)
		b.buf = nb
	}
}

// Bytes returns the kept bytes. Later writes may append to the slice's
// backing array but never change the bytes already returned.
func (b *CapBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf
}

// Total returns how many bytes were written, kept or not.
func (b *CapBuffer) Total() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

// Truncated reports whether more bytes were written than kept.
func (b *CapBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total > int64(len(b.buf))
}

// Seal makes later writes no-ops and returns a consistent snapshot: the kept
// bytes, the total written and whether bytes were dropped. The returned
// slice is never modified afterwards.
func (b *CapBuffer) Seal() (kept []byte, total int64, truncated bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sealed = true
	return b.buf, b.total, b.total > int64(len(b.buf))
}

// Reset forgets everything written and unseals the buffer, keeping the
// limit. It does not reuse the old memory, so slices returned by Bytes or
// Seal stay valid.
func (b *CapBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = nil
	b.total = 0
	b.sealed = false
}
