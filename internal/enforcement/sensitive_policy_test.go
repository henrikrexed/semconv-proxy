package enforcement

import (
	"strings"
	"testing"

	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

// logsWith builds an OTLP logs payload with one scope and one record per record
// builder, marshaled to proto bytes — the shape SensitivePolicy.Evaluate sees.
func logsWith(records ...func(plog.LogRecord)) []byte {
	logs := plog.NewLogs()
	sl := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty()
	for _, f := range records {
		f(sl.LogRecords().AppendEmpty())
	}
	b, err := plogotlp.NewExportRequestFromLogs(logs).MarshalProto()
	if err != nil {
		panic(err)
	}
	return b
}

func decodeLogs(t *testing.T, data []byte) plog.Logs {
	t.Helper()
	req := plogotlp.NewExportRequest()
	if err := req.UnmarshalProto(data); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return req.Logs()
}

func recordCount(logs plog.Logs) int {
	n := 0
	rls := logs.ResourceLogs()
	for i := 0; i < rls.Len(); i++ {
		sls := rls.At(i).ScopeLogs()
		for j := 0; j < sls.Len(); j++ {
			n += sls.At(j).LogRecords().Len()
		}
	}
	return n
}

func firstBody(logs plog.Logs) string {
	return logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).Body().AsString()
}

func policyWith(t *testing.T, actions map[string]string) *SensitivePolicy {
	t.Helper()
	rules, err := BuildRules(actions, nil)
	if err != nil {
		t.Fatalf("BuildRules: %v", err)
	}
	return NewSensitivePolicy(rules, nil)
}

func TestPolicyRedactsBody(t *testing.T) {
	p := policyWith(t, map[string]string{"pii.email": "redact"})
	data := logsWith(func(lr plog.LogRecord) { lr.Body().SetStr("login from alice@example.com ok") })
	dec := p.Evaluate(SignalLog, nil, data)
	if dec.Verdict != VerdictRedact {
		t.Fatalf("verdict = %q, want redacted", dec.Verdict)
	}
	if dec.Payload == nil {
		t.Fatal("redact verdict must carry a Payload")
	}
	if b := firstBody(decodeLogs(t, dec.Payload)); strings.Contains(b, "@example.com") {
		t.Errorf("redacted body still leaks email: %q", b)
	}
}

func TestPolicyRedactsAttribute(t *testing.T) {
	p := policyWith(t, map[string]string{"pii.email": "redact"})
	data := logsWith(func(lr plog.LogRecord) {
		lr.Body().SetStr("ok")
		lr.Attributes().PutStr("enduser.email", "bob@example.com")
	})
	dec := p.Evaluate(SignalLog, nil, data)
	if dec.Verdict != VerdictRedact {
		t.Fatalf("verdict = %q, want redacted", dec.Verdict)
	}
	rec := decodeLogs(t, dec.Payload).ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	v, _ := rec.Attributes().Get("enduser.email")
	if strings.Contains(v.Str(), "@example.com") {
		t.Errorf("attribute still leaks email: %q", v.Str())
	}
}

func TestPolicyBlockDropsRecordKeepsOthers(t *testing.T) {
	p := policyWith(t, map[string]string{"secret.aws_access_key": "block"})
	data := logsWith(
		func(lr plog.LogRecord) { lr.Body().SetStr("key AKIAIOSFODNN7EXAMPLE leaked") }, // dropped
		func(lr plog.LogRecord) { lr.Body().SetStr("all good here") },                   // kept
	)
	dec := p.Evaluate(SignalLog, nil, data)
	if dec.Verdict != VerdictRedact {
		t.Fatalf("verdict = %q, want redacted (one record dropped, one kept)", dec.Verdict)
	}
	logs := decodeLogs(t, dec.Payload)
	if n := recordCount(logs); n != 1 {
		t.Fatalf("record count = %d, want 1", n)
	}
	if b := firstBody(logs); b != "all good here" {
		t.Errorf("surviving record = %q, want the clean one", b)
	}
}

func TestPolicyBlockAllRecordsDropsSignal(t *testing.T) {
	p := policyWith(t, map[string]string{"secret.aws_access_key": "block"})
	data := logsWith(func(lr plog.LogRecord) { lr.Body().SetStr("AKIAIOSFODNN7EXAMPLE") })
	dec := p.Evaluate(SignalLog, nil, data)
	if dec.Verdict != VerdictDrop {
		t.Fatalf("verdict = %q, want dropped (no records remain)", dec.Verdict)
	}
	if !dec.DropsSignal() {
		t.Error("drop verdict must withhold the signal")
	}
}

func TestPolicyReportOnlyPasses(t *testing.T) {
	// Built-in defaults are all report: a match is counted but nothing is mutated,
	// so the engine forwards the original bytes (Pass).
	p := NewSensitivePolicy(DefaultRules(), nil)
	data := logsWith(func(lr plog.LogRecord) { lr.Body().SetStr("contact alice@example.com") })
	if dec := p.Evaluate(SignalLog, nil, data); dec.Verdict != VerdictPass {
		t.Errorf("verdict = %q, want pass (report-only)", dec.Verdict)
	}
}

func TestPolicyCleanPasses(t *testing.T) {
	p := policyWith(t, map[string]string{"pii.email": "redact"})
	data := logsWith(func(lr plog.LogRecord) { lr.Body().SetStr("user logged in") })
	if dec := p.Evaluate(SignalLog, nil, data); dec.Verdict != VerdictPass {
		t.Errorf("verdict = %q, want pass (no sensitive data)", dec.Verdict)
	}
}

func TestPolicyNonLogSignalPasses(t *testing.T) {
	p := policyWith(t, map[string]string{"pii.email": "redact"})
	data := logsWith(func(lr plog.LogRecord) { lr.Body().SetStr("alice@example.com") })
	for _, sig := range []SignalType{SignalMetric, SignalTrace} {
		if dec := p.Evaluate(sig, nil, data); dec.Verdict != VerdictPass {
			t.Errorf("sig %q: verdict = %q, want pass (v1 scope is logs)", sig, dec.Verdict)
		}
	}
}

func TestPolicyBadPayloadFailsOpen(t *testing.T) {
	p := policyWith(t, map[string]string{"pii.email": "redact"})
	if dec := p.Evaluate(SignalLog, nil, []byte("not-a-proto")); dec.Verdict != VerdictPass {
		t.Errorf("verdict = %q, want pass (fail-open on undecodable payload)", dec.Verdict)
	}
}

func TestBuildRulesValidation(t *testing.T) {
	if _, err := BuildRules(map[string]string{"nope.rule": "redact"}, nil); err == nil {
		t.Error("expected error for unknown rule id in actions")
	}
	if _, err := BuildRules(map[string]string{"pii.email": "nuke"}, nil); err == nil {
		t.Error("expected error for invalid action")
	}
	if _, err := BuildRules(nil, []string{"nope.rule"}); err == nil {
		t.Error("expected error for unknown rule id in disabled")
	}
	rules, err := BuildRules(map[string]string{"pii.email": "redact"}, []string{"token.bearer"})
	if err != nil {
		t.Fatalf("valid overrides errored: %v", err)
	}
	var sawEmail, sawBearer bool
	for _, r := range rules {
		if r.ID == "pii.email" {
			sawEmail = true
			if r.Action != RuleActionRedact {
				t.Errorf("pii.email action = %q, want redact", r.Action)
			}
		}
		if r.ID == "token.bearer" {
			sawBearer = true
			if r.Enabled {
				t.Error("token.bearer should be disabled")
			}
		}
	}
	if !sawEmail || !sawBearer {
		t.Error("expected both overridden rules present")
	}
}
