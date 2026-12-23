package dictionary

import (
	"log/slog"
	"sync"
	"testing"
)

func TestSetClassification(t *testing.T) {
	d, err := New(&Config{ShardCount: 4, PerAttrCap: 100}, slog.Default())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.Upsert(&AttributeEntry{Name: "http.request.method", Type: "string", Status: StatusActive})

	class := "matched"
	if ok := d.SetClassification("http.request.method", &class); !ok {
		t.Fatal("SetClassification reported missing attribute")
	}
	e, _ := d.Get("http.request.method")
	if e.Classification == nil || *e.Classification != "matched" {
		t.Fatalf("classification = %v, want matched", e.Classification)
	}

	// Classification survives a subsequent ingest upsert of the same attribute.
	d.Upsert(&AttributeEntry{Name: "http.request.method", Type: "string", Status: StatusActive})
	e, _ = d.Get("http.request.method")
	if e.Classification == nil || *e.Classification != "matched" {
		t.Fatalf("classification lost after upsert: %v", e.Classification)
	}

	if ok := d.SetClassification("does.not.exist", &class); ok {
		t.Fatal("SetClassification should report false for missing attribute")
	}
}

// TestSetClassificationConcurrentWithUpsert exercises the drift engine's
// write-back path (SetClassification) racing against the ingest path (Upsert)
// on the same attribute. Run with -race to catch unsynchronized access.
func TestSetClassificationConcurrentWithUpsert(t *testing.T) {
	d, err := New(&Config{ShardCount: 4, PerAttrCap: 100}, slog.Default())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.Upsert(&AttributeEntry{Name: "attr.race", Type: "int", Status: StatusActive})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			d.Upsert(&AttributeEntry{Name: "attr.race", Type: "string", Status: StatusActive})
		}
	}()
	go func() {
		defer wg.Done()
		class := "matched"
		for i := 0; i < 1000; i++ {
			d.SetClassification("attr.race", &class)
		}
	}()
	wg.Wait()
}
