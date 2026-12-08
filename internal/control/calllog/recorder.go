package calllog

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
)

// Sink stores a batch of records. It is called from the recorder's own goroutine, never from a request.
//
// The slice is the sink's to keep: the recorder starts a new one after every flush.
type Sink interface {
	WriteCalls(ctx context.Context, records []Record) error
}

// Config bounds a recorder.
type Config struct {
	// QueueSize is how many records may wait for a flush. A request that finds the queue full drops its record
	// rather than waiting; the default is 2048.
	QueueSize int
	// BatchSize is how many records one flush carries at most; the default is 100.
	BatchSize int
	// FlushEvery is the longest a record waits in a partial batch; the default is 2s.
	FlushEvery time.Duration
	// WriteTimeout bounds one flush, including the final one at shutdown; the default is 5s.
	WriteTimeout time.Duration
	// Name labels the recorder's log lines ("control", "gateway").
	Name string
}

// Recorder takes records from requests and writes them in batches on its own goroutine.
//
// The request path does one non-blocking channel send. Everything that can be slow — the database round trip, or
// for the gateway the HTTP call to the control plane — happens on `Run`'s goroutine, so a slow or failed write
// costs log rows, never request latency. The queue is bounded, so a write outage costs a bounded amount of memory
// and the excess is counted and dropped. The log is operational detail; losing some of it during an outage is
// the right trade against making a request wait.
type Recorder struct {
	sink    Sink
	queue   chan Record
	cfg     Config
	written atomic.Int64
	dropped atomic.Int64
	failed  atomic.Int64
	// reportedDrops is how many drops have been logged, so each tick logs only the new ones.
	reportedDrops int64
}

// NewRecorder builds a recorder over a sink.
func NewRecorder(sink Sink, cfg Config) (*Recorder, error) {
	if sink == nil {
		return nil, errors.New("the call recorder requires a sink")
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 2048
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushEvery <= 0 {
		cfg.FlushEvery = 2 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	if cfg.Name == "" {
		cfg.Name = "calls"
	}
	return &Recorder{sink: sink, queue: make(chan Record, cfg.QueueSize), cfg: cfg}, nil
}

// Offer queues a record without blocking. It reports false when the queue was full and the record was dropped.
//
// It is safe to call after `Run` has returned: the channel is never closed, so a request that finishes during
// shutdown fills the queue and is dropped rather than panicking on a closed channel.
func (r *Recorder) Offer(record Record) bool {
	if r == nil {
		return false
	}
	select {
	case r.queue <- record:
		return true
	default:
		r.dropped.Add(1)
		return false
	}
}

// Stats reports how many records were written, dropped because the queue was full, and lost to a failed write.
func (r *Recorder) Stats() (written, dropped, failed int64) {
	return r.written.Load(), r.dropped.Load(), r.failed.Load()
}

// Run flushes batches until ctx is cancelled, then writes what is still queued and returns.
//
// The return is the exit path a composition root joins on. The final flush runs under its own bounded context
// (WriteTimeout, detached from the cancelled one), so the records queued before shutdown are written unless the
// sink is down, and a sink that hangs cannot hold the process open.
func (r *Recorder) Run(ctx context.Context) {
	ticker := time.NewTicker(r.cfg.FlushEvery)
	defer ticker.Stop()
	batch := make([]Record, 0, r.cfg.BatchSize)
	for {
		select {
		case <-ctx.Done():
			// One deadline for the whole drain, not one per batch: a full queue is many batches, and a sink
			// that hangs must not multiply the shutdown wait by their number.
			drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.WriteTimeout)
			r.drain(drainCtx, batch)
			cancel()
			return
		case record := <-r.queue:
			batch = append(batch, record)
			if len(batch) >= r.cfg.BatchSize {
				r.flush(ctx, batch)
				batch = make([]Record, 0, r.cfg.BatchSize)
			}
		case <-ticker.C:
			if len(batch) > 0 {
				r.flush(ctx, batch)
				batch = make([]Record, 0, r.cfg.BatchSize)
			}
			r.reportDrops()
		}
	}
}

// drain writes the partial batch and everything already queued, without waiting for more.
func (r *Recorder) drain(ctx context.Context, batch []Record) {
	for {
		select {
		case record := <-r.queue:
			batch = append(batch, record)
			if len(batch) >= r.cfg.BatchSize {
				r.flush(ctx, batch)
				batch = make([]Record, 0, r.cfg.BatchSize)
			}
		default:
			if len(batch) > 0 {
				r.flush(ctx, batch)
			}
			r.reportDrops()
			return
		}
	}
}

// flush writes one batch under the write timeout.
func (r *Recorder) flush(ctx context.Context, batch []Record) {
	writeCtx, cancel := context.WithTimeout(ctx, r.cfg.WriteTimeout)
	defer cancel()
	if err := r.sink.WriteCalls(writeCtx, batch); err != nil {
		r.failed.Add(int64(len(batch)))
		// The error is the sink's own (a database or transport error); no record content is in it.
		slog.Warn("writing the call log failed; the batch is dropped", "recorder", r.cfg.Name,
			"records", len(batch), "err", err)
		return
	}
	r.written.Add(int64(len(batch)))
}

// reportDrops logs the records dropped since the last report, once per tick at most.
func (r *Recorder) reportDrops() {
	dropped := r.dropped.Load()
	if dropped > r.reportedDrops {
		slog.Warn("the call log queue was full; records were dropped", "recorder", r.cfg.Name,
			"dropped", dropped-r.reportedDrops)
		r.reportedDrops = dropped
	}
}
