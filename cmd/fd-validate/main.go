// Command fd-validate runs the ISI-8543 functional-dependency validation
// measurement over a captured telemetry sample and prints the go/no-go report.
//
// It consumes OTLP-JSON export files — exactly what the OpenTelemetry Collector
// `file` exporter writes (one OTLP batch per line). Point a `file` exporter at
// your traces/metrics/logs pipelines for a few minutes, then:
//
//	fd-validate -traces traces.json -metrics metrics.json -logs logs.json
//
// It flattens each span / datapoint / log record into a per-record attribute
// tuple, runs the HLL cardinality-ratio FD test (internal/collapse), and —
// crucially for the gate — computes the incremental collapse set OVER the real
// WS3 per-attribute baseline by running the actual internal/suggest engine on
// the same sample. The "novel vs WS3" count is the number the build gate turns
// on. Advisory only; nothing here enforces anything.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/collapse"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/suggest"

	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func main() {
	var (
		tracesPath  = flag.String("traces", "", "OTLP-JSON traces export file (collector file exporter)")
		metricsPath = flag.String("metrics", "", "OTLP-JSON metrics export file")
		logsPath    = flag.String("logs", "", "OTLP-JSON logs export file")
		threshold   = flag.Int64("threshold", 100, "high-cardinality threshold (min distinct values)")
		minSamples  = flag.Int("min-samples", 200, "min co-present records before a candidate is emitted")
		maxPerScope = flag.Int("max-per-scope", 100, "max high-card candidate attrs per scope")
		tolerance   = flag.Float64("tolerance", 0.05, "relative tolerance band for approximate cardinality equality")
		ws3Thresh   = flag.Int64("ws3-threshold", 1000, "WS3 high-cardinality drop threshold (suggest engine baseline)")
		jsonOut     = flag.Bool("json", false, "emit the full report as JSON")
	)
	flag.Parse()

	if *tracesPath == "" && *metricsPath == "" && *logsPath == "" {
		fmt.Fprintln(os.Stderr, "error: provide at least one of -traces/-metrics/-logs")
		flag.Usage()
		os.Exit(2)
	}

	var records []collapse.Record
	if *tracesPath != "" {
		recs, err := loadTraces(*tracesPath)
		if err != nil {
			fatal("traces", err)
		}
		records = append(records, recs...)
		fmt.Fprintf(os.Stderr, "loaded %d trace records from %s\n", len(recs), *tracesPath)
	}
	if *metricsPath != "" {
		recs, err := loadMetrics(*metricsPath)
		if err != nil {
			fatal("metrics", err)
		}
		records = append(records, recs...)
		fmt.Fprintf(os.Stderr, "loaded %d metric records from %s\n", len(recs), *metricsPath)
	}
	if *logsPath != "" {
		recs, err := loadLogs(*logsPath)
		if err != nil {
			fatal("logs", err)
		}
		records = append(records, recs...)
		fmt.Fprintf(os.Stderr, "loaded %d log records from %s\n", len(recs), *logsPath)
	}

	if len(records) == 0 {
		fmt.Fprintln(os.Stderr, "no records parsed from the sample")
		os.Exit(1)
	}

	ws3Flagged := ws3Baseline(records, *ws3Thresh)

	rep := collapse.Measure(records, collapse.Config{
		HighCardinalityThreshold: *threshold,
		MaxCandidatesPerScope:    *maxPerScope,
		MinSamples:               *minSamples,
		Tolerance:                *tolerance,
	}, ws3Flagged)

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return
	}
	printReport(rep, len(ws3Flagged))
}

// ws3Baseline populates the real cardinality tracker + dictionary from the
// sample and runs the actual suggest engine, returning the set of attributes
// WS3 already recommends dropping. A collapse candidate whose redundant member
// is in this set is NOT incremental — WS3's per-attribute view already removes
// that redundancy.
func ws3Baseline(records []collapse.Record, ws3Thresh int64) map[string]bool {
	tracker := cardinality.NewTracker(1_000_000, 100_000, slog.New(slog.NewTextHandler(io.Discard, nil)))
	seen := map[string]collapse.Scope{}
	for _, r := range records {
		for name, val := range r.Attrs {
			tracker.TrackValue(name, val)
			if _, ok := seen[name]; !ok {
				seen[name] = r.Scope
			}
		}
	}

	dict, err := dictionary.New(&dictionary.Config{ShardCount: 8, GlobalBudget: 1_000_000, PerAttrCap: 100_000},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: dictionary init failed (%v); WS3 baseline empty\n", err)
		return nil
	}
	for name, scope := range seen {
		st := dictionary.SignalTypeTrace
		switch scope.Signal {
		case "metric":
			st = dictionary.SignalTypeMetric
		case "log":
			st = dictionary.SignalTypeLog
		}
		dict.Upsert(&dictionary.AttributeEntry{
			Name:        name,
			Type:        "string",
			SignalTypes: []dictionary.SignalType{st},
			Status:      dictionary.StatusActive,
			Cardinality: tracker.Cardinality(name),
		})
	}

	engine := suggest.NewEngine(dict, nil, tracker, suggest.Config{
		HighCardinalityThreshold: ws3Thresh,
		PerAttrCap:               100_000,
	})
	rep := engine.Suggest(time.Now())

	flagged := map[string]bool{}
	for _, s := range rep.Suggestions {
		if s.Action == suggest.ActionDrop {
			flagged[s.Attribute] = true
		}
	}
	return flagged
}

func printReport(rep collapse.Report, ws3Count int) {
	fmt.Printf("ISI-8543 FD validation measurement\n")
	fmt.Printf("==================================\n")
	fmt.Printf("records scanned        : %d\n", rep.RecordsScanned)
	fmt.Printf("scopes scanned         : %d\n", rep.ScopesScanned)
	fmt.Printf("high-card attrs        : %d\n", rep.HighCardAttrs)
	fmt.Printf("candidate pairs eval'd : %d\n", rep.CandidatePairs)
	fmt.Printf("WS3-flagged-for-drop   : %d\n", ws3Count)
	fmt.Printf("collapsible (FD)       : %d\n", rep.Collapsible)
	fmt.Printf("  of which NOVEL vs WS3: %d   <-- GATE METRIC\n", rep.NovelVsWS3Count)
	fmt.Printf("\ntop candidates:\n")
	n := len(rep.Candidates)
	if n > 25 {
		n = 25
	}
	for _, c := range rep.Candidates[:n] {
		novel := ""
		if c.NovelVsWS3 {
			novel = "  [novel vs WS3]"
		}
		fmt.Printf("  [%s %.2f] %s=%d  %s=%d  joint=%d  drop:%s  (%s/%s, n=%d)%s\n",
			c.Relation, c.Confidence, c.A, c.CardA, c.B, c.CardB, c.CardJoint,
			c.Redundant, c.Scope.Signal, c.Scope.Scope, c.Samples, novel)
	}
	cls := collapse.Clusters(rep)
	fmt.Printf("\ngrouped recommendations (%d cards from %d pairwise candidates):\n", len(cls), rep.Collapsible)
	for _, c := range cls {
		fmt.Printf("  [%s %.2f] keep %s, drop %v  (%s/%s, n=%d)\n",
			c.Kind, c.Confidence, c.Keep, c.Drop, c.Scope.Signal, c.Scope.Scope, c.Samples)
	}
	fmt.Printf("\nverdict: ")
	switch {
	case rep.NovelVsWS3Count == 0:
		fmt.Printf("NO-GO — no collapse candidates beyond the WS3 baseline on this sample.\n")
	case rep.NovelVsWS3Count < 5:
		fmt.Printf("MARGINAL — %d novel candidates; review before committing full-build budget.\n", rep.NovelVsWS3Count)
	default:
		fmt.Printf("GO — %d collapse candidates beyond WS3; non-trivial incremental yield.\n", rep.NovelVsWS3Count)
	}
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "error loading %s: %v\n", what, err)
	os.Exit(1)
}

// load* read newline-delimited OTLP-JSON batches (collector file exporter) and
// accumulate records. A single-object file (no newlines) is also handled.
func loadTraces(path string) ([]collapse.Record, error) {
	u := &ptrace.JSONUnmarshaler{}
	var out []collapse.Record
	err := eachLine(path, func(b []byte) error {
		td, err := u.UnmarshalTraces(b)
		if err != nil {
			return err
		}
		out = append(out, collapse.RecordsFromTraces(td)...)
		return nil
	})
	return out, err
}

func loadMetrics(path string) ([]collapse.Record, error) {
	u := &pmetric.JSONUnmarshaler{}
	var out []collapse.Record
	err := eachLine(path, func(b []byte) error {
		md, err := u.UnmarshalMetrics(b)
		if err != nil {
			return err
		}
		out = append(out, collapse.RecordsFromMetrics(md)...)
		return nil
	})
	return out, err
}

func loadLogs(path string) ([]collapse.Record, error) {
	u := &plog.JSONUnmarshaler{}
	var out []collapse.Record
	err := eachLine(path, func(b []byte) error {
		ld, err := u.UnmarshalLogs(b)
		if err != nil {
			return err
		}
		out = append(out, collapse.RecordsFromLogs(ld)...)
		return nil
	})
	return out, err
}

func eachLine(path string, fn func([]byte) error) error {
	f, err := os.Open(path) // #nosec G304 -- path is an operator-supplied CLI argument for this validation tool
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1024*1024), 64*1024*1024) // allow large batches
	line := 0
	for sc.Scan() {
		line++
		b := sc.Bytes()
		if len(b) == 0 {
			continue
		}
		if err := fn(b); err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
	}
	return sc.Err()
}
