package pty

import "sync"

// RingBuffer is a fixed-size circular byte buffer.
// Concurrency: Write is called only from the PTY read goroutine (single writer).
// Snapshot is called from multiple goroutines concurrently.
// A sync.Mutex guards all access.
type RingBuffer struct {
	buf  []byte
	head int // write position (next byte to overwrite)
	size int // total bytes written so far (capped at len(buf))
	mu   sync.Mutex
}

// NewRingBuffer creates a RingBuffer with the given capacity in bytes.
func NewRingBuffer(capacity int) *RingBuffer {
	return &RingBuffer{buf: make([]byte, capacity)}
}

// Write implements io.Writer. It writes p into the ring buffer, overwriting
// the oldest bytes when the buffer is full. Safe for concurrent use.
func (r *RingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if n >= len(r.buf) {
		// Only the newest len(buf) bytes survive.
		copy(r.buf, p[n-len(r.buf):])
		r.head = 0
		r.size = len(r.buf)
		return n, nil
	}
	c := copy(r.buf[r.head:], p)
	copy(r.buf, p[c:])
	r.head = (r.head + n) % len(r.buf)
	r.size += n
	if r.size > len(r.buf) {
		r.size = len(r.buf)
	}
	return n, nil
}

// Snapshot returns a copy of the current contents in chronological order.
func (r *RingBuffer) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size == 0 {
		return nil
	}
	out := make([]byte, r.size)
	if r.size < len(r.buf) {
		// Buffer not yet full — data starts at index 0
		copy(out, r.buf[:r.size])
	} else {
		// Buffer full — oldest data starts at head
		n := copy(out, r.buf[r.head:])
		copy(out[n:], r.buf[:r.head])
	}
	return out
}

// Reset replaces the buffer contents with p (keeping only the newest bytes
// if p exceeds the capacity).
func (r *RingBuffer) Reset(p []byte) {
	r.mu.Lock()
	r.head = 0
	r.size = 0
	r.mu.Unlock()
	_, _ = r.Write(p)
}
