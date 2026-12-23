package drift

import (
	"log/slog"
	"testing"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// fakeClassifier is a hand-built registry slice so engine tests don't depend on
// the contents of the embedded snapshot.
type fakeClassifier struct {
	items map[string]semconv.Item
}

func (f fakeClassifier) Classify(name, observedType string) (string, semconv.Item, bool) {
	it, ok := f.items[name]
	if !ok {
		return semconv.ClassNotInRegistry, semconv.Item{}, false
	}
	if it.Deprecated != nil {
		return semconv.ClassDeprecated, it, true
	}
	if semconv.TypesConflict(observedType, it.ValueType) {
		return semconv.ClassTypeMismatch, it, true
	}
	return semconv.ClassMatched, it, true
}

func newTestDict(t *testing.T) *dictionary.Dictionary {
	t.Helper()
	d, err := dictionary.New(&dictionary.Config{ShardCount: 8, PerAttrCap: 1000}, slog.Default())
	if err != nil {
		t.Fatalf("dictionary.New: %v", err)
	}
	return d
}

func upsert(d *dictionary.Dictionary, name, typ string, sig dictionary.SignalType) {
	d.Upsert(&dictionary.AttributeEntry{
		Name:        name,
		Type:        typ,
		SignalTypes: []dictionary.SignalType{sig},
		Status:      dictionary.StatusActive,
	})
}

// newEngineWithFake builds an engine whose classifier is the fake. NewEngine is
// called with a nil registry first, then the unexported field is swapped — both
// are in-package so this is allowed and keeps the public constructor honest.
func newEngineWithFake(d *dictionary.Dictionary, f fakeClassifier) *Engine {
	e := NewEngine(d, nil, NewEventStore(100), slog.Default(), nil)
	e.registry = f
	return e
}

func countType(evs []Event, typ EventType) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func TestEngineSeedSuppressesAddedButClassifies(t *testing.T) {
	d := newTestDict(t)
	upsert(d, "http.request.method", "string", dictionary.SignalTypeTrace)
	f := fakeClassifier{items: map[string]semconv.Item{
		"http.request.method": {Key: "attribute:http.request.method", ValueType: "string"},
	}}
	e := newEngineWithFake(d, f)

	sum := e.Scan(time.Now())
	if !sum.Seeded {
		t.Fatal("first scan should be the baseline (Seeded=true)")
	}
	if got := e.store.Recent(Query{Type: EventAttributeAdded}); len(got) != 0 {
		t.Fatalf("baseline emitted %d added events, want 0", len(got))
	}
	entry, ok := d.Get("http.request.method")
	if !ok {
		t.Fatal("entry missing")
	}
	if entry.Classification == nil || *entry.Classification != semconv.ClassMatched {
		t.Fatalf("classification = %v, want %q", entry.Classification, semconv.ClassMatched)
	}
}

func TestEngineEmitsAddedAfterBaseline(t *testing.T) {
	d := newTestDict(t)
	upsert(d, "http.request.method", "string", dictionary.SignalTypeTrace)
	f := fakeClassifier{items: map[string]semconv.Item{
		"http.request.method": {Key: "attribute:http.request.method", ValueType: "string"},
	}}
	e := newEngineWithFake(d, f)
	e.Scan(time.Now()) // baseline

	upsert(d, "custom.unknown.attr", "int", dictionary.SignalTypeMetric)
	e.Scan(time.Now())

	got := e.store.Recent(Query{Type: EventAttributeAdded})
	if len(got) != 1 {
		t.Fatalf("added events = %d, want 1", len(got))
	}
	if got[0].Attribute != "custom.unknown.attr" {
		t.Fatalf("added attr = %q", got[0].Attribute)
	}
	if got[0].Classification != semconv.ClassNotInRegistry {
		t.Fatalf("classification = %q, want %q", got[0].Classification, semconv.ClassNotInRegistry)
	}
}

func TestEngineTypeChanged(t *testing.T) {
	d := newTestDict(t)
	upsert(d, "attr.x", "int", dictionary.SignalTypeMetric)
	e := newEngineWithFake(d, fakeClassifier{items: map[string]semconv.Item{}})
	e.Scan(time.Now()) // baseline

	upsert(d, "attr.x", "string", dictionary.SignalTypeMetric) // observed type flips
	e.Scan(time.Now())

	got := e.store.Recent(Query{Type: EventTypeChanged})
	if len(got) != 1 {
		t.Fatalf("type_changed = %d, want 1", len(got))
	}
	if got[0].PreviousType != "int" || got[0].CurrentType != "string" {
		t.Fatalf("type_changed detail wrong: %s -> %s", got[0].PreviousType, got[0].CurrentType)
	}
}

func TestEngineDeprecated(t *testing.T) {
	d := newTestDict(t)
	f := fakeClassifier{items: map[string]semconv.Item{
		"http.status_code": {
			Key:        "attribute:http.status_code",
			ValueType:  "int",
			Deprecated: &semconv.Deprecation{RenamedTo: "http.response.status_code"},
		},
	}}
	e := newEngineWithFake(d, f)
	e.Scan(time.Now()) // baseline (empty)

	upsert(d, "http.status_code", "int", dictionary.SignalTypeTrace)
	e.Scan(time.Now())

	dep := e.store.Recent(Query{Type: EventDeprecated})
	if len(dep) != 1 {
		t.Fatalf("deprecated = %d, want 1", len(dep))
	}
	if dep[0].RenamedTo != "http.response.status_code" {
		t.Fatalf("renamed_to = %q", dep[0].RenamedTo)
	}
	// the added event should also be present for the same attribute
	if n := len(e.store.Recent(Query{Type: EventAttributeAdded})); n != 1 {
		t.Fatalf("added = %d, want 1", n)
	}
}

func TestEngineNamingVariantEmittedOnceAcrossScans(t *testing.T) {
	d := newTestDict(t)
	upsert(d, "service.name", "string", dictionary.SignalTypeMetric)
	upsert(d, "service_name", "string", dictionary.SignalTypeLog)
	e := newEngineWithFake(d, fakeClassifier{items: map[string]semconv.Item{}})

	e.Scan(time.Now()) // baseline still reports naming variants
	nv := e.store.Recent(Query{Type: EventNamingVariant})
	if len(nv) != 1 {
		t.Fatalf("naming_variant on baseline = %d, want 1", len(nv))
	}
	if len(nv[0].Variants) != 2 {
		t.Fatalf("variants = %v, want 2", nv[0].Variants)
	}

	// Same group on the next scan must not re-emit.
	e.Scan(time.Now())
	if n := len(e.store.Recent(Query{Type: EventNamingVariant})); n != 1 {
		t.Fatalf("naming_variant re-emitted: now %d, want 1", n)
	}

	// A new member of the group changes the signature and re-emits once.
	upsert(d, "serviceName", "string", dictionary.SignalTypeTrace)
	e.Scan(time.Now())
	if n := len(e.store.Recent(Query{Type: EventNamingVariant})); n != 2 {
		t.Fatalf("grown group did not re-emit: %d, want 2", n)
	}
}

func TestEngineNilRegistrySkipsClassification(t *testing.T) {
	d := newTestDict(t)
	upsert(d, "attr.a", "int", dictionary.SignalTypeMetric)
	e := NewEngine(d, nil, NewEventStore(100), slog.Default(), nil)

	e.Scan(time.Now()) // baseline
	entry, _ := d.Get("attr.a")
	if entry.Classification != nil {
		t.Fatalf("classification = %v, want nil without registry", entry.Classification)
	}

	upsert(d, "attr.b", "string", dictionary.SignalTypeMetric)
	e.Scan(time.Now())
	if n := len(e.store.Recent(Query{Type: EventAttributeAdded})); n != 1 {
		t.Fatalf("added without registry = %d, want 1", n)
	}
}

func TestEngineReaddReemitsAdded(t *testing.T) {
	d := newTestDict(t)
	e := newEngineWithFake(d, fakeClassifier{items: map[string]semconv.Item{}})
	e.Scan(time.Now()) // baseline empty

	upsert(d, "ephemeral.attr", "int", dictionary.SignalTypeMetric)
	e.Scan(time.Now())
	if n := len(e.store.Recent(Query{Type: EventAttributeAdded})); n != 1 {
		t.Fatalf("first add = %d, want 1", n)
	}

	d.Delete("ephemeral.attr")
	e.Scan(time.Now()) // prunes prev state

	upsert(d, "ephemeral.attr", "int", dictionary.SignalTypeMetric)
	e.Scan(time.Now())
	if n := len(e.store.Recent(Query{Type: EventAttributeAdded})); n != 2 {
		t.Fatalf("re-add did not re-emit: %d, want 2", n)
	}
}

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"service.name": "servicename",
		"service_name": "servicename",
		"serviceName":  "servicename",
		"http.req-id":  "httpreqid",
	}
	for in, want := range cases {
		if got := normalizeName(in); got != want {
			t.Errorf("normalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEngineScanSummaryEventCount(t *testing.T) {
	d := newTestDict(t)
	e := newEngineWithFake(d, fakeClassifier{items: map[string]semconv.Item{}})
	e.Scan(time.Now())
	upsert(d, "a.b", "int", dictionary.SignalTypeMetric)
	sum := e.Scan(time.Now())
	if sum.Events != 1 || sum.Attributes != 1 {
		t.Fatalf("summary = %+v, want 1 event / 1 attr", sum)
	}
	if countType(e.store.Recent(Query{}), EventAttributeAdded) != 1 {
		t.Fatal("expected one added event in store")
	}
}
