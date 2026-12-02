package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"opscopilot/pkg/desktopruntime"
	"opscopilot/pkg/updater"
)

type DesktopRuntimeStatus struct {
	Phase   string `json:"phase"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

var desktopRuntimeState = struct {
	sync.RWMutex
	status  DesktopRuntimeStatus
	running bool
	done    chan struct{}
	lastErr error
}{status: DesktopRuntimeStatus{Phase: "idle"}}

// GetDesktopRuntimeStatus also works when startup events preceded UI mounting.
func (a *App) GetDesktopRuntimeStatus() DesktopRuntimeStatus {
	desktopRuntimeState.RLock()
	defer desktopRuntimeState.RUnlock()
	return desktopRuntimeState.status
}

// RetryDesktopRuntime uses the same local payload; no Java download is needed.
func (a *App) RetryDesktopRuntime() { a.prepareDesktopRuntime(a.ctx) }

// initDesktopRuntime runs at app startup: performs a lightweight read-only check
// without extracting or spawning Java, and immediately runs post-update cleanup
// and service-center refresh so startup is never blocked or disrupted by AV locks.
func (a *App) initDesktopRuntime(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		exe, err := os.Executable()
		if err == nil {
			exeDir := filepath.Dir(exe)
			if desktopruntime.ExpectedSHA256 == "" {
				setDesktopRuntimeStatus(ctx, DesktopRuntimeStatus{Phase: "unmanaged"})
			} else if desktopruntime.CheckReady(exeDir, desktopruntime.ExpectedSHA256) {
				setDesktopRuntimeStatus(ctx, DesktopRuntimeStatus{Phase: "ready", Message: "数据库组件已就绪"})
			}
			if result, cleanErr := updater.CleanupAfterUpdate(exeDir, updater.OSFS{}); cleanErr != nil {
				slog.Warn("post-update cleanup failed", "error", cleanErr)
			} else if result != nil && a.ctx != nil {
				runtime.EventsEmit(a.ctx, "update-completed", result)
			}
		}
		if a.serviceCenter != nil {
			go a.serviceCenter.Refresh(ctx)
		}
	}()
}

func setDesktopRuntimeStatus(ctx context.Context, s DesktopRuntimeStatus) {
	desktopRuntimeState.Lock()
	desktopRuntimeState.status = s
	desktopRuntimeState.Unlock()
	if ctx != nil {
		runtime.EventsEmit(ctx, "desktop-runtime-status", s)
	}
}

func (a *App) prepareDesktopRuntime(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		_ = a.ensureDesktopRuntimeSync(ctx)
	}()
}

// ensureDesktopRuntimeSync lazily prepares the bundled JDBC runtime on demand.
// Concurrent callers share one in-flight preparation without duplicate work.
func (a *App) ensureDesktopRuntimeSync(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	desktopRuntimeState.Lock()
	if desktopRuntimeState.status.Phase == "ready" || desktopRuntimeState.status.Phase == "unmanaged" {
		desktopRuntimeState.Unlock()
		return nil
	}
	if desktopRuntimeState.running && desktopRuntimeState.done != nil {
		wait := desktopRuntimeState.done
		desktopRuntimeState.Unlock()
		select {
		case <-wait:
			desktopRuntimeState.RLock()
			err := desktopRuntimeState.lastErr
			desktopRuntimeState.RUnlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan struct{})
	desktopRuntimeState.running = true
	desktopRuntimeState.done = done
	desktopRuntimeState.lastErr = nil
	desktopRuntimeState.Unlock()

	var prepErr error
	defer func() {
		desktopRuntimeState.Lock()
		desktopRuntimeState.running = false
		desktopRuntimeState.lastErr = prepErr
		close(done)
		desktopRuntimeState.done = nil
		desktopRuntimeState.Unlock()
	}()

	exe, err := os.Executable()
	if err == nil && desktopruntime.ExpectedSHA256 != "" {
		err = desktopruntime.Ensure(ctx, filepath.Dir(exe), desktopruntime.ExpectedSHA256, func(message string) {
			setDesktopRuntimeStatus(ctx, DesktopRuntimeStatus{Phase: "preparing", Message: message})
		})
	}
	if err != nil {
		prepErr = err
		slog.Error("desktop JDBC runtime preparation failed", "error", err)
		setDesktopRuntimeStatus(ctx, DesktopRuntimeStatus{
			Phase:   "error",
			Message: "数据库组件准备失败；其他功能仍可使用",
			Detail:  err.Error(),
		})
		return err
	}
	phase := "ready"
	message := "数据库组件已就绪"
	if desktopruntime.ExpectedSHA256 == "" {
		phase = "unmanaged"
		message = ""
	}
	setDesktopRuntimeStatus(ctx, DesktopRuntimeStatus{Phase: phase, Message: message})
	return nil
}

func (a *App) resolveDesktopJDBCRuntime() (string, error) {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if desktopruntime.ExpectedSHA256 != "" {
		if err := a.ensureDesktopRuntimeSync(ctx); err != nil {
			return "", err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return desktopruntime.Resolve(filepath.Dir(exe))
}
