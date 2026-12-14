package filetransfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type spyConcurrentWriter struct {
	buf           bytes.Buffer
	usedReadFrom  bool
	concurrencyIn int
}

func (s *spyConcurrentWriter) Write(p []byte) (int, error) {
	return s.buf.Write(p)
}

func (s *spyConcurrentWriter) ReadFromWithConcurrency(r io.Reader, concurrency int) (int64, error) {
	s.usedReadFrom = true
	s.concurrencyIn = concurrency
	return io.Copy(&s.buf, r)
}

type spyWriterToReader struct {
	data        []byte
	usedWriteTo bool
}

func (s *spyWriterToReader) Read(p []byte) (int, error) {
	return 0, io.EOF
}

func (s *spyWriterToReader) WriteTo(w io.Writer) (int64, error) {
	s.usedWriteTo = true
	n, err := w.Write(s.data)
	return int64(n), err
}

func TestCopyWithProgress_UsesConcurrentReaderFrom(t *testing.T) {
	payload := bytes.Repeat([]byte("A"), 256*1024)
	dst := &spyConcurrentWriter{}
	var reports []Progress
	n, err := CopyWithProgress(context.Background(), dst, bytes.NewReader(payload), int64(len(payload)), func(p Progress) {
		reports = append(reports, p)
	})
	if err != nil {
		t.Fatalf("CopyWithProgress: %v", err)
	}
	if !dst.usedReadFrom {
		t.Fatalf("expected CopyWithProgress to use ReadFromWithConcurrency fast path")
	}
	if dst.concurrencyIn != 0 {
		t.Fatalf("expected default concurrency 0, got %d", dst.concurrencyIn)
	}
	if n != int64(len(payload)) || !bytes.Equal(dst.buf.Bytes(), payload) {
		t.Fatalf("payload mismatch: n=%d got=%d", n, dst.buf.Len())
	}
	if len(reports) == 0 || reports[len(reports)-1].BytesDone != int64(len(payload)) {
		t.Fatalf("expected final progress report with BytesDone=%d, got %+v", len(payload), reports)
	}
}

func TestCopyWithProgress_UsesWriterTo(t *testing.T) {
	payload := bytes.Repeat([]byte("B"), 256*1024)
	src := &spyWriterToReader{data: payload}
	var dst bytes.Buffer
	var reports []Progress
	n, err := CopyWithProgress(context.Background(), &dst, src, int64(len(payload)), func(p Progress) {
		reports = append(reports, p)
	})
	if err != nil {
		t.Fatalf("CopyWithProgress: %v", err)
	}
	if !src.usedWriteTo {
		t.Fatalf("expected CopyWithProgress to use io.WriterTo fast path")
	}
	if n != int64(len(payload)) || !bytes.Equal(dst.Bytes(), payload) {
		t.Fatalf("payload mismatch: n=%d got=%d", n, dst.Len())
	}
	if len(reports) == 0 || reports[len(reports)-1].BytesDone != int64(len(payload)) {
		t.Fatalf("expected final progress report with BytesDone=%d, got %+v", len(payload), reports)
	}
}

func TestProgressTracker_EMASmoothsSpikesAndShortFinal(t *testing.T) {
	base := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	pt := &progressTracker{
		total:      10 * 1024 * 1024,
		started:    base,
		lastReport: base,
	}

	// Sample 1: 200ms elapsed, 200KB -> 1 MB/s
	pt.done = 200 * 1024
	p1 := pt.snapshotLocked(base.Add(200*time.Millisecond), false)
	if p1.SpeedBps < 950*1024 || p1.SpeedBps > 1050*1024 {
		t.Fatalf("first sample speed = %d, want ~1MB/s", p1.SpeedBps)
	}

	// Sample 2: sudden 10x spike (2MB in 200ms = 10 MB/s); EMA alpha=0.3 should smooth to ~3.7 MB/s, not 10 MB/s.
	pt.done += 2 * 1024 * 1024
	p2 := pt.snapshotLocked(base.Add(400*time.Millisecond), false)
	if p2.SpeedBps > 4*1024*1024 || p2.SpeedBps < 3*1024*1024 {
		t.Fatalf("smoothed spike speed = %d, want ~3.7MB/s", p2.SpeedBps)
	}

	// Final report only 2ms later with 64KB tail: must keep smoothed speed, not spike to 32 MB/s.
	pt.done += 64 * 1024
	pFinal := pt.snapshotLocked(base.Add(402*time.Millisecond), true)
	if pFinal.SpeedBps != p2.SpeedBps {
		t.Fatalf("short final sample polluted speed: got %d, want %d", pFinal.SpeedBps, p2.SpeedBps)
	}
}

// startDelayedTCPProxy forwards TCP traffic with a fixed one-way latency in each direction
// so RTT ~= 2*oneWay, simulating WAN/bastion links without slowing down concurrent pipelining.
func startDelayedTCPProxy(t *testing.T, targetAddr string, oneWay time.Duration) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn

	forward := func(dst, src net.Conn) {
		defer wg.Done()
		type chunk struct {
			data []byte
			at   time.Time
		}
		ch := make(chan chunk, 256)
		go func() {
			defer close(ch)
			buf := make([]byte, 32*1024)
			for {
				n, err := src.Read(buf)
				if n > 0 {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					ch <- chunk{data: cp, at: time.Now().Add(oneWay)}
				}
				if err != nil {
					return
				}
			}
		}()
		for c := range ch {
			if wait := time.Until(c.at); wait > 0 {
				time.Sleep(wait)
			}
			if _, err := dst.Write(c.data); err != nil {
				return
			}
		}
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", targetAddr)
			if err != nil {
				_ = in.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, in, out)
			mu.Unlock()
			wg.Add(2)
			go forward(out, in)
			go forward(in, out)
		}
	}()

	return ln.Addr().String(), func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}
}

func TestSFTP_ConcurrentPipelineUnder30msRTT(t *testing.T) {
	root := t.TempDir()
	srv := newTestSSHServer(t, testSSHServerOptions{RootDir: root, EnableSFTP: true})
	defer srv.Close()

	// 15ms one-way => ~30ms RTT. Serial 32KB stop-and-wait on 1.5 MiB (48 packets) takes >= 1.44s (~1.05 MB/s).
	// Pipelined SFTP should finish well under 0.9s for both upload and download.
	proxyAddr, closeProxy := startDelayedTCPProxy(t, srv.Addr(), 15*time.Millisecond)
	defer closeProxy()

	client, err := ssh.Dial("tcp", proxyAddr, srv.ClientConfig())
	if err != nil {
		t.Fatalf("ssh dial via proxy: %v", err)
	}
	defer client.Close()

	tr := NewSFTPTransport(client)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const size = 1536 * 1024 // 1.5 MiB
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	localSrc := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(localSrc, payload, 0644); err != nil {
		t.Fatalf("write src: %v", err)
	}

	t0 := time.Now()
	if _, err := tr.Upload(ctx, localSrc, "big.bin", nil); err != nil {
		t.Fatalf("upload: %v", err)
	}
	uploadDur := time.Since(t0)
	uploadMBps := float64(size) / (1024 * 1024) / uploadDur.Seconds()
	t.Logf("30ms RTT upload 1.5MiB: %v (%.2f MB/s)", uploadDur, uploadMBps)
	if uploadDur > 900*time.Millisecond {
		t.Fatalf("upload too slow under 30ms RTT (%v, %.2f MB/s): concurrent write pipeline may not be active", uploadDur, uploadMBps)
	}

	localDst := filepath.Join(t.TempDir(), "big-out.bin")
	t1 := time.Now()
	if _, err := tr.Download(ctx, "big.bin", localDst, nil); err != nil {
		t.Fatalf("download: %v", err)
	}
	downloadDur := time.Since(t1)
	downloadMBps := float64(size) / (1024 * 1024) / downloadDur.Seconds()
	t.Logf("30ms RTT download 1.5MiB: %v (%.2f MB/s)", downloadDur, downloadMBps)
	if downloadDur > 900*time.Millisecond {
		t.Fatalf("download too slow under 30ms RTT (%v, %.2f MB/s): concurrent read pipeline may not be active", downloadDur, downloadMBps)
	}

	got, err := os.ReadFile(localDst)
	if err != nil {
		t.Fatalf("read downloaded: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("roundtrip payload mismatch")
	}
}
