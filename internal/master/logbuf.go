package master

import (
	"sync"

	"cshare/internal/proto"
)

// LogEntry is one captured master log line shown on the dashboard.
type LogEntry struct {
	Seq  int64  `json:"seq"`
	Time int64  `json:"time"` // unix milliseconds
	Text string `json:"text"`
}

// logBuffer keeps the most recent master/agent log lines in memory so the
// dashboard can show them (and clear them) no matter where the process was
// started or where its stdout is redirected.
type logBuffer struct {
	mu      sync.Mutex
	cap     int
	gen     int64 // bumped on clear so clients know to drop what they cached
	seq     int64 // monotonic entry id, never reset
	entries []LogEntry
}

func newLogBuffer(capacity int) *logBuffer {
	if capacity <= 0 {
		capacity = 1000
	}
	return &logBuffer{cap: capacity}
}

// add appends one line, dropping the oldest entries past capacity.
func (b *logBuffer) add(text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	b.entries = append(b.entries, LogEntry{Seq: b.seq, Time: proto.NowMS(), Text: text})
	if len(b.entries) > b.cap {
		drop := len(b.entries) - b.cap
		copied := make([]LogEntry, len(b.entries)-drop)
		copy(copied, b.entries[drop:])
		b.entries = copied
	}
}

// snapshot returns entries with seq > after together with the current seq and
// clear generation. A nil/empty result is returned as an empty slice.
func (b *logBuffer) snapshot(after int64) (entries []LogEntry, seq, gen int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries = make([]LogEntry, 0, 16)
	for _, e := range b.entries {
		if e.Seq > after {
			entries = append(entries, e)
		}
	}
	return entries, b.seq, b.gen
}

// clear drops every stored record. seq keeps increasing so new entries never
// collide with ids a client may still remember; gen lets clients reset.
func (b *logBuffer) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = nil
	b.gen++
}

func (b *logBuffer) capacity() int { return b.cap }
