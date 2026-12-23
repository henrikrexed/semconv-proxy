package semconv

import "strings"

// Classification buckets for an observed attribute cross-referenced against the
// embedded official registry. Every observed attribute resolves to exactly one,
// evaluated in priority order: a name miss wins over everything, then
// deprecation, then a type mismatch, otherwise it matched cleanly.
const (
	ClassMatched       = "matched"
	ClassTypeMismatch  = "type-mismatch"
	ClassDeprecated    = "deprecated"
	ClassNotInRegistry = "not-in-registry"
)

// Classify cross-references an observed attribute name and its wire type against
// the registry. It returns the classification bucket, the matched registry item
// (zero value when not found) and whether a registry match was found.
//
// This is the single source of truth for attribute classification, shared by the
// on-demand compare endpoint and the stateful drift engine so both agree on what
// a given attribute's standing is.
func (r *Registry) Classify(name, observedType string) (string, Item, bool) {
	item, ok := r.Get("attribute:" + name)
	if !ok {
		return ClassNotInRegistry, Item{}, false
	}
	if item.Deprecated != nil {
		return ClassDeprecated, item, true
	}
	if TypesConflict(observedType, item.ValueType) {
		return ClassTypeMismatch, item, true
	}
	return ClassMatched, item, true
}

// TypesConflict reports whether an observed scalar type contradicts the
// registry's declared value type. It is deliberately conservative: a conflict is
// only reported when both sides resolve to a known, differing scalar.
// Indeterminate types (empty, enum without a scalar mapping, maps, slices,
// templates) never produce a mismatch, so we don't cry wolf on shapes we can't
// reliably compare.
func TypesConflict(telemetry, registry string) bool {
	t := canonicalScalar(telemetry)
	r := canonicalScalar(registry)
	if t == "" || r == "" {
		return false
	}
	return t != r
}

// canonicalScalar maps both telemetry- and registry-side type labels onto a
// shared scalar vocabulary, returning "" for anything not confidently scalar.
func canonicalScalar(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	t = strings.TrimSuffix(t, "[]") // compare arrays by element type
	switch t {
	case "string", "enum": // enum members are strings on the wire
		return "string"
	case "int":
		return "int"
	case "double":
		return "double"
	case "bool", "boolean":
		return "bool"
	default:
		return ""
	}
}
