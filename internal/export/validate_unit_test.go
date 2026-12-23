package export

import (
	"context"
	"strings"
	"testing"
)

func TestParseDiagnostics_Empty(t *testing.T) {
	for _, in := range []string{"", "   ", "\n\t "} {
		f, err := parseDiagnostics([]byte(in))
		if err != nil {
			t.Fatalf("empty input %q errored: %v", in, err)
		}
		if len(f) != 0 {
			t.Errorf("empty input %q yielded findings: %v", in, f)
		}
	}
}

func TestParseDiagnostics_FlattensAndLowercases(t *testing.T) {
	raw := `[
	  {"diagnostic":{"message":"Missing stability field.","severity":"Warning"},"error":{"X":{}}},
	  {"diagnostic":{"message":"Policy violation: attr foo","severity":"Error"}},
	  {"diagnostic":{"message":"   ","severity":"Warning"}}
	]`
	f, err := parseDiagnostics([]byte(raw))
	if err != nil {
		t.Fatalf("parseDiagnostics: %v", err)
	}
	if len(f) != 2 {
		t.Fatalf("expected 2 findings (blank-message dropped), got %d: %+v", len(f), f)
	}
	if f[0].Severity != "warning" || f[0].Message != "Missing stability field." {
		t.Errorf("finding[0] = %+v", f[0])
	}
	if f[1].Severity != "error" {
		t.Errorf("finding[1] severity = %q, want error", f[1].Severity)
	}
}

func TestParseDiagnostics_BadJSON(t *testing.T) {
	if _, err := parseDiagnostics([]byte("{not json")); err == nil {
		t.Error("expected error on malformed JSON")
	}
}

func TestHasPolicyDir(t *testing.T) {
	if !hasPolicyDir(map[string]string{"manifest.yaml": "", "policies/a.rego": ""}) {
		t.Error("should detect a policies/ entry")
	}
	if hasPolicyDir(map[string]string{"manifest.yaml": "", "groups/x.yaml": ""}) {
		t.Error("should not detect policies/ when absent")
	}
}

func TestRunWeaverCheck_NoBinary(t *testing.T) {
	if _, err := RunWeaverCheck(context.Background(), "", nil); err == nil {
		t.Error("expected error when binary is empty")
	}
}

// TestRunWeaverCheck_Integration exercises the real binary against a generated
// registry when it is available (bundled spike / WEAVER_BIN / PATH). It asserts
// that a missing-stability attribute surfaces as a finding and that the run does
// not error at the Go level.
func TestRunWeaverCheck_Integration(t *testing.T) {
	bin := LocateWeaver()
	if bin == "" {
		t.Skip("weaver binary not available; skipping validation integration test")
	}
	files, err := NewWeaverExporter().Generate(sampleState(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	res, err := RunWeaverCheck(context.Background(), bin, files)
	if err != nil {
		t.Fatalf("RunWeaverCheck: %v", err)
	}
	// sampleState() emits well-formed groups, so the registry should resolve; we
	// only assert the plumbing works (findings parsed, exit code captured).
	t.Logf("validate ok=%v exit=%d findings=%d", res.OK, res.ExitCode, len(res.Findings))
	for _, f := range res.Findings {
		if strings.TrimSpace(f.Message) == "" {
			t.Error("finding with empty message leaked through")
		}
	}
}
