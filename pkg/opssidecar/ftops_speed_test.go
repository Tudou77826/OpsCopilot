package opssidecar

import (
	"testing"
	"time"

	"opscopilot/pkg/filetransfer"
)

func TestThrottledProgress_PreservesReportedSpeedWithoutBitwiseCorruption(t *testing.T) {
	var emitted []map[string]any
	hub := &ftHub{
		emit: func(event string, params any) {
			if event == EventTransferProgress {
				if payload, ok := params.(map[string]any); ok {
					emitted = append(emitted, payload)
				}
			}
		},
	}

	cb := hub.throttledProgress("task-1", "srv-1")
	cb(filetransfer.Progress{BytesDone: 100 * 1024, BytesTotal: 1024 * 1024, SpeedBps: 1_150_000})
	time.Sleep(120 * time.Millisecond)
	cb(filetransfer.Progress{BytesDone: 250 * 1024, BytesTotal: 1024 * 1024, SpeedBps: 1_150_000})

	if len(emitted) != 2 {
		t.Fatalf("expected 2 emitted progress events, got %d", len(emitted))
	}
	if got := emitted[1]["speedBps"]; got != int64(1_150_000) {
		t.Fatalf("second progress speedBps = %v, want exact 1150000 (must not bitwise-OR)", got)
	}

	// Final progress arriving within <100ms must not be dropped.
	cb(filetransfer.Progress{BytesDone: 1024 * 1024, BytesTotal: 1024 * 1024, SpeedBps: 1_200_000})
	if len(emitted) != 3 {
		t.Fatalf("expected final progress event to bypass throttle, got %d events", len(emitted))
	}
}
