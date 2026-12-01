package desktopruntime

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testBundle(t *testing.T, root, tag string, extra map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	files := map[string]string{"jdbc-helper.jar": "helper-" + tag, "runtime/bin/java.exe": "java-" + tag, "runtime/lib/modules": "modules-" + tag}
	for k, v := range extra {
		files[k] = v
	}
	for k, v := range files {
		f, err := w.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, BundleName), b.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b.Bytes()))
}

func TestInstallRetryPreservesUserAndLegacyFiles(t *testing.T) {
	root := t.TempDir()
	untouched := map[string]string{"sessions.json": "connections", "config.json": "preferences", "jdbc-drivers/vendor.jar": "user driver", "jdbc-runtime/jdbc-helper.jar": "legacy helper", "knowledge/runbook.md": "user notes", "secret.key": "key"}
	for name, data := range untouched {
		p := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	digest := testBundle(t, root, "first", nil)
	failed := func(context.Context, string) error { return fmt.Errorf("simulated Java failure") }
	if err := ensure(context.Background(), root, digest, nil, failed); err == nil {
		t.Fatal("failed Java must not become active")
	}
	if _, err := os.Stat(filepath.Join(managedDir(root, digest), receipt)); !os.IsNotExist(err) {
		t.Fatal("failed install committed", err)
	}
	calls := 0
	probe := func(context.Context, string) error { calls++; return nil }
	if err := ensure(context.Background(), root, digest, nil, probe); err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), root, digest, nil, probe); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("unchanged component was reinstalled")
	}
	for name, data := range untouched {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(b) != data {
			t.Fatalf("user file modified: %s", name)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, "jdbc-runtime", "managed"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".prepare-") {
			t.Fatal("failed staging was not cleaned")
		}
	}
}

func TestExactVersionSelectionAndRepair(t *testing.T) {
	root := t.TempDir()
	probe := func(context.Context, string) error { return nil }
	first := testBundle(t, root, "first", nil)
	if err := ensure(context.Background(), root, first, nil, probe); err != nil {
		t.Fatal(err)
	}
	second := testBundle(t, root, "second", nil)
	previous := ExpectedSHA256
	ExpectedSHA256 = second
	t.Cleanup(func() { ExpectedSHA256 = previous })
	if _, err := Resolve(root); err == nil {
		t.Fatal("must not fall back to previous helper")
	}
	if err := ensure(context.Background(), root, second, nil, probe); err != nil {
		t.Fatal(err)
	}
	resolved, err := Resolve(root)
	if err != nil || resolved != managedDir(root, second) {
		t.Fatal(resolved, err)
	}
	if b, err := os.ReadFile(filepath.Join(managedDir(root, first), "jdbc-helper.jar")); err != nil || string(b) != "helper-first" {
		t.Fatal("previous version destroyed")
	}
	if err := os.WriteFile(filepath.Join(resolved, "jdbc-helper.jar"), []byte("damaged"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), root, second, nil, probe); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(resolved, "jdbc-helper.jar"))
	if string(b) != "helper-second" {
		t.Fatal("corrupt helper not repaired")
	}
}

func TestRejectCorruptOrUnsafeBundle(t *testing.T) {
	for _, name := range []string{"../outside", "/absolute", "runtime\\bad", "runtime/file:stream", "runtime/CON.txt", "runtime/file.", "JDBC-HELPER.JAR", ".bundle-ready"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			digest := testBundle(t, root, "x", map[string]string{name: "bad"})
			if err := ensure(context.Background(), root, digest, nil, func(context.Context, string) error { t.Fatal("unsafe bundle reached probe"); return nil }); err == nil {
				t.Fatal("unsafe path accepted")
			}
		})
	}
	root := t.TempDir()
	digest := testBundle(t, root, "x", nil)
	f, err := os.OpenFile(filepath.Join(root, BundleName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("corruption")
	f.Close()
	if err := Ensure(context.Background(), root, digest, nil); err == nil {
		t.Fatal("corrupt bundle accepted")
	}
}

func TestCancellationDoesNotPublishComponent(t *testing.T) {
	root := t.TempDir()
	digest := testBundle(t, root, "cancel", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Ensure(ctx, root, digest, nil); err == nil {
		t.Fatal("cancel ignored")
	}
	if _, ok := ready.Load(managedDir(root, digest)); ok {
		t.Fatal("cancelled install ready")
	}
}

func TestRenameRetriesOnTransientAccessDeniedAndCleansStalePrepareDirs(t *testing.T) {
	root := t.TempDir()
	digest := testBundle(t, root, "retry", nil)

	// 预置一个历史残留的 .prepare-* 目录，验证安装前会被清理。
	managed := filepath.Join(root, "jdbc-runtime", "managed")
	stale := filepath.Join(managed, ".prepare-stale-999")
	if err := os.MkdirAll(stale, 0755); err != nil {
		t.Fatal(err)
	}

	origRename := renameDir
	origSleep := renameRetrySleep
	t.Cleanup(func() {
		renameDir = origRename
		renameRetrySleep = origSleep
	})

	attempts := 0
	renameDir = func(oldpath, newpath string) error {
		attempts++
		if attempts <= 3 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
		}
		return os.Rename(oldpath, newpath)
	}
	slept := 0
	renameRetrySleep = func(ctx context.Context, _ time.Duration) error {
		slept++
		return ctx.Err()
	}

	probe := func(context.Context, string) error { return nil }
	if err := ensure(context.Background(), root, digest, nil, probe); err != nil {
		t.Fatalf("expected transient rename failure to recover via retry, got: %v", err)
	}
	if attempts != 4 || slept != 3 {
		t.Fatalf("expected 4 rename attempts and 3 sleeps, got attempts=%d slept=%d", attempts, slept)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale .prepare-* dir to be swept, err=%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(managedDir(root, digest), receipt)); err != nil || string(b) != digest {
		t.Fatalf("expected committed receipt, got %q err=%v", string(b), err)
	}
}

func TestRenameRetryStopsOnNonTransientErrorAndReportsLockHintWhenExhausted(t *testing.T) {
	root := t.TempDir()
	digest := testBundle(t, root, "exhaust", nil)

	origRename := renameDir
	origSleep := renameRetrySleep
	t.Cleanup(func() {
		renameDir = origRename
		renameRetrySleep = origSleep
	})
	renameRetrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }

	// 1. 非瞬时错误（如 ErrNotExist）不重试，直接失败
	attempts := 0
	renameDir = func(oldpath, newpath string) error {
		attempts++
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrNotExist}
	}
	probe := func(context.Context, string) error { return nil }
	err := ensure(context.Background(), root, digest, nil, probe)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("non-transient error must not retry, got %d attempts", attempts)
	}

	// 2. 持续 Access is denied 耗尽重试后返回带安全软件/占用提示的错误
	attempts = 0
	renameDir = func(oldpath, newpath string) error {
		attempts++
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
	}
	err = ensure(context.Background(), root, digest, nil, probe)
	if err == nil || !strings.Contains(err.Error(), "安全软件或系统索引临时占用") {
		t.Fatalf("expected lock hint error, got %v", err)
	}
	if attempts != len(renameRetryDelays)+1 {
		t.Fatalf("expected %d attempts, got %d", len(renameRetryDelays)+1, attempts)
	}
}

func TestRenameRetryRespectsContextCancellation(t *testing.T) {
	root := t.TempDir()
	digest := testBundle(t, root, "cancel-retry", nil)

	origRename := renameDir
	origSleep := renameRetrySleep
	t.Cleanup(func() {
		renameDir = origRename
		renameRetrySleep = origSleep
	})

	ctx, cancel := context.WithCancel(context.Background())
	renameDir = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
	}
	renameRetrySleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}

	probe := func(context.Context, string) error { return nil }
	err := ensure(ctx, root, digest, nil, probe)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
