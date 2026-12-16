package worker

// boundedBuffer retains a prefix while consuming all writes. This prevents an
// external renderer's diagnostic output from allocating unbounded memory.
type boundedBuffer struct {
	limit     int
	data      []byte
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - len(b.data)
	if remaining < 0 {
		remaining = 0
	}
	if len(p) > remaining {
		b.truncated = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}
