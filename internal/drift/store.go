package drift

import "sync"

// EventStore is a bounded, in-memory ring of the most recent drift events plus
// a monotonic per-type tally that survives ring eviction. It is safe for
// concurrent use: the drift scanner appends while the API reads.
type EventStore struct {
	mu     sync.RWMutex
	buf    []Event
	cap    int
	start  int // index of the oldest event in buf
	size   int
	seq    uint64
	counts map[EventType]uint64
}

// NewEventStore returns a store that retains at most capacity events. A
// non-positive capacity falls back to a sane default.
func NewEventStore(capacity int) *EventStore {
	if capacity <= 0 {
		capacity = 1000
	}
	return &EventStore{
		buf:    make([]Event, capacity),
		cap:    capacity,
		counts: make(map[EventType]uint64),
	}
}

// Add appends one event, assigning it the next sequence number, and returns the
// stored copy (with Seq populated). The oldest event is evicted when full.
func (s *EventStore) Add(ev Event) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(ev)
}

// AddBatch appends events in order, assigning sequential sequence numbers.
func (s *EventStore) AddBatch(evs []Event) {
	if len(evs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range evs {
		s.addLocked(ev)
	}
}

func (s *EventStore) addLocked(ev Event) Event {
	s.seq++
	ev.Seq = s.seq
	s.counts[ev.Type]++
	if s.size < s.cap {
		s.buf[(s.start+s.size)%s.cap] = ev
		s.size++
	} else {
		// full: overwrite oldest and advance start
		s.buf[s.start] = ev
		s.start = (s.start + 1) % s.cap
	}
	return ev
}

// Query describes a read over retained events. Zero-value fields are ignored.
type Query struct {
	Type     EventType // only events of this type (empty = all)
	SinceSeq uint64    // only events with Seq strictly greater than this
	Limit    int       // cap the number returned (newest first); <=0 means no cap
}

// Recent returns retained events matching the query, newest first.
func (s *EventStore) Recent(q Query) []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0, s.size)
	// iterate newest -> oldest
	for i := s.size - 1; i >= 0; i-- {
		ev := s.buf[(s.start+i)%s.cap]
		if q.Type != "" && ev.Type != q.Type {
			continue
		}
		if q.SinceSeq > 0 && ev.Seq <= q.SinceSeq {
			continue
		}
		out = append(out, ev)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// Counts returns the monotonic per-type event tally since process start. These
// are cumulative and unaffected by ring eviction.
func (s *EventStore) Counts() map[string]uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]uint64, len(s.counts))
	for t, c := range s.counts {
		out[string(t)] = c
	}
	return out
}

// LastSeq returns the highest sequence number assigned so far.
func (s *EventStore) LastSeq() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.seq
}
