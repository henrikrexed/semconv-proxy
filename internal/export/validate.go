package export

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// WeaverBinEnv names the environment variable that pins the weaver binary used by
// the in-proxy validation loop. The loop is gated: when no binary is resolvable
// the caller surfaces a 503 rather than failing the request (design §6 —
// validation ships behind a flag so the MVP is not blocked on binary packaging).
const WeaverBinEnv = "WEAVER_BIN"

// LocateWeaver resolves the weaver binary for the validation loop, in order of
// precedence: the WEAVER_BIN env var, a `weaver` on PATH, then the bundled
// `.spike-weaver/bin/weaver` discovered by walking up from the current directory
// (dev/test convenience). It returns "" when none is available, which the caller
// treats as "validation gated off".
func LocateWeaver() string {
	if p := strings.TrimSpace(os.Getenv(WeaverBinEnv)); p != "" {
		// WEAVER_BIN is an operator-set deployment env var (not end-user input), so
		// stat-ing the configured path is intentional and trusted. The suppression is
		// unscoped because gosec labels this taint finding differently across versions
		// (G304 vs G703).
		if info, err := os.Stat(p); err == nil && !info.IsDir() { // #nosec -- operator-controlled binary path (WEAVER_BIN)
			return p
		}
	}
	if p, err := exec.LookPath("weaver"); err == nil {
		return p
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		candidate := filepath.Join(dir, ".spike-weaver", "bin", "weaver")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// ValidationFinding is one diagnostic weaver emitted (resolution warning, policy
// violation, etc.), flattened to the fields the GUI renders.
type ValidationFinding struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// ValidationResult is the outcome of a `weaver registry check` run over a
// generated registry.
type ValidationResult struct {
	// OK is true when weaver exited 0 (no errors or policy violations).
	OK       bool                `json:"ok"`
	ExitCode int                 `json:"exit_code"`
	Findings []ValidationFinding `json:"findings"`
}

// weaverDiagnostic is the subset of weaver's `--diagnostic-format json` envelope
// we consume. Each array element wraps a `diagnostic` object; the `error` detail
// is ignored (the human-readable message already carries it).
type weaverDiagnostic struct {
	Diagnostic struct {
		Message  string `json:"message"`
		Severity string `json:"severity"`
	} `json:"diagnostic"`
}

// writeRegistry materializes a generated file set under root, creating parent
// directories. Paths are the slash-separated registry-relative paths produced by
// WeaverExporter.Generate (already sanitized against traversal).
func writeRegistry(root string, files map[string]string) error {
	for path, content := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return fmt.Errorf("export: mkdir for %s: %w", path, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			return fmt.Errorf("export: write %s: %w", path, err)
		}
	}
	return nil
}

// RunWeaverCheck materializes the generated registry to a temp directory and runs
// `weaver registry check` against it, parsing the JSON diagnostics into a
// ValidationResult. When the file set includes a `policies/` directory the rego
// policies are evaluated too (`--policy`). The run is hermetic: generate the file
// set with a nil default dependency so weaver does not clone a remote registry.
//
// A non-zero weaver exit (warnings, violations, resolution errors) is NOT a Go
// error — it is the expected signal that the registry needs work, reflected in
// ValidationResult.OK/ExitCode/Findings. A Go error is returned only for
// infrastructure failures (temp dir, binary missing, unparseable output).
func RunWeaverCheck(ctx context.Context, binary string, files map[string]string) (ValidationResult, error) {
	if binary == "" {
		return ValidationResult{}, fmt.Errorf("export: no weaver binary")
	}

	root, err := os.MkdirTemp("", "semconv-validate-")
	if err != nil {
		return ValidationResult{}, fmt.Errorf("export: temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(root) }()

	if err := writeRegistry(root, files); err != nil {
		return ValidationResult{}, err
	}

	args := []string{"registry", "check", "-r", root, "--diagnostic-format", "json", "--diagnostic-stdout"}
	if hasPolicyDir(files) {
		args = append(args, "--policy", filepath.Join(root, "policies"))
	}

	// binary is resolved by LocateWeaver from operator-controlled config (WEAVER_BIN
	// / PATH / bundled path), never from request input; args are fixed flags plus the
	// server-owned temp dir. The subprocess is therefore not attacker-controllable.
	cmd := exec.CommandContext(ctx, binary, args...) // #nosec G204 -- operator-resolved binary, server-owned args
	// Keep the run offline/hermetic — no git clone of a remote dependency into the
	// weaver cache. A missing HOME would make weaver fall back oddly, so pin it to
	// the temp root.
	cmd.Env = append(os.Environ(), "HOME="+root)
	out, runErr := cmd.Output()

	res := ValidationResult{}
	if ee, ok := runErr.(*exec.ExitError); ok {
		res.ExitCode = ee.ExitCode()
	} else if runErr != nil {
		return ValidationResult{}, fmt.Errorf("export: run weaver: %w", runErr)
	}
	res.OK = res.ExitCode == 0

	findings, perr := parseDiagnostics(out)
	if perr != nil {
		return ValidationResult{}, perr
	}
	res.Findings = findings
	return res, nil
}

func hasPolicyDir(files map[string]string) bool {
	for p := range files {
		if strings.HasPrefix(p, "policies/") {
			return true
		}
	}
	return false
}

// parseDiagnostics decodes weaver's JSON diagnostic array into findings. Empty or
// whitespace-only output (a clean registry) yields no findings and no error.
func parseDiagnostics(out []byte) ([]ValidationFinding, error) {
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return nil, nil
	}
	var raw []weaverDiagnostic
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return nil, fmt.Errorf("export: parse weaver diagnostics: %w", err)
	}
	findings := make([]ValidationFinding, 0, len(raw))
	for _, d := range raw {
		msg := strings.TrimSpace(d.Diagnostic.Message)
		if msg == "" {
			continue
		}
		findings = append(findings, ValidationFinding{
			Severity: strings.ToLower(d.Diagnostic.Severity),
			Message:  msg,
		})
	}
	return findings, nil
}
