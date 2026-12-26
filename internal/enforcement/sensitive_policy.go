package enforcement

import (
	"fmt"

	"github.com/henrikrexed/semconv-proxy/internal/metrics"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

// sensitivePolicyName is the policy id reported in the enforcement_actions_total
// metric and Decision.Policy.
const sensitivePolicyName = "sensitive-data"

// SensitivePolicy is the WS4b PII/secret/token enforcement policy. It wraps a
// Detector and, for log signals, walks the decoded pdata to redact matched values
// in place or drop records carrying block-level matches, returning the result as
// a VerdictRedact (with a re-marshaled Payload) or VerdictDrop.
//
// It owns its own pdata walk + re-marshal (per the Policy contract) so the
// enforcement Engine stays free of pdata-type coupling. v1 scope is logs — where
// sensitive data overwhelmingly transits, including in free-text record bodies
// the attribute extractor does not surface. Non-log signals Pass; trace/metric
// attribute redaction is a documented follow-up.
type SensitivePolicy struct {
	detector *Detector
	m        *metrics.Metrics
}

// NewSensitivePolicy builds a policy over the given compiled rules. A nil metrics
// pointer is tolerated (detection counting becomes a no-op).
func NewSensitivePolicy(rules []Rule, m *metrics.Metrics) *SensitivePolicy {
	return &SensitivePolicy{detector: NewDetector(rules), m: m}
}

// Name implements Policy.
func (p *SensitivePolicy) Name() string { return sensitivePolicyName }

// scanStats accumulates the outcome of walking one export payload.
type scanStats struct {
	matched          bool // any rule fired anywhere
	redactedValues   int  // string values masked in place
	removedRecords   int  // log records dropped for a block-level match
	remainingRecords int  // records still present after block removal
}

func (s scanStats) mutated() bool { return s.redactedValues > 0 || s.removedRecords > 0 }

// Evaluate implements Policy. attrs is unused here — detection walks the pdata in
// data directly so free-text string bodies (not surfaced as attributes) are
// covered. On any decode/encode error it returns Pass so the Engine forwards the
// original payload unchanged (fail-open).
func (p *SensitivePolicy) Evaluate(sig SignalType, attrs []Attribute, data []byte) Decision {
	if sig != SignalLog {
		return pass()
	}
	req := plogotlp.NewExportRequest()
	if err := req.UnmarshalProto(data); err != nil {
		return pass() // not our data to mangle
	}

	st := p.scanLogs(req.Logs())
	if !st.matched || !st.mutated() {
		// Either nothing matched, or only report-mode rules fired: count via
		// metrics (done during the walk) and forward the original untouched.
		return pass()
	}
	if st.remainingRecords == 0 {
		// Every record was dropped for a block match; nothing left to forward.
		return Decision{
			Verdict: VerdictDrop,
			Policy:  sensitivePolicyName,
			Reason:  fmt.Sprintf("all %d log record(s) carried block-level sensitive data", st.removedRecords),
		}
	}
	out, err := req.MarshalProto()
	if err != nil {
		return pass() // fail-open: never forward a half-built payload
	}
	return Decision{
		Verdict: VerdictRedact,
		Payload: out,
		Policy:  sensitivePolicyName,
		Reason:  fmt.Sprintf("redacted %d value(s), dropped %d record(s)", st.redactedValues, st.removedRecords),
	}
}

// scanLogs walks the log tree, redacting in place and dropping block-matched
// records. Resource- and scope-level attributes are masked (not dropped — a
// block match on a shared attribute cannot surgically remove one record's worth
// of data, and dropping a whole resource's logs is too coarse).
func (p *SensitivePolicy) scanLogs(logs plog.Logs) scanStats {
	var st scanStats
	rls := logs.ResourceLogs()
	for i := 0; i < rls.Len(); i++ {
		rl := rls.At(i)
		p.scanSharedAttrs(rl.Resource().Attributes(), &st)
		sls := rl.ScopeLogs()
		for j := 0; j < sls.Len(); j++ {
			sl := sls.At(j)
			p.scanSharedAttrs(sl.Scope().Attributes(), &st)
			records := sl.LogRecords()
			records.RemoveIf(func(lr plog.LogRecord) bool {
				if p.scanRecord(lr, &st) {
					st.matched = true
					st.removedRecords++
					return true
				}
				return false
			})
			st.remainingRecords += records.Len()
		}
	}
	return st
}

// scanRecord evaluates a record's body and attributes. It returns true when the
// record should be dropped (a block-level match); otherwise it masks redact-level
// matches in place. Detection is counted for every match, including on a record
// that is subsequently dropped, so governance still sees what was present.
func (p *SensitivePolicy) scanRecord(lr plog.LogRecord, st *scanStats) (block bool) {
	type pending struct {
		v   pcommon.Value
		str string
	}
	var redactions []pending

	visit := func(v pcommon.Value) {
		if v.Type() != pcommon.ValueTypeStr {
			return
		}
		res := p.detector.Evaluate(v.Str())
		if !res.Matched() {
			return
		}
		st.matched = true
		p.countDetections(res)
		switch res.Action {
		case RuleActionBlock:
			block = true
		case RuleActionRedact:
			redactions = append(redactions, pending{v, res.Redacted})
		}
	}

	walkValue(lr.Body(), visit)
	walkMap(lr.Attributes(), visit)

	if block {
		return true // record dropped; buffered redactions are irrelevant
	}
	for _, r := range redactions {
		r.v.SetStr(r.str)
		st.redactedValues++
	}
	return false
}

// scanSharedAttrs masks matched values in a resource/scope attribute map. Block
// is not a valid granularity here, so both redact- and block-level matches mask.
func (p *SensitivePolicy) scanSharedAttrs(m pcommon.Map, st *scanStats) {
	walkMap(m, func(v pcommon.Value) {
		if v.Type() != pcommon.ValueTypeStr {
			return
		}
		res := p.detector.Evaluate(v.Str())
		if !res.Matched() {
			return
		}
		st.matched = true
		p.countDetections(res)
		if res.Action != RuleActionReport {
			v.SetStr(res.Redacted)
			st.redactedValues++
		}
	})
}

// countDetections records one detection per sensitivity class seen, labeled with
// the value's strongest action, so dashboards can break down sensitive-data
// findings by class and by what was done about them (observe-mode counts the
// would-be action the same way, since the policy runs in both modes).
func (p *SensitivePolicy) countDetections(res Result) {
	if p.m == nil {
		return
	}
	for _, s := range res.Sensitivities {
		p.m.RecordSensitiveDetection(string(s), string(res.Action))
	}
}

// walkValue recursively visits string leaves of a value (strings directly, and
// the elements of maps and slices), invoking fn on each pcommon.Value so the
// caller can inspect or mutate it in place.
func walkValue(v pcommon.Value, fn func(pcommon.Value)) {
	switch v.Type() {
	case pcommon.ValueTypeStr:
		fn(v)
	case pcommon.ValueTypeMap:
		walkMap(v.Map(), fn)
	case pcommon.ValueTypeSlice:
		s := v.Slice()
		for i := 0; i < s.Len(); i++ {
			walkValue(s.At(i), fn)
		}
	}
}

func walkMap(m pcommon.Map, fn func(pcommon.Value)) {
	m.Range(func(_ string, v pcommon.Value) bool {
		walkValue(v, fn)
		return true
	})
}
