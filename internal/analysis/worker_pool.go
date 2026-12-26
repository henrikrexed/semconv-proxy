package analysis

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/henrikrexed/semconv-proxy/internal/cardinality"
	"github.com/henrikrexed/semconv-proxy/internal/collapse"
	"github.com/henrikrexed/semconv-proxy/internal/dictionary"
	"github.com/henrikrexed/semconv-proxy/internal/metrics"
)

type WorkerPool struct {
	workers   int
	tasks     <-chan *AnalysisTask
	dict      *dictionary.Dictionary
	tracker   *cardinality.Tracker
	extractor *Extractor
	m         *metrics.Metrics
	wg        sync.WaitGroup
	cancel    context.CancelFunc
	processed atomic.Int64

	// collapse is the optional live FD/collapse candidate tracker (ISI-8570).
	// It is observe-only and nil unless enabled, so the hot path pays nothing
	// when the feature is off. collapseSample throttles the (comparatively
	// expensive) re-parse-to-records step to 1 of every N tasks.
	collapse       *collapse.Tracker
	collapseSample int64
	collapseSeen   atomic.Int64
}

func NewWorkerPool(workers int, tasks <-chan *AnalysisTask, dict *dictionary.Dictionary) *WorkerPool {
	return NewWorkerPoolWithMetrics(workers, tasks, dict, nil, nil, nil)
}

func NewWorkerPoolWithMetrics(workers int, tasks <-chan *AnalysisTask, dict *dictionary.Dictionary, tracker *cardinality.Tracker, m *metrics.Metrics, extractor *Extractor) *WorkerPool {
	return &WorkerPool{
		workers:   workers,
		tasks:     tasks,
		dict:      dict,
		tracker:   tracker,
		m:         m,
		extractor: extractor,
	}
}

// SetCollapseTracker enables observe-only FD/collapse candidate tracking on the
// hot path. sample ≥ 1 feeds 1 of every `sample` tasks to the tracker (<1 is
// treated as 1). Passing a nil tracker leaves the feature off. Call before
// Start.
func (wp *WorkerPool) SetCollapseTracker(t *collapse.Tracker, sample int) {
	wp.collapse = t
	if sample < 1 {
		sample = 1
	}
	wp.collapseSample = int64(sample)
}

func (wp *WorkerPool) Start(ctx context.Context) {
	ctx, wp.cancel = context.WithCancel(ctx)
	for i := 0; i < wp.workers; i++ {
		wp.wg.Add(1)
		go wp.work(ctx, i)
	}
}

func (wp *WorkerPool) Stop() {
	if wp.cancel != nil {
		wp.cancel()
	}
	wp.wg.Wait()
}

func (wp *WorkerPool) Processed() int64 {
	return wp.processed.Load()
}

func (wp *WorkerPool) work(ctx context.Context, id int) {
	defer wp.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case task, ok := <-wp.tasks:
			if !ok {
				return
			}
			wp.processTask(task)
			wp.processed.Add(1)
		}
	}
}

func (wp *WorkerPool) processTask(task *AnalysisTask) {
	start := time.Now()

	result, err := wp.extractor.ExtractFromData(string(task.SignalType), task.Data)
	if err != nil {
		slog.Warn("extractor failed", "signal_type", task.SignalType, "error", err)
		return
	}

	now := task.Timestamp
	entries := ToDictionaryEntries(result.DictionaryAttrs, now)

	for i, entry := range entries {
		change := wp.dict.Upsert(entry)
		if wp.m != nil {
			switch change {
			case dictionary.ChangeAdded:
				wp.m.DictionaryAttributesAdded.Inc()
			case dictionary.ChangeTypeModified:
				wp.m.DictionaryAttributesChanged.Inc()
			}
		}
		_ = i
	}

	if wp.tracker != nil {
		for _, attr := range result.CardinalityAttrs {
			if attr.Value != "" {
				wp.tracker.TrackValue(attr.Name, attr.Value)
			}
		}
	}

	// Observe-only FD/collapse tracking. Runs AFTER the cardinality update so
	// the high-card gate reflects this task too. Gated behind task-level
	// sampling because it re-parses the payload into per-record tuples (the
	// per-name extraction above discards co-occurrence, which the FD test
	// needs). Needs the cardinality tracker for the high-card predicate.
	if wp.collapse != nil && wp.tracker != nil {
		if n := wp.collapseSeen.Add(1); wp.collapseSample <= 1 || n%wp.collapseSample == 0 {
			wp.observeCollapse(task)
		}
	}

	if wp.m != nil {
		wp.m.PipelineProcessingTime.WithLabelValues("analysis").Observe(time.Since(start).Seconds())
	}
}
