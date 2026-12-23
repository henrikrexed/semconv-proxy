package drift

import "testing"

func TestEventStoreAddAssignsSequence(t *testing.T) {
	s := NewEventStore(10)
	a := s.Add(Event{Type: EventAttributeAdded})
	b := s.Add(Event{Type: EventTypeChanged})
	if a.Seq != 1 || b.Seq != 2 {
		t.Fatalf("seq = %d,%d, want 1,2", a.Seq, b.Seq)
	}
	if s.LastSeq() != 2 {
		t.Fatalf("LastSeq = %d, want 2", s.LastSeq())
	}
}

func TestEventStoreRingEviction(t *testing.T) {
	s := NewEventStore(3)
	for i := 0; i < 5; i++ {
		s.Add(Event{Type: EventAttributeAdded, Attribute: string(rune('a' + i))})
	}
	got := s.Recent(Query{})
	if len(got) != 3 {
		t.Fatalf("retained = %d, want 3 (capacity)", len(got))
	}
	// newest first: seq 5,4,3
	if got[0].Seq != 5 || got[2].Seq != 3 {
		t.Fatalf("eviction order wrong: got seqs %d..%d", got[0].Seq, got[2].Seq)
	}
	// counts are cumulative, unaffected by eviction
	if c := s.Counts()[string(EventAttributeAdded)]; c != 5 {
		t.Fatalf("cumulative count = %d, want 5", c)
	}
}

func TestEventStoreFilterByType(t *testing.T) {
	s := NewEventStore(10)
	s.Add(Event{Type: EventAttributeAdded})
	s.Add(Event{Type: EventTypeChanged})
	s.Add(Event{Type: EventAttributeAdded})
	got := s.Recent(Query{Type: EventAttributeAdded})
	if len(got) != 2 {
		t.Fatalf("filtered = %d, want 2", len(got))
	}
	for _, e := range got {
		if e.Type != EventAttributeAdded {
			t.Fatalf("unexpected type %q", e.Type)
		}
	}
}

func TestEventStoreSinceSeqAndLimit(t *testing.T) {
	s := NewEventStore(10)
	for i := 0; i < 5; i++ {
		s.Add(Event{Type: EventAttributeAdded})
	}
	got := s.Recent(Query{SinceSeq: 3})
	if len(got) != 2 {
		t.Fatalf("since_seq=3 returned %d, want 2 (seq 4,5)", len(got))
	}
	for _, e := range got {
		if e.Seq <= 3 {
			t.Fatalf("since_seq leaked seq %d", e.Seq)
		}
	}
	if lim := s.Recent(Query{Limit: 2}); len(lim) != 2 {
		t.Fatalf("limit=2 returned %d", len(lim))
	}
}

func TestNewEventStoreDefaultsCapacity(t *testing.T) {
	s := NewEventStore(0)
	if s.cap != 1000 {
		t.Fatalf("default cap = %d, want 1000", s.cap)
	}
}
