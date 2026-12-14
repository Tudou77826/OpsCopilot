package filetransfer

import (
	"context"
	"io"
	"math"
	"sync"
	"time"
)

const (
	progressReportInterval = 200 * time.Millisecond
	speedMinSampleWindow   = 100 * time.Millisecond
	speedEMAAlpha          = 0.3
	fallbackCopyBufSize    = 256 * 1024
)

type concurrentReaderFrom interface {
	ReadFromWithConcurrency(r io.Reader, concurrency int) (int64, error)
}

type progressTracker struct {
	mu           sync.Mutex
	total        int64
	done         int64
	started      time.Time
	lastReport   time.Time
	lastBytes    int64
	emaSpeed     float64
	hasEMA       bool
	progressFunc func(Progress)
}

func newProgressTracker(total int64, progress func(Progress)) *progressTracker {
	now := time.Now()
	return &progressTracker{
		total:        total,
		started:      now,
		lastReport:   now,
		progressFunc: progress,
	}
}

func (pt *progressTracker) add(n int64) {
	if n <= 0 {
		return
	}
	pt.mu.Lock()
	pt.done += n
	if pt.progressFunc == nil {
		pt.mu.Unlock()
		return
	}
	now := time.Now()
	if now.Sub(pt.lastReport) < progressReportInterval {
		pt.mu.Unlock()
		return
	}
	p := pt.snapshotLocked(now, false)
	fn := pt.progressFunc
	pt.mu.Unlock()
	fn(p)
}

func (pt *progressTracker) finish() {
	pt.mu.Lock()
	if pt.progressFunc == nil {
		pt.mu.Unlock()
		return
	}
	p := pt.snapshotLocked(time.Now(), true)
	fn := pt.progressFunc
	pt.mu.Unlock()
	fn(p)
}

func (pt *progressTracker) snapshotLocked(now time.Time, final bool) Progress {
	elapsed := now.Sub(pt.lastReport)
	delta := pt.done - pt.lastBytes

	if elapsed >= speedMinSampleWindow {
		instant := float64(delta) / elapsed.Seconds()
		if !pt.hasEMA {
			pt.emaSpeed = instant
			pt.hasEMA = true
		} else {
			pt.emaSpeed = speedEMAAlpha*instant + (1-speedEMAAlpha)*pt.emaSpeed
		}
		pt.lastReport = now
		pt.lastBytes = pt.done
	} else if final && !pt.hasEMA && pt.done > 0 {
		if totalElapsed := now.Sub(pt.started).Seconds(); totalElapsed > 0 {
			pt.emaSpeed = float64(pt.done) / totalElapsed
			pt.hasEMA = true
		}
	}

	speed := int64(math.Round(pt.emaSpeed))
	if speed < 0 {
		speed = 0
	}
	return Progress{
		BytesDone:  pt.done,
		BytesTotal: pt.total,
		SpeedBps:   speed,
	}
}

type trackingReader struct {
	ctx     context.Context
	r       io.Reader
	tracker *progressTracker
}

func (tr *trackingReader) Read(p []byte) (int, error) {
	if err := tr.ctx.Err(); err != nil {
		return 0, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
	}
	n, err := tr.r.Read(p)
	if n > 0 {
		tr.tracker.add(int64(n))
	}
	return n, err
}

type trackingWriter struct {
	ctx     context.Context
	w       io.Writer
	tracker *progressTracker
}

func (tw *trackingWriter) Write(p []byte) (int, error) {
	if err := tw.ctx.Err(); err != nil {
		return 0, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
	}
	n, err := tw.w.Write(p)
	if n > 0 {
		tw.tracker.add(int64(n))
	}
	return n, err
}

// CopyWithProgress copies from src to dst with cancellation and EMA-smoothed progress reporting.
// When dst or src is an *sftp.File, it uses ReadFromWithConcurrency / WriteTo so pkg/sftp's
// 64-request concurrent pipeline stays saturated instead of degrading to stop-and-wait reads/writes.
func CopyWithProgress(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(Progress)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
	}

	tracker := newProgressTracker(total, progress)

	// Fast path 1: SFTP upload (*sftp.File implements ReadFromWithConcurrency).
	if rf, ok := dst.(concurrentReaderFrom); ok {
		n, err := rf.ReadFromWithConcurrency(&trackingReader{ctx: ctx, r: src, tracker: tracker}, 0)
		if err != nil {
			if ctx.Err() != nil {
				return n, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
			}
			return n, toTransferError(err)
		}
		tracker.finish()
		return n, nil
	}

	// Fast path 2: SFTP download (*sftp.File implements io.WriterTo with concurrent reads).
	if wt, ok := src.(io.WriterTo); ok {
		n, err := wt.WriteTo(&trackingWriter{ctx: ctx, w: dst, tracker: tracker})
		if err != nil {
			if ctx.Err() != nil {
				return n, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
			}
			return n, toTransferError(err)
		}
		tracker.finish()
		return n, nil
	}

	// Generic fallback (e.g. SCPTransport).
	buf := make([]byte, fallbackCopyBufSize)
	var done int64
	for {
		select {
		case <-ctx.Done():
			return done, &TransferError{Code: ErrorCodeUnknown, Message: "传输已取消"}
		default:
		}

		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			if nw > 0 {
				done += int64(nw)
				tracker.add(int64(nw))
			}
			if ew != nil {
				return done, toTransferError(ew)
			}
			if nr != nw {
				return done, &TransferError{Code: ErrorCodeUnknown, Message: "写入不完整"}
			}
		}
		if er != nil {
			if er == io.EOF {
				tracker.finish()
				return done, nil
			}
			return done, toTransferError(er)
		}
	}
}

func copyWithProgress(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(Progress)) (int64, error) {
	return CopyWithProgress(ctx, dst, src, total, progress)
}
