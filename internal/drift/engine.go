// Package drift turns the proxy's live attribute dictionary into a stateful
// convention-drift engine. On each scan it classifies every observed attribute
// against the embedded semantic-convention registry, writes that classification
// back onto the dictionary entry, and emits drift events when the picture
// changes relative to the established baseline: newly-seen attributes, observed
// type changes, attributes that are deprecated in the registry, and
// cross-service naming variants (the same concept spelled different ways).
//
// It replaces the on-demand compare endpoint's one-shot view with a running
// history, without changing how attributes are captured: extraction remains
// pdata-based and so is unaffected by OTel Arrow, which decodes losslessly to
// pdata before extraction.
package drift

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/semconv"
)

// EventType enumerates the kinds of drift the engine reports.
type EventType string

const (
	// EventAttributeAdded is emitted the first time an attribute appears after
	// the baseline has been established.
	EventAttributeAdded EventType = "attribute_added"
	// EventTypeChanged is emitted when an attribute's observed wire type changes
	// between scans (e.g. int -> string).
	EventTypeChanged EventType = "type_changed"
	// EventDeprecated is emitted when an attribute that is deprecated in the
	// registry is observed for the first time (or transitions into deprecated).
	EventDeprecated EventType = "deprecated"
	// EventNamingVariant is emitted when two or more distinct attribute names
	// collapse to the same normalized concept (cross-service naming drift).
	EventNamingVariant EventType = "naming_variant"
)

// Event is a single drift observation.
type Event struct {
	Seq            uint64                  `json:"seq"`
	Type           EventType               `json:"type"`
	Attribute      string                  `json:"attribute,omitempty"`
	SignalTypes    []dictionary.SignalType `json:"signal_types,omitempty"`
	Detail         string                  `json:"detail"`
	Classification string                  `json:"classification,omitempty"`
	PreviousType   string                  `json:"previous_type,omitempty"`
	CurrentType    string                  `json:"current_type,omitempty"`
	RegistryKey    string                  `json:"registry_key,omitempty"`
	RenamedTo      string                  `json:"renamed_to,omitempty"`
	Variants       []string                `json:"variants,omitempty"`
	DetectedAt     time.Time               `json:"detected_at"`
}

// MetricsHook receives drift telemetry. It is satisfied by *metrics.Metrics but
// kept as an interface so the engine can be tested and run without Prometheus.
type MetricsHook interface {
	RecordDriftEvent(eventType string)
	RecordDriftScan()
}

// classifier is the slice of the semconv registry the engine depends on.
type classifier interface {
	Classify(name, observedType string) (string, semconv.Item, bool)
}

type attrState struct {
	observedType   string
	classification string
}

// Engine holds the per-attribute baseline between scans and the set of
// naming-variant groups already reported, so only genuine changes emit events.
type Engine struct {
	dict     *dictionary.Dictionary
	registry classifier // may be nil when the registry failed to load
	store    *EventStore
	logger   *slog.Logger
	metrics  MetricsHook

	prev            map[string]attrState
	emittedVariants map[string]struct{}
	seeded          bool
}

// NewEngine builds a drift engine over the given dictionary and registry. A nil
// registry is tolerated: classification is skipped but added/type-change and
// naming-variant detection still work. A nil store is created with defaults.
func NewEngine(dict *dictionary.Dictionary, registry *semconv.Registry, store *EventStore, logger *slog.Logger, m MetricsHook) *Engine {
	if store == nil {
		store = NewEventStore(0)
	}
	if logger == nil {
		logger = slog.Default()
	}
	e := &Engine{
		dict:            dict,
		store:           store,
		logger:          logger,
		metrics:         m,
		prev:            make(map[string]attrState),
		emittedVariants: make(map[string]struct{}),
	}
	// Guard against a typed-nil *semconv.Registry being stored in the interface.
	if registry != nil {
		e.registry = registry
	}
	return e
}

// Store exposes the event store for read access (API handler).
func (e *Engine) Store() *EventStore { return e.store }

// ScanSummary reports what a single scan did.
type ScanSummary struct {
	Attributes int
	Events     int
	Seeded     bool
}

// Scan reclassifies the whole dictionary, writes classifications back, and emits
// drift events for changes since the previous scan. The first scan establishes
// the baseline: it classifies and records state but suppresses per-attribute
// added/type/deprecation events (which would otherwise flood on a dictionary
// restored from disk). Cross-service naming variants present at baseline are
// still reported, since those groups are few and are governance-relevant.
func (e *Engine) Scan(now time.Time) ScanSummary {
	entries := e.dict.List(nil)
	baseline := !e.seeded

	var events []Event
	seenNow := make(map[string]struct{}, len(entries))

	for _, entry := range entries {
		seenNow[entry.Name] = struct{}{}

		class, item, found := e.classify(entry)
		prev, existed := e.prev[entry.Name]

		if !baseline {
			if !existed {
				events = append(events, Event{
					Type:           EventAttributeAdded,
					Attribute:      entry.Name,
					SignalTypes:    entry.SignalTypes,
					CurrentType:    entry.Type,
					Classification: class,
					RegistryKey:    registryKey(found, item),
					Detail:         fmt.Sprintf("new attribute %q (%s)", entry.Name, classOrUnknown(class)),
					DetectedAt:     now,
				})
				if found && item.Deprecated != nil {
					events = append(events, e.deprecatedEvent(entry, item, now))
				}
			} else {
				if typeChanged(prev.observedType, entry.Type) {
					events = append(events, Event{
						Type:         EventTypeChanged,
						Attribute:    entry.Name,
						SignalTypes:  entry.SignalTypes,
						PreviousType: prev.observedType,
						CurrentType:  entry.Type,
						Detail:       fmt.Sprintf("type of %q changed %s -> %s", entry.Name, prev.observedType, entry.Type),
						DetectedAt:   now,
					})
				}
				if class != prev.classification && class == semconv.ClassDeprecated && found {
					events = append(events, e.deprecatedEvent(entry, item, now))
				}
			}
		}

		e.prev[entry.Name] = attrState{observedType: entry.Type, classification: class}
	}

	// An attribute that was purged (TTL) and later returns should re-emit as
	// added, so forget state for anything no longer present.
	for name := range e.prev {
		if _, ok := seenNow[name]; !ok {
			delete(e.prev, name)
		}
	}

	events = append(events, e.detectNamingVariants(entries, now)...)

	e.store.AddBatch(events)
	if e.metrics != nil {
		e.metrics.RecordDriftScan()
		for _, ev := range events {
			e.metrics.RecordDriftEvent(string(ev.Type))
		}
	}

	e.seeded = true
	if len(events) > 0 {
		e.logger.Info("drift scan emitted events", "events", len(events), "attributes", len(entries), "baseline", baseline)
	}
	return ScanSummary{Attributes: len(entries), Events: len(events), Seeded: baseline}
}

// classify runs the attribute through the registry (when present) and writes the
// classification back onto the dictionary entry under its shard lock.
func (e *Engine) classify(entry *dictionary.AttributeEntry) (string, semconv.Item, bool) {
	if e.registry == nil {
		return "", semconv.Item{}, false
	}
	class, item, found := e.registry.Classify(entry.Name, entry.Type)
	c := class
	e.dict.SetClassification(entry.Name, &c)
	return class, item, found
}

func (e *Engine) deprecatedEvent(entry *dictionary.AttributeEntry, item semconv.Item, now time.Time) Event {
	detail := fmt.Sprintf("attribute %q is deprecated in the registry", entry.Name)
	renamedTo := ""
	if item.Deprecated != nil {
		if item.Deprecated.RenamedTo != "" {
			renamedTo = item.Deprecated.RenamedTo
			detail = fmt.Sprintf("attribute %q is deprecated; renamed to %q", entry.Name, renamedTo)
		} else if item.Deprecated.Reason != "" {
			detail = fmt.Sprintf("attribute %q is deprecated: %s", entry.Name, item.Deprecated.Reason)
		}
	}
	return Event{
		Type:           EventDeprecated,
		Attribute:      entry.Name,
		SignalTypes:    entry.SignalTypes,
		Classification: semconv.ClassDeprecated,
		RegistryKey:    item.Key,
		RenamedTo:      renamedTo,
		Detail:         detail,
		DetectedAt:     now,
	}
}

// detectNamingVariants groups attribute names by a separator/case-insensitive
// normalized key and emits an event for each group of 2+ distinct names that has
// not been reported before (or whose membership grew). This catches the common
// cross-service drift of the same concept spelled service.name / service_name /
// serviceName.
func (e *Engine) detectNamingVariants(entries []*dictionary.AttributeEntry, now time.Time) []Event {
	groups := make(map[string]map[string]struct{})
	for _, entry := range entries {
		key := normalizeName(entry.Name)
		if key == "" {
			continue
		}
		if groups[key] == nil {
			groups[key] = make(map[string]struct{})
		}
		groups[key][entry.Name] = struct{}{}
	}

	var events []Event
	for _, names := range groups {
		if len(names) < 2 {
			continue
		}
		variants := make([]string, 0, len(names))
		for n := range names {
			variants = append(variants, n)
		}
		sort.Strings(variants)
		sig := strings.Join(variants, "|")
		if _, done := e.emittedVariants[sig]; done {
			continue
		}
		e.emittedVariants[sig] = struct{}{}
		events = append(events, Event{
			Type:       EventNamingVariant,
			Variants:   variants,
			Detail:     fmt.Sprintf("naming variants for one concept: %s", strings.Join(variants, ", ")),
			DetectedAt: now,
		})
	}
	// Keep events deterministic for a given scan.
	sort.Slice(events, func(i, j int) bool {
		return strings.Join(events[i].Variants, "|") < strings.Join(events[j].Variants, "|")
	})
	return events
}

// normalizeName collapses an attribute name to a separator- and case-insensitive
// concept key by removing '.', '_' and '-' and lowercasing. So service.name,
// service_name and serviceName all map to "servicename".
func normalizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range strings.ToLower(name) {
		switch r {
		case '.', '_', '-':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func typeChanged(prev, cur string) bool {
	return prev != "" && cur != "" && prev != cur
}

func registryKey(found bool, item semconv.Item) string {
	if found {
		return item.Key
	}
	return ""
}

func classOrUnknown(class string) string {
	if class == "" {
		return "unclassified"
	}
	return class
}
