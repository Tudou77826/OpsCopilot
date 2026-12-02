package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/crypto/ssh"

	"opscopilot/pkg/achievements"
	"opscopilot/pkg/agenttransport/acp"
	"opscopilot/pkg/ai"
	"opscopilot/pkg/assistantcontrol"
	"opscopilot/pkg/assistantlocal"
	"opscopilot/pkg/companion"
	social "opscopilot/pkg/companionsocial"
	"opscopilot/pkg/completion"
	"opscopilot/pkg/config"
	"opscopilot/pkg/connectionstore"
	"opscopilot/pkg/core/security"
	"opscopilot/pkg/dbcontrol"
	"opscopilot/pkg/dbworkspace"
	"opscopilot/pkg/filecontrol"
	"opscopilot/pkg/filetransfer"
	"opscopilot/pkg/knowledge"
	"opscopilot/pkg/knowledge/patchstore"
	"opscopilot/pkg/llm"
	"opscopilot/pkg/logging"
	"opscopilot/pkg/recorder"
	"opscopilot/pkg/remote"
	"opscopilot/pkg/script"
	"opscopilot/pkg/secretstore"
	"opscopilot/pkg/servicecenter"
	"opscopilot/pkg/session"
	"opscopilot/pkg/sshclient"
	// blank import 触发 telnetclient 的 init(),向 remote 注册 telnet dialer。
	// remote 包用注册表避免循环依赖,故需在入口处显式引入协议实现包。
	_ "opscopilot/pkg/telnetclient"
	"opscopilot/pkg/terminal"
	"opscopilot/pkg/terminalcontrol"
	"opscopilot/pkg/troubleshoot"
	"opscopilot/pkg/updater"
	"opscopilot/pkg/workspace"
)

// Version is set via -ldflags "-X main.Version=..." at build time.
var Version = "dev"

// App struct
type App struct {
	fileControlOnce   sync.Once
	fileControl       *filecontrol.Service
	serviceCenter     *servicecenter.Client
	ctx               context.Context
	sessionMgr        *session.Manager
	savedSessionMgr   *connectionstore.Store
	secretStore       secretstore.SecretStore
	aiService         *ai.AIService
	configMgr         *config.Manager
	coreRecorder      *recorder.Recorder    // 统一录制引擎
	troubleMgr        *troubleshoot.Manager // 故障排查管理器
	scriptMgr         *script.Manager       // 脚本管理器
	completionService *completion.Service
	whitelistMgr      *security.WhitelistManager  // 命令白名单管理器
	fileAccessMgr     *security.FileAccessChecker // 文件访问控制管理器
	activeConfigs     map[string]ConnectConfig
	activeConfigsMu   sync.RWMutex // protects activeConfigs
	isForceQuitting   bool         // Flag to skip confirmation on force quit
	ftMu              sync.Mutex
	ftCancels         map[string]context.CancelFunc
	ftLimiters        map[string]*ftLimiter // 每会话传输并发限制（ftMu 保护）
	relayMu           sync.Mutex
	relayTransports   map[string]*filetransfer.RootRelayTransport
	shellTransports   map[string]*filetransfer.RootRelayTransport
	// sftpUnsupportedCache 记录已确认 SFTP 不可用的会话（relayMu 保护），
	// 避免每次路径级失败都重新做有界握手探测。
	sftpUnsupportedCache      map[string]bool
	sessionStates             map[string]*SessionState // 会话状态追踪
	sessionStateMu            sync.RWMutex
	commandExtractors         map[string]*terminal.CommandExtractor // 命令提取器（Tab 补全修正）
	extractorMu               sync.RWMutex                          // 命令提取器锁
	patchStoreMu              sync.RWMutex
	patchStore                patchstore.PatchStore    // 补丁存储（可选）
	feedbackStore             patchstore.FeedbackStore // 反馈存储（可选）
	patchSyncStatusMu         sync.RWMutex
	patchSyncStatus           PatchSyncStatus
	patchSyncing              atomic.Bool
	sessionShareMu            sync.RWMutex         // protects sessionShare
	sessionShare              *sessionShareRuntime // 会话共享运行时（nil = 未启用，逻辑见 app_sessionshare.go）
	companion                 *companion.Store     // 单伙伴成长存储，默认休眠；绑定见 app_companion.go
	achievements              *achievements.Store
	social                    *achievements.Client
	databaseMu                sync.Mutex
	database                  *dbworkspace.Service
	databaseControlOnce       sync.Once
	databaseControl           *dbcontrol.Service
	terminalControlOnce       sync.Once
	terminalControl           *terminalcontrol.Service
	assistantControlOnce      sync.Once
	assistantControl          *assistantcontrol.Coordinator
	assistantConversationMu   sync.Mutex
	assistantConversation     *acp.Conversation
	assistantSelectedModel    acp.LocalModel // pinned metadata and credentials, never serialized
	assistantApprovalMode     string         // per conversation; never persisted
	assistantHistory          assistantcontrol.History
	assistantHistoryLoaded    bool
	assistantHistoryLoadError error
	assistantArchive          *assistantcontrol.ArchiveStore
	assistantRecoveryNote     string
	assistantRecovered        bool
	assistantResumeSession    string // native session id to continue after a process loss
	assistantSaveWarning      string
	assistantProjectsOnce     sync.Once
	assistantProjects         *assistantlocal.Projects
	assistantRunning          bool
	preparedUpdateMu          sync.Mutex
	preparedUpdate            *preparedUpdateState
	assistantDone             chan struct{}
	workspaceOnce             sync.Once
	workspace                 *workspace.Service
	terminalLifecycles        session.Lifecycle
	pendingTerminals          sync.Map // tab ID -> *pendingTerminal, only before publication
}

// NewApp creates a new App application struct
func NewApp() *App {
	configMgr := config.NewManager()
	if err := configMgr.Load(); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] Failed to load config: %v\n", err)
	}

	// Initialize LLM provider using loaded config
	llmConfig := configMgr.Config.LLM
	// Use OpenAIProvider by default, fallback to DeepSeek compatible
	fastModel := llmConfig.FastModel
	if fastModel == "" {
		fastModel = llmConfig.Model
	}
	if fastModel == "" {
		fastModel = "deepseek-chat"
	}
	complexModel := llmConfig.ComplexModel
	if complexModel == "" {
		complexModel = "glm46"
	}
	fastProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, fastModel)
	complexProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, complexModel)
	aiService := ai.NewAIService(fastProvider, complexProvider, configMgr)
	// 注入 Wails 事件发射器，使 agent 运行状态可推送到前端
	ai.SetEventEmitter(runtime.EventsEmit)

	// Initialize Core Recorder Engine (统一录制器)
	recordingsPath := filepath.Join(configMgr.Config.Log.Dir, "recordings")
	coreRecorder := recorder.NewRecorder(recordingsPath)

	// Scripts 使用独立目录（与 logs 分离）
	scriptsDir := configMgr.Config.Scripts.Dir
	if scriptsDir == "" {
		scriptsDir = filepath.Join(filepath.Dir(configMgr.Config.Log.Dir), "scripts")
	}

	// Initialize Session Manager (will be used in App)
	sessionMgrInstance := session.NewManager()

	// Initialize Troubleshoot Manager
	troubleMgr := troubleshoot.NewManager(coreRecorder, recordingsPath)

	// Initialize Script Manager (使用独立脚本目录)
	scriptMgr := script.NewManager(coreRecorder, scriptsDir, nil)

	// 迁移旧脚本数据并清理冗余的 recording 文件
	migrateScriptsFromLegacyPath(recordingsPath, scriptsDir)
	cleanupRedundantRecordingFiles(scriptsDir)

	// Initialize Saved Session Manager
	savedMgr := connectionstore.NewStore()
	if err := savedMgr.Load(); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] Failed to load saved sessions: %v\n", err)
	}

	// Initialize Completion Service
	completionDB, err := completion.NewDatabase()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] Failed to initialize completion database: %v\n", err)
	}
	completionService := completion.NewService(completionDB)

	app := &App{
		sessionMgr:        sessionMgrInstance,
		savedSessionMgr:   savedMgr,
		secretStore:       secretstore.NewKeyringStore(),
		aiService:         aiService,
		configMgr:         configMgr,
		coreRecorder:      coreRecorder,
		troubleMgr:        troubleMgr,
		scriptMgr:         scriptMgr,
		completionService: completionService,
		activeConfigs:     make(map[string]ConnectConfig),
		isForceQuitting:   false,
		ftCancels:         make(map[string]context.CancelFunc),
		ftLimiters:        make(map[string]*ftLimiter),
		relayTransports:   make(map[string]*filetransfer.RootRelayTransport),
		shellTransports:   make(map[string]*filetransfer.RootRelayTransport),
		sessionStates:     make(map[string]*SessionState),
	}

	// 初始化白名单管理器
	whitelistPath := "command_whitelist.json"
	if whitelistMgr, err := security.NewWhitelistManager(whitelistPath); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] Failed to initialize whitelist manager: %v\n", err)
	} else {
		app.whitelistMgr = whitelistMgr
	}

	// 初始化文件访问控制管理器
	fileAccessPath := "file_access.json"
	if fileAccessMgr, err := security.NewFileAccessChecker(fileAccessPath); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] Failed to initialize file access checker: %v\n", err)
	} else {
		app.fileAccessMgr = fileAccessMgr
	}

	// 养成系统：与 Teams 插件共用同一份 pkg/companion；失败只降级（不影响工作台）。
	app.companion = companion.NewDormant(filepath.Join(configMgr.Directory(), "companion.json"))
	app.companion.SetEnabled(configMgr.Config.Experimental.CompanionEnabled)
	app.achievements = achievements.NewDormant(filepath.Join(configMgr.Directory(), "achievements.json"))
	app.achievements.SetEnabled(configMgr.Config.Experimental.CompanionEnabled)
	app.social = achievements.NewClient(app.achievements, app.secretStore)

	// Set the CommandSender to app itself
	scriptMgr.SetCommandSender(app)

	// 构建知识库目录
	knowledgeDir := app.resolveKnowledgeBase()
	slog.Info("startup: resolved knowledge base", "dir", knowledgeDir)
	if knowledgeDir != "" {
		if err := aiService.UpdateCatalog(knowledgeDir); err != nil {
			slog.Error("startup: failed to build knowledge catalog", "error", err)
		} else if aiService.GetCatalog() != nil {
			slog.Info("startup: knowledge catalog built", "scenarios", aiService.GetCatalog().TotalScenarios())
		}
	}

	return app
}

// getConfig safely reads a session's ConnectConfig.
func (a *App) getConfig(sessionID string) (ConnectConfig, bool) {
	a.activeConfigsMu.RLock()
	cfg, ok := a.activeConfigs[sessionID]
	a.activeConfigsMu.RUnlock()
	return cfg, ok
}

// setConfig safely writes a session's ConnectConfig.
func (a *App) setConfig(sessionID string, cfg ConnectConfig) {
	a.activeConfigsMu.Lock()
	if a.activeConfigs == nil {
		a.activeConfigs = make(map[string]ConnectConfig)
	}
	a.activeConfigs[sessionID] = cfg
	a.activeConfigsMu.Unlock()
}

func (a *App) getPatchStore() patchstore.PatchStore {
	a.patchStoreMu.RLock()
	defer a.patchStoreMu.RUnlock()
	return a.patchStore
}

func (a *App) setPatchStore(store patchstore.PatchStore) {
	a.patchStoreMu.Lock()
	a.patchStore = store
	a.patchStoreMu.Unlock()
}

func (a *App) updatePatchSyncStatus(update func(*PatchSyncStatus)) {
	a.patchSyncStatusMu.Lock()
	defer a.patchSyncStatusMu.Unlock()
	update(&a.patchSyncStatus)
}

func (a *App) getPatchSyncStatusSnapshot() PatchSyncStatus {
	a.patchSyncStatusMu.RLock()
	defer a.patchSyncStatusMu.RUnlock()
	return a.patchSyncStatus
}

func (a *App) refreshPatchSyncStatusConfig() {
	cfg := a.configMgr.Config.PatchStore
	remoteURL := strings.TrimSpace(cfg.RemoteURL)
	branch := strings.TrimSpace(cfg.Branch)
	if branch == "" {
		branch = "main"
	}

	pendingCount := 0
	if pendingStore := a.newPendingPatchStore(); pendingStore != nil {
		if patches, err := pendingStore.List(); err == nil {
			pendingCount = len(patches)
		}
	}

	a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
		status.Enabled = cfg.Enabled
		status.Configured = remoteURL != ""
		status.RemoteURL = remoteURL
		status.Branch = branch
		status.PendingCount = pendingCount
		if !cfg.Enabled || remoteURL == "" {
			status.Running = false
		}
	})
}

func (a *App) pendingPatchStoreDir() string {
	return filepath.Join(filepath.Dir(a.configMgr.Config.Log.Dir), "patchstore-pending")
}

func (a *App) newPendingPatchStore() *patchstore.PendingStore {
	return patchstore.NewPendingStore(a.pendingPatchStoreDir())
}

func (a *App) buildArchivePatch(input *knowledge.ArchiveInput, archivedAt time.Time) *patchstore.Patch {
	record := input.Record
	if record == "" {
		record = knowledge.BuildArchiveRecord(input, archivedAt)
	}

	return &patchstore.Patch{
		ID:        uuid.New().String()[:8],
		Service:   input.Service,
		Module:    input.Module,
		Timestamp: archivedAt,
		Content:   strings.TrimSpace(record),
	}
}

// getRelayTransport returns a cached RootRelayTransport for the session.
func (a *App) getRelayTransport(sessionID string) *filetransfer.RootRelayTransport {
	a.relayMu.Lock()
	defer a.relayMu.Unlock()

	if a.relayTransports == nil {
		a.relayTransports = make(map[string]*filetransfer.RootRelayTransport)
	}

	if t, ok := a.relayTransports[sessionID]; ok {
		return t
	}

	sess, ok := a.sessionMgr.Get(sessionID)
	if !ok || sess.Conn == nil {
		slog.Debug("ft getRelayTransport session not found or conn nil", "session", sessionID[:8])
		return nil
	}

	// RootRelayTransport 依赖 *ssh.Client(SSH 专属),仅 SSH 连接支持。
	// telnet 等协议不持有 *ssh.Client,断言失败即不支持 root-relay。
	sshConn, ok := sess.Conn.(*sshclient.Client)
	if !ok || sshConn.SSHClient() == nil {
		slog.Debug("ft getRelayTransport protocol does not support root-relay (SSH only)", "session", sessionID[:8])
		return nil
	}

	cfg, cfgOk := a.getConfig(sessionID)
	if !cfgOk || cfg.RootPassword == "" {
		slog.Debug("ft getRelayTransport session has no root password", "session", sessionID[:8])
		return nil
	}

	slog.Info("ft getRelayTransport created new RootRelayTransport", "session", sessionID[:8], "loginUser", cfg.User)
	t := filetransfer.NewRootRelayTransport(sshConn.SSHClient(), cfg.RootPassword, cfg.User)
	if cfg.Bastion != nil {
		t.SetSkipRelay(true)
	}
	a.relayTransports[sessionID] = t
	return t
}

// closeRelayTransport closes and removes the cached relay transport for a session.
func (a *App) closeRelayTransport(sessionID string) {
	for _, transport := range a.takeRelayTransports(sessionID) {
		transport.Close()
	}
}

// Detach under the registry lock; dispose outside it and the terminal lifetime.
func (a *App) takeRelayTransports(sessionID string) []*filetransfer.RootRelayTransport {
	a.relayMu.Lock()
	defer a.relayMu.Unlock()
	var detached []*filetransfer.RootRelayTransport
	if t, ok := a.relayTransports[sessionID]; ok {
		detached = append(detached, t)
		delete(a.relayTransports, sessionID)
	}
	if t, ok := a.shellTransports[sessionID]; ok {
		detached = append(detached, t)
		delete(a.shellTransports, sessionID)
	}
	delete(a.sftpUnsupportedCache, sessionID)
	return detached
}

// getShellTransport returns a cached RootRelayTransport that executes shell
// commands on the given SSH client as the connection user (loginUser="" skips
// su). Root 直连客户端本身就是 root；登录用户则与 scp 的权限视角一致。
// 绝不 su——登录会话没有可用的 root 密码，su 必然失败且每次空耗十几秒。
func (a *App) getShellTransport(sessionID string, client *ssh.Client) *filetransfer.RootRelayTransport {
	a.relayMu.Lock()
	defer a.relayMu.Unlock()

	if a.shellTransports == nil {
		a.shellTransports = make(map[string]*filetransfer.RootRelayTransport)
	}
	if t, ok := a.shellTransports[sessionID]; ok {
		return t
	}

	slog.Info("ft getShellTransport created new ShellTransport (direct, no su)", "session", sessionID[:8])
	t := filetransfer.NewRootRelayTransport(client, "", "")
	a.shellTransports[sessionID] = t
	return t
}

// sftpUnavailable 探测会话的 SFTP 子系统是否确实不可用（按会话缓存结论）。
// 仅在路径级操作失败后调用，用于区分"SFTP 根本不可用"（应当回退 shell）
// 与"文件不存在/权限不足"这类路径级失败（必须原样返回）——上传前的同名
// 检查对缺失目标必然报错，若不加此门控，每次上传都会误触发 shell 回退。
func (a *App) sftpUnavailable(sessionID string, client *ssh.Client) bool {
	a.relayMu.Lock()
	cached := a.sftpUnsupportedCache != nil && a.sftpUnsupportedCache[sessionID]
	a.relayMu.Unlock()
	if cached {
		return true
	}

	tr := filetransfer.NewSFTPTransport(client)
	_, _, err := tr.Check(context.Background())
	if err == nil {
		return false
	}
	te := toTransferErr(err)
	if te == nil || te.Code != filetransfer.ErrorCodeSFTPNotSupported {
		// 网络抖动/会话数超限等瞬态错误：不回退也不缓存，原样报错重试。
		return false
	}
	a.relayMu.Lock()
	if a.sftpUnsupportedCache == nil {
		a.sftpUnsupportedCache = make(map[string]bool)
	}
	a.sftpUnsupportedCache[sessionID] = true
	a.relayMu.Unlock()
	return true
}

// shouldFallBackToShell 决定 SFTP 操作失败后是否回退 shell 执行。
// root 身份保留既有行为（任意失败都可尝试 root shell，客户端本身就是
// root、无 su 开销）；登录身份仅在 SFTP 子系统确认不可用时回退。
func (a *App) shouldFallBackToShell(sessionID string, client *ssh.Client, identity string) bool {
	return identity == "root" || a.sftpUnavailable(sessionID, client)
}

// GetVersion returns the current application version.
func (a *App) GetVersion() string {
	return Version
}

// GetReleaseHistory fetches published releases for the About panel's version log.
// Returns JSON with a "releases" array (newest first) or an "error" field on failure.
func (a *App) GetReleaseHistory() string {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	releases, err := updater.FetchPreferredHistory(ctx, a.GetServiceCenterSettings().BaseURL)
	if err != nil {
		slog.Warn("fetch release history failed", "error", err)
		result, _ := json.Marshal(map[string]interface{}{
			"error": err.Error(),
		})
		return string(result)
	}
	result, _ := json.Marshal(map[string]interface{}{
		"releases": releases,
	})
	return string(result)
}

// CheckUpdate checks GitHub first, then the configured intranet service.
func (a *App) CheckUpdate() string {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	status, err := updater.CheckPreferred(ctx, Version, a.GetServiceCenterSettings().BaseURL, func(stage string) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "update-check-stage", stage)
		}
	})
	if a.serviceCenter != nil {
		id := uuid.NewString()
		target := Version
		result := "failure"
		code := "network"
		if err == nil {
			target = status.LatestVer
			code = "none"
			result = "no_update"
			if status.HasUpdate {
				result = "success"
			}
		}
		a.serviceCenter.Upgrade(id, target, "check", result, code)
	}
	if err != nil {
		slog.Warn("check update failed", "error", err)
		result, _ := json.Marshal(map[string]interface{}{
			"hasUpdate":      false,
			"currentVersion": Version,
			"error":          err.Error(),
		})
		return string(result)
	}
	result, _ := json.Marshal(status)
	slog.Info("check update result", "hasUpdate", status.HasUpdate, "latest", status.LatestVer, "source", status.Source)
	return string(result)
}

type preparedUpdateState struct {
	exePath      string
	manifestPath string
	upgradeID    string
	version      string
	downloadURL  string
}

// GetPreparedUpdate reports whether a downloaded update package is ready to
// install on explicit user authorization.
func (a *App) GetPreparedUpdate() string {
	a.preparedUpdateMu.Lock()
	prep := a.preparedUpdate
	a.preparedUpdateMu.Unlock()
	if prep == nil {
		b, _ := json.Marshal(map[string]interface{}{"ready": false})
		return string(b)
	}
	if _, err := os.Stat(prep.manifestPath); err != nil {
		a.preparedUpdateMu.Lock()
		if a.preparedUpdate == prep {
			a.preparedUpdate = nil
		}
		a.preparedUpdateMu.Unlock()
		b, _ := json.Marshal(map[string]interface{}{"ready": false})
		return string(b)
	}
	b, _ := json.Marshal(map[string]interface{}{
		"ready":       true,
		"version":     prep.version,
		"downloadUrl": prep.downloadURL,
	})
	return string(b)
}

// DownloadUpdate downloads, verifies, extracts, and stages the update manifest
// without restarting the application. Call ApplyPreparedUpdate after explicit
// user confirmation to restart and install.
func (a *App) DownloadUpdate(downloadURL string) string {
	a.preparedUpdateMu.Lock()
	existing := a.preparedUpdate
	a.preparedUpdateMu.Unlock()
	if existing != nil && existing.downloadURL == downloadURL {
		if _, err := os.Stat(existing.manifestPath); err == nil {
			b, _ := json.Marshal(map[string]interface{}{
				"ok":           true,
				"version":      existing.version,
				"alreadyReady": true,
			})
			return string(b)
		}
	}

	var artifact *updater.Asset
	target := Version
	if base := a.GetServiceCenterSettings().BaseURL; base != "" {
		ctx := a.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var status *updater.UpdateStatus
		var err error
		if servicecenter.DownloadURL(base, downloadURL) {
			status, err = updater.CheckIntranetContext(checkCtx, base, Version)
		} else {
			status, err = updater.CheckGitHubContext(checkCtx, Version)
		}
		cancel()
		if err != nil {
			return toJSONError("无法确认安装包来源，请重新检查更新")
		}
		if !status.HasUpdate || status.DownloadURL != downloadURL {
			return toJSONError("请重新检查更新")
		}
		if status.Source == "intranet" {
			for _, asset := range status.Release.Assets {
				if asset.BrowserDownloadURL == downloadURL {
					copy := asset
					artifact = &copy
				}
			}
			if artifact == nil {
				return toJSONError("安装包未通过来源验证")
			}
		}
		target = status.LatestVer
	}
	upgradeID := uuid.NewString()
	slog.Info("update: downloading package", "url", downloadURL)

	exePath, err := os.Executable()
	if err != nil {
		return toJSONError(fmt.Sprintf("get exe path: %v", err))
	}
	exeDir := filepath.Dir(exePath)
	tempDir := filepath.Join(os.TempDir(), "opscopilot_update")
	slog.Info("update: paths resolved", "exePath", exePath, "exeDir", exeDir, "tempDir", tempDir)

	progressFn := func(p updater.DownloadProgress) {
		if a.ctx == nil {
			return
		}
		runtime.EventsEmit(a.ctx, "update-download-progress", map[string]interface{}{
			"bytesDownloaded": p.BytesDownloaded,
			"bytesTotal":      p.BytesTotal,
			"percentage":      p.Percentage,
			"speedBps":        p.SpeedBps,
			"attempt":         p.Attempt,
			"message":         p.Message,
		})
	}

	slog.Info("update: downloading and extracting...")
	var extractedDir string
	if artifact != nil {
		extractedDir, err = updater.DownloadVerified(downloadURL, tempDir, artifact.SHA256, artifact.Size, progressFn)
	} else {
		extractedDir, err = updater.DownloadAndExtract(downloadURL, tempDir, progressFn)
	}
	if err != nil {
		if a.serviceCenter != nil {
			code := "network"
			if errors.Is(err, updater.ErrChecksum) {
				code = "checksum"
			}
			a.serviceCenter.Upgrade(upgradeID, target, "download", "failure", code)
		}
		slog.Error("update: download/extract failed", "error", err)
		return toJSONError(fmt.Sprintf("download: %v", err))
	}
	if a.serviceCenter != nil {
		a.serviceCenter.Upgrade(upgradeID, target, "download", "success", "none")
	}
	slog.Info("update: download complete, extracted", "extractedDir", extractedDir)

	manifest := &updater.Manifest{
		ExtractedDir: extractedDir,
		AppDir:       exeDir,
		ExePath:      exePath,
		ParentPid:    os.Getpid(),
		Version:      target,
		LogPath:      filepath.Join(exeDir, "update.log"),
	}
	manifestPath := filepath.Join(tempDir, "manifest.json")
	if err := updater.WriteManifest(manifest, manifestPath); err != nil {
		slog.Error("update: write manifest failed", "error", err)
		return toJSONError(fmt.Sprintf("write manifest: %v", err))
	}

	a.preparedUpdateMu.Lock()
	a.preparedUpdate = &preparedUpdateState{
		exePath:      exePath,
		manifestPath: manifestPath,
		upgradeID:    upgradeID,
		version:      target,
		downloadURL:  downloadURL,
	}
	a.preparedUpdateMu.Unlock()

	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "update-downloaded", map[string]interface{}{
			"ok":      true,
			"version": target,
		})
	}
	result, _ := json.Marshal(map[string]interface{}{
		"ok":      true,
		"version": target,
	})
	return string(result)
}

// ApplyPreparedUpdate launches the staged self-update helper and restarts the
// application. Must only be called after explicit user authorization.
func (a *App) ApplyPreparedUpdate() string {
	a.preparedUpdateMu.Lock()
	prep := a.preparedUpdate
	a.preparedUpdateMu.Unlock()
	if prep == nil {
		return toJSONError("尚未下载待安装的更新包，请先检查并下载更新")
	}
	if _, err := os.Stat(prep.manifestPath); err != nil {
		return toJSONError("更新包已失效，请重新下载")
	}
	if desktopInstallationLease != nil {
		if err := desktopInstallationLease.CheckUpdate(); err != nil {
			return toJSONError(err.Error())
		}
	}
	if a.serviceCenter != nil {
		if err := a.serviceCenter.PendingUpgrade(prep.upgradeID, prep.version); err != nil {
			return toJSONError("无法保存升级状态，请检查配置目录权限")
		}
	}
	if err := launchSelfUpdate(prep.exePath, prep.manifestPath); err != nil {
		if a.serviceCenter != nil {
			a.serviceCenter.Upgrade(prep.upgradeID, prep.version, "install", "failure", "install")
		}
		slog.Error("update: launch self-update failed", "error", err)
		return toJSONError(fmt.Sprintf("launch updater: %v", err))
	}
	slog.Info("update: self-update launched, scheduling quit")

	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "update-ready", map[string]interface{}{"ok": true})
	}

	go func() {
		time.Sleep(1500 * time.Millisecond)
		a.isForceQuitting = true
		runtime.Quit(a.ctx)
	}()

	result, _ := json.Marshal(map[string]interface{}{"ok": true})
	return string(result)
}

// DoUpdate downloads the update, writes a manifest, and relaunches self in update mode.
func (a *App) DoUpdate(downloadURL string) string {
	raw := a.DownloadUpdate(downloadURL)
	var res struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil || !res.OK {
		return raw
	}
	return a.ApplyPreparedUpdate()
}

// launchSelfUpdate starts the updater process (detached, hidden window).
func launchSelfUpdate(exePath, manifestPath string) error {
	cmd := exec.Command(exePath, "--self-update", manifestPath)
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
	}
	return cmd.Start()
}

// startup is called when the app starts. The context is saved
// so we can call the runtime methods
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	a.startQuickApproval(ctx)
	a.initServiceCenter()

	if err := a.installQuickCommandExamples(); err != nil {
		slog.Warn("快捷指令示例初始化失败", "error", err)
	}
	// 快捷命令热加载：监听配置文件外部变化（多窗口互写），推送给前端
	a.startQuickCommandsWatcher()

	// 初始化命令提取器
	a.commandExtractors = make(map[string]*terminal.CommandExtractor)

	// 初始化日志：slog + lumberjack 轮转
	logging.Setup(logging.Config{
		Dir:        a.configMgr.Config.Log.Dir,
		Level:      a.configMgr.Config.Log.Level,
		DevMode:    os.Getenv("OPSCOPILOT_DEV_MODE") == "true",
		MaxSizeMB:  10,
		MaxBackups: 5,
		Compress:   true,
	})

	slog.Info("app started")

	// 初始化补丁存储（如果已配置）
	a.initPatchStore()

	// 初始化反馈存储（复用同一 Git 仓库）
	a.initFeedbackStore()

	// 初始化会话共享（如果已配置，见 app_sessionshare.go）
	a.initSessionShareStore()

	// Finalize only after the matching JDBC helper and Java have been installed.
	a.prepareDesktopRuntime(ctx)
}

// beforeClose is called before the application closes
// Returns true to prevent close, false to allow close
func (a *App) beforeClose(ctx context.Context) (prevent bool) {
	// If this is a forced quit, skip confirmation and allow close
	if a.isForceQuitting {
		slog.Info("beforeClose force quitting, allowing close")
		return false
	}

	// Check if there are active terminal sessions
	activeSessions := a.sessionMgr.List()
	hasTerminals := len(activeSessions) > 0

	// Check if there's an ongoing troubleshooting session
	hasTroubleshooting := a.coreRecorder.GetCurrentSession() != nil

	// If there's any active work, we need to ask for confirmation
	if hasTerminals || hasTroubleshooting {
		slog.Info("beforeClose active work detected", "terminals", len(activeSessions), "troubleshooting", hasTroubleshooting)

		// Emit event to frontend to show custom confirmation dialog
		var message string
		if hasTerminals && hasTroubleshooting {
			message = fmt.Sprintf("您有 %d 个活跃的终端连接和一个正在进行的问题排查会话。关闭应用将断开所有连接并丢失未保存的排查记录。", len(activeSessions))
		} else if hasTerminals {
			message = fmt.Sprintf("您有 %d 个活跃的终端连接。关闭应用将断开所有连接。", len(activeSessions))
		} else {
			message = "您有一个正在进行的问题排查会话。关闭应用将丢失未保存的排查记录。"
		}

		runtime.EventsEmit(ctx, "confirm-close", map[string]interface{}{
			"message":            message,
			"hasTerminals":       hasTerminals,
			"terminalCount":      len(activeSessions),
			"hasTroubleshooting": hasTroubleshooting,
		})

		// Always prevent close, let frontend handle confirmation
		return true
	}

	slog.Info("beforeClose no active work, allowing close")
	// No active work, allow close
	return false
}

// ForceQuit forces the application to quit without confirmation
func (a *App) ForceQuit() {
	slog.Info("forceQuit setting flag and calling runtime.Quit()")

	// Set flag to skip confirmation on next beforeClose call
	a.isForceQuitting = true

	// Trigger quit
	runtime.Quit(a.ctx)
}

type ConnectConfig struct {
	Name         string         `json:"name"`
	Protocol     string         `json:"protocol,omitempty"` // 空值或 "ssh" 走 SSH;"telnet" 走 Telnet
	Host         string         `json:"host"`
	Port         int            `json:"port"`
	User         string         `json:"user"`
	Password     string         `json:"password"`
	RootPassword string         `json:"rootPassword"`
	HostKey      string         `json:"hostKey,omitempty"` // OpenSSH authorized-key form；树连接透传以恢复固定主机密钥校验
	Bastion      *ConnectConfig `json:"bastion"`
	Group        string         `json:"group"`
}

// DisconnectReason 会话断开原因
type DisconnectReason string

const (
	DisconnectNormal  DisconnectReason = "normal"  // 用户主动关闭
	DisconnectError   DisconnectReason = "error"   // 连接错误
	DisconnectEOF     DisconnectReason = "eof"     // 远程关闭
	DisconnectTimeout DisconnectReason = "timeout" // 超时
)

// SessionState 会话状态追踪
type SessionState struct {
	ID               string
	Config           ConnectConfig
	Status           string // "active", "disconnected"
	DisconnectReason string
	// Output 会话首段输出闸门：连接建立瞬间远端就吐出的输出（motd/banner/设备菜单），
	// 在前端监听尚未就绪时先暂存，待前端 TerminalOutputReady 后冲刷，避免首帧丢失。
	Output *terminalOutputGate
}

type ConnectResult struct {
	Success      bool   `json:"success"`
	SessionID    string `json:"sessionId"`
	ConnectionID string `json:"connectionId,omitempty"`
	Message      string `json:"message"`
}

type PatchSyncStatus struct {
	Enabled         bool   `json:"enabled"`
	Configured      bool   `json:"configured"`
	Running         bool   `json:"running"`
	PendingCount    int    `json:"pendingCount"`
	LastSyncAt      string `json:"lastSyncAt,omitempty"`
	LastSyncSuccess bool   `json:"lastSyncSuccess"`
	LastSyncMessage string `json:"lastSyncMessage,omitempty"`
	RemoteURL       string `json:"remoteURL,omitempty"`
	Branch          string `json:"branch,omitempty"`
	// 同步进行中的大致进度（0-100，按阶段推进：拉取 5→40、重建 40→65、逐条推送 65→95）
	Progress      int    `json:"progress"`
	ProgressLabel string `json:"progressLabel,omitempty"`
}

func (a *App) Connect(config ConnectConfig) ConnectResult {
	return a.ConnectWithID(config, "")
}

// autoSaveConnection 连接成功后把端点 ensure 进会话树。
//
// 语义见 connectionstore.EnsureConnectionByEndpoint：端点不存在时按 config.Group
// （"保存到分组"输入）落位新建；已存在则只合入本次拨号验证过的凭据，显示名与
// 位置不动。这里绝不能按端点整节点重写——重连（ReconnectSession）、复制标签
// （DuplicateTerminalSession）重放的是连接时捕获的旧配置，若据此改写树，用户
// 随后的改名/拖拽/分组重命名都会被旧快照还原（旧分组名还会按名字重建文件夹）。
func (a *App) autoSaveConnection(config ConnectConfig) {
	cfg := toRemoteConfig(config)
	if _, err := a.savedSessionMgr.EnsureConnectionByEndpoint(cfg, config.Group); err != nil {
		fmt.Fprintf(os.Stderr, "[WARN] 自动保存会话失败: %v\n", err)
	}
}

// ConnectWithID connects with a specific sessionID (for reconnection)
func (a *App) ConnectWithID(config ConnectConfig, specifiedSessionID string) (result ConnectResult) {
	return a.connectTerminal(config, specifiedSessionID, remote.Dial, nil)
}

func (a *App) connectTerminal(config ConnectConfig, specifiedSessionID string, dial remote.Dialer, expected *SessionState) (result ConnectResult) {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return a.connectTerminalContext(ctx, config, specifiedSessionID, dial, expected)
}

func (a *App) connectTerminalContext(ctx context.Context, config ConnectConfig, specifiedSessionID string, dial remote.Dialer, expected *SessionState) (result ConnectResult) {
	if ctx.Err() != nil {
		return ConnectResult{Message: "连接已取消"}
	}
	sessionID := specifiedSessionID
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	lifetime, err := a.terminalLifecycles.Begin(sessionID)
	if err != nil {
		return ConnectResult{Message: err.Error()}
	}
	stopCancellation := context.AfterFunc(ctx, func() { a.closeSession(sessionID, lifetime, "") })
	defer stopCancellation()
	defer func() {
		if !result.Success {
			lifetime.Finish(nil)
		}
	}()
	if expected != nil {
		valid := false
		lifetime.Apply(func() {
			a.sessionStateMu.RLock()
			defer a.sessionStateMu.RUnlock()
			valid = a.sessionStates[sessionID] == expected && expected.Status == "disconnected"
		})
		if !valid {
			return ConnectResult{Message: "会话已关闭或状态已改变，重连已取消"}
		}
	}
	// ReconnectSession reuses a nonempty session ID; only deliberate new connections count.
	if specifiedSessionID == "" && a.serviceCenter != nil {
		complete := a.serviceCenter.BeginConnection()
		defer func() { complete(result.Success) }()
	}
	// 尝试从 SecretStore 保存密码（如果提供了）
	if config.Password != "" {
		_ = a.secretStore.Set("OpsCopilot-SSH", config.Host+":"+config.User, config.Password)
	}

	// 构造协议无关配置。Wails 边界的驼峰入参必须逐字段转换，原因见 toRemoteConfig。
	clientConfig := toRemoteConfig(config)

	// 保存 Bastion 密码
	if config.Bastion != nil && config.Bastion.Password != "" {
		_ = a.secretStore.Set("OpsCopilot-SSH", config.Bastion.Host+":"+config.Bastion.User, config.Bastion.Password)
	}

	// 通过统一工厂分派:Protocol=="ssh"(或空)走 SSH,"telnet" 走 Telnet。
	// remote 包用注册表,app.go 不直接 import 协议实现包(除类型断言需用
	// *sshclient.Client 的 SSH 路径外)。
	conn, err := dial(&clientConfig)
	if err != nil {
		return ConnectResult{Success: false, Message: fmt.Sprintf("Error connecting: %v", err)}
	}
	pending := &pendingTerminal{close: sync.OnceFunc(func() { _ = conn.Close() })}
	if !lifetime.Apply(func() { a.pendingTerminals.Store(sessionID, pending) }) {
		pending.close()
		return ConnectResult{Message: "页签已关闭，本次连接已取消"}
	}
	defer a.pendingTerminals.CompareAndDelete(sessionID, pending)

	// 启动交互式 shell。按协议与凭据选择启动方式:
	//   - SSH + rootPassword  → StartShellWithSudo(SSH 专属,类型断言到 *sshclient.Client)
	//   - telnet + 有用户名   → StartShellWithAutoLogin(协议无标准认证,自动回填凭据,
	//                          类型断言到 remote.AutoLoginCapable;SSH 不实现该接口)
	//   - 其他                → 普通 StartShell(接口方法)
	// 类型断言失败即回退到普通 StartShell,保证各协议都有合理行为。
	var stdin io.WriteCloser
	var stdout io.Reader

	switch {
	case config.RootPassword != "":
		// SSH+root 密码路径:StartShellWithSudo 仅 SSH 实现。
		if sshConn, ok := conn.(*sshclient.Client); ok {
			stdin, stdout, err = sshConn.StartShellWithSudo(120, 30, config.RootPassword)
		} else {
			stdin, stdout, err = conn.StartShell(120, 30)
		}
	case config.User != "":
		// 有用户名:若协议支持 AutoLoginCapable(当前仅 telnet),自动回填凭据。
		// SSH 不实现该接口,断言失败走普通 StartShell(SSH 用协议内认证,无需此机制)。
		if al, ok := conn.(remote.AutoLoginCapable); ok {
			stdin, stdout, err = al.StartShellWithAutoLogin(120, 30, config.User, config.Password)
		} else {
			stdin, stdout, err = conn.StartShell(120, 30)
		}
	default:
		stdin, stdout, err = conn.StartShell(120, 30)
	}

	if err != nil {
		pending.close()
		return ConnectResult{Success: false, Message: fmt.Sprintf("Error starting shell: %v", err)}
	}

	target, err := a.installTerminal(lifetime, sessionID, config, conn, stdin)
	if err != nil {
		pending.close()
		return ConnectResult{Message: err.Error()}
	}

	// 自动落库到会话树（ensure 语义，详见 autoSaveConnection）
	a.autoSaveConnection(config)

	// 会话共享：记录本次成功登录并异步推送（未启用时 nil 守卫直接返回）
	a.recordSharedLogin(config)

	// 伙伴成长：会话建立事件与 sidecar 使用同一业务结果。
	a.recordCompanion(companion.EventSessionEstablished, "conn:"+sessionID)

	go a.readTerminalSession(target, stdout, func(name string, data interface{}) {
		runtime.EventsEmit(a.ctx, name, data)
	})

	return ConnectResult{Success: true, SessionID: sessionID, ConnectionID: target.connectionID, Message: "Connected"}
}

// ResizeTerminal resizes the PTY for a given session
func (a *App) ResizeTerminal(sessionID string, cols int, rows int) {
	if err := a.sessionMgr.Resize(sessionID, cols, rows); err != nil {
		slog.Warn("resizeTerminal failed to resize session", "session", sessionID, "error", err)
	}
}

func (a *App) Write(sessionID string, data string) {
	a.writeTerminal(sessionID, data, func(name string, value interface{}) { runtime.EventsEmit(a.ctx, name, value) })
}

// recordInput 记录终端输入到录制器
func (a *App) recordInput(sessionID string, data string) {
	if a.coreRecorder == nil {
		return
	}

	// Pass raw data to recorder, which uses LineBuffer to handle ANSI codes and editing
	// Returns the committed line if Enter was pressed
	result, err := a.coreRecorder.AddEvent("terminal_input", data, map[string]interface{}{
		"session_id": sessionID,
	})
	if err != nil {
		// "not recording" 是预期状态：用户未开启故障排查会话时，绝大多数终端输入都不在录制中。
		// 这不是错误，静默忽略，避免每个按键都刷一条 WARN 日志。
		if err.Error() == "not recording" {
			return
		}
		slog.Warn("recordInput error recording input", "error", err)
		return
	}

	// 获取命令提取器
	a.extractorMu.RLock()
	extractor, extractorOk := a.commandExtractors[sessionID]
	a.extractorMu.RUnlock()

	// 如果命令被提交且有内容
	if result.Committed && result.Line != "" {
		runtime.EventsEmit(a.ctx, "script-command-recorded", result.Line)
		slog.Debug("scriptRecording recorded command", "session", sessionID)

		// 设置待匹配的命令前缀（用于检测 Tab 补全修正）
		if extractorOk && extractor != nil {
			extractor.SetPendingInput(result.Line)
		}
	}
}

// StartSession starts a new troubleshooting session
func (a *App) StartSession(problem string) string {
	// TODO: Get list of active context files if available
	contextFiles := []string{}
	session := a.coreRecorder.StartSession(problem, contextFiles)
	return session.ID
}

// StopSession stops the current troubleshooting session, generates conclusion, and saves it
func (a *App) StopSession(rootCause string, conclusion string) string {
	currentSession := a.coreRecorder.GetCurrentSession()
	if currentSession == nil {
		return "Error: No active session"
	}

	// If conclusion is empty, generate it using AI (legacy behavior or fallback)
	if conclusion == "" {
		// Serialize timeline for AI
		timelineBytes, _ := json.Marshal(currentSession.Timeline)
		timelineStr := string(timelineBytes)

		// Generate Conclusion using AI
		var err error
		conclusion, err = a.aiService.GenerateConclusion(timelineStr, rootCause)
		if err != nil {
			slog.Error("failed to generate conclusion", "error", err)
			conclusion = "Failed to generate conclusion via AI."
		}
	}

	// Stop and Save Session (JSON)
	writeCase := func() error { return a.coreRecorder.StopSession(rootCause, conclusion) }
	var caseErr error
	if a.achievements != nil && strings.TrimSpace(rootCause) != "" && strings.TrimSpace(conclusion) != "" && conclusion != "Failed to generate conclusion via AI." {
		caseErr = a.achievements.Do(social.MedalCaseCompleted, currentSession.ID, true, writeCase)
	} else {
		caseErr = writeCase()
	}
	if err := caseErr; err != nil {
		return fmt.Sprintf("Error saving session: %v", err)
	}

	// Append to troubleshooting_history.md in docs directory
	if err := a.appendConclusionToDocs(conclusion); err != nil {
		slog.Error("failed to append conclusion to docs", "error", err)
		return fmt.Sprintf("Session saved, but failed to update history docs: %v", err)
	}

	return conclusion
}

// CancelSession 取消当前故障排查会话（不保存，仅清除状态）
func (a *App) CancelSession() string {
	if err := a.coreRecorder.CancelSession(); err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return "cancelled"
}

// ServiceInfo 前端选择用的微服务信息
type ServiceInfo struct {
	Name    string       `json:"name"`
	Modules []ModuleInfo `json:"modules"`
}

// ModuleInfo 前端选择用的模块信息
type ModuleInfo struct {
	Name     string `json:"name"`
	FileName string `json:"fileName"`
}

// GetCatalogServices 返回 Catalog 中的 service/module 结构供前端选择
func (a *App) GetCatalogServices() []ServiceInfo {
	catalog := a.aiService.GetCatalog()

	// 如果 Catalog 为空，尝试重新构建一次（可能是首次启动时构建时机问题）
	if catalog == nil || len(catalog.Services) == 0 {
		knowledgeDir := a.resolveKnowledgeBase()
		slog.Info("GetCatalogServices: catalog empty, rebuilding", "knowledgeDir", knowledgeDir)
		if knowledgeDir != "" {
			if err := a.aiService.UpdateCatalog(knowledgeDir); err != nil {
				slog.Error("GetCatalogServices: failed to rebuild catalog", "error", err)
			} else {
				catalog = a.aiService.GetCatalog()
				slog.Info("GetCatalogServices: catalog rebuilt", "services", len(catalog.Services))
			}
		}
	}

	if catalog == nil {
		slog.Warn("GetCatalogServices: catalog is nil after rebuild attempt")
		return []ServiceInfo{} // 返回空数组而不是 nil，方便前端处理
	}

	result := make([]ServiceInfo, 0, len(catalog.Services))
	for _, svc := range catalog.Services {
		info := ServiceInfo{
			Name:    svc.Name,
			Modules: make([]ModuleInfo, 0, len(svc.Modules)),
		}
		for _, mod := range svc.Modules {
			// 从模块的场景条目中获取关联的文件名
			fileName := ""
			if len(mod.Scenarios) > 0 {
				fileName = mod.Scenarios[0].File
			}
			info.Modules = append(info.Modules, ModuleInfo{
				Name:     mod.Name,
				FileName: fileName,
			})
		}
		result = append(result, info)
	}
	slog.Info("GetCatalogServices: returning", "services", len(result))
	return result
}

// ArchiveSession 归档排查会话到指定文件
func (a *App) ArchiveSession(rootCause string, conclusion string, service string, module string, targetFile string) (response string) {
	done := a.beginUsage("gui_archive")
	defer func() {
		var status struct {
			Success bool `json:"success"`
		}
		if json.Unmarshal([]byte(response), &status) == nil && status.Success {
			done("success")
		} else {
			done("failure")
		}
	}()
	currentSession := a.coreRecorder.GetCurrentSession()
	if currentSession == nil {
		return toJSONError("No active session")
	}

	// 如果 conclusion 为空 → 调用 AI 生成
	if conclusion == "" {
		timelineBytes, err := json.Marshal(currentSession.Timeline)
		if err != nil {
			slog.Error("failed to marshal timeline", "error", err)
			return toJSONError("Failed to serialize timeline")
		}
		timelineStr := string(timelineBytes)
		conclusion, err = a.aiService.GenerateConclusion(timelineStr, rootCause)
		if err != nil {
			slog.Error("failed to generate conclusion", "error", err)
			return toJSONError("Failed to generate conclusion")
		}
	}

	// 追加归档记录到知识库文件
	knowledgeDir := a.resolveKnowledgeBase()
	archivedAt := time.Now()
	input := &knowledge.ArchiveInput{
		Session:    currentSession,
		Conclusion: conclusion,
		Service:    service,
		Module:     module,
		FilePath:   targetFile,
	}
	input.Record = knowledge.BuildArchiveRecord(input, archivedAt)

	var pendingStore *patchstore.PendingStore
	var patch *patchstore.Patch
	if store := a.getPatchStore(); store != nil {
		pendingStore = a.newPendingPatchStore()
		patch = a.buildArchivePatch(input, archivedAt)
		if err := pendingStore.Save(*patch); err != nil {
			slog.Error("failed to save pending patch", "error", err, "service", input.Service, "module", input.Module)
			return toJSONError("Failed to queue patch for sync")
		}
	}

	var relPath string
	var archiveErr error
	writeArchive := func() error { relPath, archiveErr = knowledge.AppendRecord(knowledgeDir, input); return archiveErr }
	var err error
	if a.achievements != nil && currentSession.ID != "" && strings.TrimSpace(conclusion) != "" {
		err = a.achievements.Do(social.MedalKnowledgeArchive, currentSession.ID, true, writeArchive)
	} else {
		err = writeArchive()
	}
	if err != nil {
		if archiveErr != nil && pendingStore != nil && patch != nil {
			if rmErr := pendingStore.Delete(*patch); rmErr != nil {
				slog.Warn("failed to rollback pending patch after archive failure", "error", rmErr, "patch_id", patch.ID)
			}
		}
		slog.Error("failed to archive session", "error", err)
		return toJSONError("Failed to archive session")
	}

	// 保留 recorder JSON 保存
	writeCase := func() error { return a.coreRecorder.StopSession(rootCause, conclusion) }
	var caseErr error
	if a.achievements != nil && strings.TrimSpace(rootCause) != "" && strings.TrimSpace(conclusion) != "" && conclusion != "Failed to generate conclusion via AI." {
		caseErr = a.achievements.Do(social.MedalCaseCompleted, currentSession.ID, true, writeCase)
	} else {
		caseErr = writeCase()
	}
	if err := caseErr; err != nil {
		slog.Error("failed to save session recording", "error", err)
	}

	// 重建 Catalog
	if err := a.aiService.UpdateCatalog(knowledgeDir); err != nil {
		slog.Error("failed to update catalog after archive", "error", err)
	}

	slog.Info("archiveSession archived", "path", relPath)

	// 上传补丁到共享存储（异步，不阻塞归档）
	if store := a.getPatchStore(); store != nil && pendingStore != nil && patch != nil {
		go a.uploadPatch(store, pendingStore, *patch)
	}

	result, _ := json.Marshal(map[string]interface{}{
		"success":    true,
		"conclusion": conclusion,
		"filePath":   relPath,
	})
	return string(result)
}

// toJSONError 返回标准错误 JSON
func toJSONError(msg string) string {
	result, _ := json.Marshal(map[string]interface{}{
		"success": false,
		"error":   msg,
	})
	return string(result)
}

// appendConclusionToDocs appends the conclusion to the troubleshooting history markdown file
func (a *App) appendConclusionToDocs(conclusion string) error {
	docsDir := a.resolveKnowledgeBase()
	historyFile := filepath.Join(docsDir, "troubleshooting_history.md")

	// Ensure docs directory exists (it should, but just in case)
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		return fmt.Errorf("failed to create docs directory: %w", err)
	}

	f, err := os.OpenFile(historyFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("failed to open history file: %w", err)
	}
	defer f.Close()

	// Add timestamp header
	timestamp := time.Now().Format("2006-01-02 15:04:05")
	entry := fmt.Sprintf("\n\n## 故障记录 [%s]\n\n%s\n\n---\n", timestamp, conclusion)

	if _, err := f.WriteString(entry); err != nil {
		return fmt.Errorf("failed to write to history file: %w", err)
	}

	return nil
}

func (a *App) Broadcast(sessionIDs []string, data string) {
	if len(sessionIDs) == 0 {
		return
	}
	accepted := a.sessionMgr.BroadcastAccepted(sessionIDs, data)

	// Record broadcast input using specialized method for deduplication
	if a.coreRecorder != nil && len(accepted) > 0 {
		a.coreRecorder.AddBroadcastInput(accepted, data)
	}
}

func (a *App) CloseSession(sessionID string) {
	a.closeSession(sessionID, nil, "")
}
func (a *App) closeSession(sessionID string, lifetime *session.Lifetime, expectedConnection string) bool {
	var removed *session.Session
	var pending *pendingTerminal
	var transports []*filetransfer.RootRelayTransport
	cleanup := func() {
		a.cancelAssistantTarget(sessionID, "")
		if value, ok := a.pendingTerminals.LoadAndDelete(sessionID); ok {
			pending = value.(*pendingTerminal)
		}
		a.terminalControlService().Detach(sessionID, nil)
		removed = a.sessionMgr.TakeIf(sessionID, nil)
		transports = a.takeRelayTransports(sessionID)
		a.sessionStateMu.Lock()
		if state := a.sessionStates[sessionID]; state != nil && state.Output != nil {
			state.Output.close()
		}
		delete(a.sessionStates, sessionID)
		a.sessionStateMu.Unlock()
		a.extractorMu.Lock()
		delete(a.commandExtractors, sessionID)
		a.extractorMu.Unlock()
		a.activeConfigsMu.Lock()
		delete(a.activeConfigs, sessionID)
		a.activeConfigsMu.Unlock()
	}
	closed := true
	if lifetime != nil {
		closed = lifetime.Finish(cleanup)
	} else if expectedConnection != "" {
		closed = a.terminalLifecycles.CloseMatching(sessionID, func() bool {
			_, err := a.terminalControlService().Inspect(terminalcontrol.Target{SessionID: sessionID, ConnectionID: expectedConnection}, terminalcontrol.ReadOptions{Limit: 1})
			return err == nil
		}, cleanup)
	} else {
		a.terminalLifecycles.Close(sessionID, cleanup)
	}
	if pending != nil {
		pending.close()
	}
	for _, transport := range transports {
		transport.Close()
	}
	if removed != nil && removed.Conn != nil {
		_ = removed.Conn.Close()
	}
	return closed
}

func (a *App) ParseIntent(input string) ([]ConnectConfig, error) {
	configs, err := a.aiService.ParseConnectIntent(input)
	if err != nil {
		return nil, err
	}

	// Convert pkg/sshclient.ConnectConfig to App.ConnectConfig
	var result []ConnectConfig
	for _, c := range configs {
		appConfig := ConnectConfig{
			Name:         c.Name,
			Protocol:     c.Protocol,
			Host:         c.Host,
			Port:         c.Port,
			User:         c.User,
			Password:     c.Password,
			RootPassword: c.RootPassword,
		}

		if c.Bastion != nil {
			appConfig.Bastion = &ConnectConfig{
				Name:     c.Bastion.Name,
				Protocol: c.Bastion.Protocol,
				Host:     c.Bastion.Host,
				Port:     c.Bastion.Port,
				User:     c.Bastion.User,
				Password: c.Bastion.Password,
			}
		}

		result = append(result, appConfig)
	}

	return result, nil
}

// resolveKnowledgeBase finds the knowledge base directory
// Priority:
// 1. Configured Directory (if set)
// 2. "docs" in Executable Directory
// 3. "docs" in Working Directory
// 4. "knowledge" in Executable Directory
// 5. "knowledge" in Working Directory
func (a *App) resolveKnowledgeBase() string {
	// 1. Configured Directory
	if configuredDir := a.configMgr.Config.Docs.Dir; configuredDir != "" {
		if _, err := os.Stat(configuredDir); err == nil {
			return configuredDir
		}
		// If configured dir is invalid, fall through to auto-discovery
		slog.Warn("configured docs directory not found, falling back to auto-discovery", "dir", configuredDir)
	}

	candidates := []string{"docs", "knowledge"}
	pathsToCheck := []string{}

	// 1. Executable Directory
	if execPath, err := os.Executable(); err == nil {
		pathsToCheck = append(pathsToCheck, filepath.Dir(execPath))
	}

	// 2. Working Directory
	if wd, err := os.Getwd(); err == nil {
		pathsToCheck = append(pathsToCheck, wd)
	}

	for _, dirName := range candidates {
		for _, basePath := range pathsToCheck {
			fullPath := filepath.Join(basePath, dirName)
			if info, err := os.Stat(fullPath); err == nil && info.IsDir() {
				return fullPath
			}
		}
	}

	return "docs"
}

// AskAI handles the Q&A request from frontend
func (a *App) AskAI(question string) string {
	// 1. Resolve knowledge directory
	knowledgeDir := a.resolveKnowledgeBase()

	// 2. Call AIService with Agent mode
	answer, err := a.aiService.AskWithContext(a.ctx, question, knowledgeDir)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}

	return answer
}

// AskTroubleshoot handles the troubleshooting request from frontend
func (a *App) AskTroubleshoot(problem string) (response string) {
	done := a.beginUsage("gui_diagnose")
	defer func() {
		if strings.HasPrefix(response, "Error:") {
			if a.ctx != nil && errors.Is(a.ctx.Err(), context.Canceled) {
				done("cancelled")
			} else {
				done("failure")
			}
		} else {
			done("success")
		}
	}()
	knowledgeDir := a.resolveKnowledgeBase()
	slog.Info("askTroubleshoot problem", "problem", problem)
	answer, err := a.aiService.AskTroubleshoot(a.ctx, problem, knowledgeDir)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return answer
}

func (a *App) GetSettings() config.AppConfig {
	if err := a.configMgr.Load(); err != nil {
		slog.Warn("settings refresh failed", "error", err)
	}
	return *a.configMgr.Config
}

func (a *App) GetPatchSyncStatus() string {
	a.refreshPatchSyncStatusConfig()
	status := a.getPatchSyncStatusSnapshot()
	data, _ := json.Marshal(status)
	return string(data)
}

// RetryPatchSync 手动触发一次补丁同步（异步执行，立即返回；
// 进度与结果通过 GetPatchSyncStatus 查询，与 RetrySessionShareSync 同模式）。
func (a *App) RetryPatchSync() string {
	store := a.getPatchStore()
	if store == nil {
		a.refreshPatchSyncStatusConfig()
		return "补丁同步未启用或未配置 Git 仓库"
	}
	if a.patchSyncing.Load() {
		return "" // 已在同步中，不重复触发
	}
	go func() {
		if err := a.runPatchSync(store); err != nil {
			slog.Warn("patch sync: manual sync failed", "error", err)
		}
	}()
	return ""
}

// --- 知识库浏览器 API ---

// GetKnowledgeTree 返回完整的 Catalog JSON（服务>模块>场景树）
func (a *App) GetKnowledgeTree() string {
	catalog := a.aiService.GetCatalog()
	if catalog == nil || len(catalog.Services) == 0 {
		knowledgeDir := a.resolveKnowledgeBase()
		if knowledgeDir != "" {
			if err := a.aiService.UpdateCatalog(knowledgeDir); err != nil {
				slog.Error("GetKnowledgeTree: failed to build catalog", "error", err)
			} else {
				catalog = a.aiService.GetCatalog()
			}
		}
	}
	if catalog == nil {
		return `{"version":0,"services":[]}`
	}
	data, err := json.Marshal(catalog)
	if err != nil {
		return `{"version":0,"services":[]}`
	}
	return string(data)
}

// GetKnowledgeFileContent 读取知识库中指定文件的内容
func (a *App) GetKnowledgeFileContent(relPath string) string {
	knowledgeDir := a.resolveKnowledgeBase()
	if knowledgeDir == "" {
		return toJSONError("知识库未找到")
	}
	content, err := knowledge.ReadFile(knowledgeDir, relPath)
	if err != nil {
		result, _ := json.Marshal(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return string(result)
	}
	result, _ := json.Marshal(map[string]interface{}{
		"success": true,
		"content": content,
	})
	a.CountServiceUsage("gui_knowledge_opened")
	a.recordKnowledgeRead(knowledgeDir, relPath, content)
	return string(result)
}

// GetKnowledgeScenarioContent 按行范围读取文件中的指定场景段落
func (a *App) GetKnowledgeScenarioContent(relPath string, lineStart int, lineEnd int) string {
	knowledgeDir := a.resolveKnowledgeBase()
	if knowledgeDir == "" {
		return toJSONError("知识库未找到")
	}
	content, err := knowledge.ReadFile(knowledgeDir, relPath)
	if err != nil {
		result, _ := json.Marshal(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return string(result)
	}
	lines := strings.Split(content, "\n")
	if lineStart < 1 || lineEnd < lineStart || lineStart > len(lines) {
		return toJSONError("知识段落范围无效")
	}
	start := lineStart - 1
	if start < 0 {
		start = 0
	}
	end := lineEnd
	if end > len(lines) {
		end = len(lines)
	}
	if start >= len(lines) {
		start = len(lines)
	}
	section := strings.Join(lines[start:end], "\n")
	result, _ := json.Marshal(map[string]interface{}{
		"success": true,
		"content": section,
	})
	a.CountServiceUsage("gui_knowledge_opened")
	a.recordKnowledgeRead(knowledgeDir, relPath, section)
	return string(result)
}

// GetPatchFeedback 获取某个 patch 的所有评分和 Issue
func (a *App) GetPatchFeedback(patchID string) string {
	fs := a.feedbackStore
	if fs == nil {
		return `{"feedback":[]}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	feedback, err := fs.GetFeedback(ctx, patchID)
	if err != nil {
		slog.Error("GetPatchFeedback failed", "error", err, "patchID", patchID)
		return `{"feedback":[]}`
	}
	result, _ := json.Marshal(map[string]interface{}{
		"feedback": feedback,
	})
	return string(result)
}

// RatePatch 为当前用户对某个 patch 提交评分
func (a *App) RatePatch(patchID string, score int, comment string) string {
	if score < 1 || score > 5 {
		return toJSONError("评分必须在 1-5 之间")
	}

	user := a.getCurrentUser()

	fs := a.feedbackStore
	if fs == nil {
		return toJSONError("反馈存储未启用")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 查找该用户已有的反馈（保留 issues）
	existing, err := fs.GetFeedback(ctx, patchID)
	if err != nil {
		slog.Error("RatePatch: failed to get existing feedback", "error", err, "patchID", patchID)
		return toJSONError("获取已有反馈失败")
	}
	var fb patchstore.UserFeedback
	for _, e := range existing {
		if e.User == user {
			fb = e
			break
		}
	}
	if fb.PatchID == "" {
		fb = patchstore.UserFeedback{
			PatchID: patchID,
			User:    user,
		}
	}
	fb.Rating = &patchstore.Rating{
		Score:     score,
		Comment:   comment,
		Timestamp: time.Now(),
	}

	if err := fs.SaveFeedback(ctx, fb); err != nil {
		slog.Error("RatePatch failed", "error", err, "patchID", patchID)
		return toJSONError(fmt.Sprintf("评分保存失败: %v", err))
	}

	result, _ := json.Marshal(map[string]interface{}{"success": true})
	return string(result)
}

// ReportPatchIssue 为某个 patch 提交 Issue
func (a *App) ReportPatchIssue(patchID string, issueType string, priority string, title string, description string) string {
	if strings.TrimSpace(title) == "" {
		return toJSONError("标题不能为空")
	}
	if len(description) > 5000 {
		return toJSONError("描述过长")
	}
	validTypes := map[string]bool{"bug": true, "outdated": true, "suggestion": true}
	if !validTypes[issueType] {
		return toJSONError("无效的 Issue 类型")
	}
	validPriorities := map[string]bool{"high": true, "medium": true, "low": true}
	if !validPriorities[priority] {
		return toJSONError("无效的优先级")
	}

	user := a.getCurrentUser()

	fs := a.feedbackStore
	if fs == nil {
		return toJSONError("反馈存储未启用")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	issue := patchstore.Issue{
		ID:          shortUUID(),
		Type:        issueType,
		Priority:    priority,
		Title:       title,
		Description: description,
		Reporter:    user,
		Status:      "open",
		Timestamp:   time.Now(),
	}

	// 查找该用户已有的反馈（保留 rating）
	existing, err := fs.GetFeedback(ctx, patchID)
	if err != nil {
		slog.Error("ReportPatchIssue: failed to get existing feedback", "error", err, "patchID", patchID)
		return toJSONError("获取已有反馈失败")
	}
	var fb patchstore.UserFeedback
	for _, e := range existing {
		if e.User == user {
			fb = e
			break
		}
	}
	if fb.PatchID == "" {
		fb = patchstore.UserFeedback{
			PatchID: patchID,
			User:    user,
		}
	}
	fb.Issues = append(fb.Issues, issue)

	if err := fs.SaveFeedback(ctx, fb); err != nil {
		slog.Error("ReportPatchIssue failed", "error", err, "patchID", patchID)
		return toJSONError(fmt.Sprintf("Issue 提交失败: %v", err))
	}

	result, _ := json.Marshal(map[string]interface{}{
		"success": true,
		"issueId": issue.ID,
	})
	return string(result)
}

// UpdatePatchIssueStatus 更新 Issue 的状态
func (a *App) UpdatePatchIssueStatus(patchID string, issueID string, status string) string {
	validStatuses := map[string]bool{"open": true, "resolved": true, "wontfix": true}
	if !validStatuses[status] {
		return toJSONError("无效的状态")
	}

	fs := a.feedbackStore
	if fs == nil {
		return toJSONError("反馈存储未启用")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := fs.UpdateIssueStatus(ctx, patchID, issueID, status); err != nil {
		return toJSONError(fmt.Sprintf("更新失败: %v", err))
	}

	result, _ := json.Marshal(map[string]interface{}{"success": true})
	return string(result)
}

// getCurrentUser 获取当前用户名（用于评分/Issue 的提交者标识）
func (a *App) getCurrentUser() string {
	if u, err := os.UserHomeDir(); err == nil {
		username := filepath.Base(u)
		if username != "" && username != "." {
			return username
		}
	}
	if u := os.Getenv("USERNAME"); u != "" {
		return u
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "unknown"
}

// shortUUID 生成 8 位短 UUID
func shortUUID() string {
	return strings.ReplaceAll(uuid.New().String()[:8], "-", "")
}

// initFeedbackStore 根据补丁存储配置初始化反馈存储
func (a *App) initFeedbackStore() {
	cfg := a.configMgr.Config.PatchStore
	if !cfg.Enabled || strings.TrimSpace(cfg.RemoteURL) == "" {
		a.feedbackStore = nil
		return
	}

	branch := cfg.Branch
	if branch == "" {
		branch = "main"
	}

	localDir := filepath.Join(filepath.Dir(a.configMgr.Config.Log.Dir), "patchstore")
	a.feedbackStore = patchstore.NewGitFeedbackStore(localDir, cfg.RemoteURL, branch)
	slog.Info("feedback store initialized", "dir", localDir, "remote", cfg.RemoteURL, "branch", branch)
}

func (a *App) SaveSettings(cfg config.AppConfig) string {
	cfg.AssistantRuntime.Executable = strings.TrimSpace(cfg.AssistantRuntime.Executable)
	if cfg.AssistantRuntime.Kind != "" && cfg.AssistantRuntime.Kind != "icode" && cfg.AssistantRuntime.Kind != "opencode" && cfg.AssistantRuntime.Kind != "custom" && cfg.AssistantRuntime.Kind != "codeagent" {
		return "不支持的 Agent 底座"
	}
	if len(cfg.AssistantRuntime.AgentEnv) > 32 {
		return "Agent 环境变量最多支持 32 个"
	}
	for name, value := range cfg.AssistantRuntime.AgentEnv {
		if strings.TrimSpace(name) == "" || len(name) > 128 || len(value) > 4096 {
			return "Agent 环境变量配置无效"
		}
	}
	if len(cfg.AssistantRuntime.CustomAgents) > 32 {
		return "自定义 Agent 配置最多支持 32 个"
	}
	seenAgents := map[string]bool{}
	for _, agent := range cfg.AssistantRuntime.CustomAgents {
		if strings.TrimSpace(agent.ID) == "" || len(agent.ID) > 128 || len(agent.Name) > 128 || len(agent.Executable) > 4096 || len(agent.Arguments) > 64 || seenAgents[agent.ID] {
			return "自定义 Agent 配置无效"
		}
		for _, argument := range agent.Arguments {
			if len(argument) > 4096 {
				return "Agent 启动参数过长"
			}
		}
		seenAgents[agent.ID] = true
	}
	if cfg.AssistantRuntime.CustomAgentID != "" && !seenAgents[cfg.AssistantRuntime.CustomAgentID] {
		return "所选 Agent 配置不存在"
	}
	cfg.Terminal = config.NormalizeTerminalConfig(cfg.Terminal)
	cfg.Appearance = config.NormalizeAppearanceConfig(cfg.Appearance)
	cfg.PatchStore.Type = "git"
	cfg.PatchStore.RemoteURL = strings.TrimSpace(cfg.PatchStore.RemoteURL)
	cfg.PatchStore.Branch = strings.TrimSpace(cfg.PatchStore.Branch)
	if cfg.PatchStore.Branch == "" {
		cfg.PatchStore.Branch = "main"
	}
	cfg.SessionShare.RemoteURL = strings.TrimSpace(cfg.SessionShare.RemoteURL)
	cfg.SessionShare.Branch = strings.TrimSpace(cfg.SessionShare.Branch)
	if cfg.SessionShare.Branch == "" {
		cfg.SessionShare.Branch = "main"
	}
	cfg.SessionShare.SecretKey = strings.TrimSpace(cfg.SessionShare.SecretKey)

	// Update config in memory
	previousConfig := *a.configMgr.Config
	*a.configMgr.Config = cfg

	// Finish the independently stored rules before committing the feature flag.
	if err := a.configMgr.SetHighlightRules(cfg.HighlightRules); err != nil {
		*a.configMgr.Config = previousConfig
		return err.Error()
	}

	// Save to disk
	if err := a.configMgr.Save(); err != nil {
		*a.configMgr.Config = previousConfig
		return fmt.Sprintf("Failed to save settings: %v", err)
	}
	// Shared-file merge may preserve edits made by another host.
	cfg = *a.configMgr.Config
	if a.companion != nil {
		a.companion.SetEnabled(cfg.Experimental.CompanionEnabled)
	}
	if a.achievements != nil {
		a.achievements.SetEnabled(cfg.Experimental.CompanionEnabled)
	}

	// Update AI Service Provider
	llmConfig := cfg.LLM
	fastModel := llmConfig.FastModel
	if fastModel == "" {
		fastModel = llmConfig.Model
	}
	if fastModel == "" {
		fastModel = "deepseek-chat"
	}
	complexModel := llmConfig.ComplexModel
	if complexModel == "" {
		complexModel = "glm46"
	}
	fastProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, fastModel)
	complexProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, complexModel)
	a.aiService.UpdateProviders(fastProvider, complexProvider)

	// 如果知识库目录发生变化，重建 Catalog
	newDir := a.resolveKnowledgeBase()
	if err := a.aiService.UpdateCatalog(newDir); err != nil {
		slog.Warn("app failed to rebuild knowledge catalog", "error", err)
	} else if a.aiService.GetCatalog() != nil {
		slog.Info("app knowledge catalog rebuilt", "scenarios", a.aiService.GetCatalog().TotalScenarios())
	}

	// 让补丁同步配置在保存后立即生效
	a.initPatchStore()
	a.initFeedbackStore()

	// 让会话共享配置在保存后立即生效
	a.initSessionShareStore()

	return ""
}

// SaveTerminalConfig persists terminal appearance and behavior settings without
// rebuilding unrelated services. It is used by the status bar and terminal
// keyboard/mouse shortcuts, which can update the font size frequently.
func (a *App) SaveTerminalConfig(cfg config.TerminalConfig) string {
	a.configMgr.Config.Terminal = config.NormalizeTerminalConfig(cfg)
	if err := a.configMgr.Save(); err != nil {
		return fmt.Sprintf("Failed to save terminal settings: %v", err)
	}
	return ""
}

// GetCommandWhitelist 获取命令白名单配置
func (a *App) GetCommandWhitelist() (*security.WhitelistConfig, error) {
	if a.whitelistMgr == nil {
		return nil, fmt.Errorf("白名单管理器未初始化")
	}
	return a.whitelistMgr.GetConfig(), nil
}

// SaveCommandWhitelist 保存白名单配置
func (a *App) SaveCommandWhitelist(config security.WhitelistConfig) error {
	if a.whitelistMgr == nil {
		return fmt.Errorf("白名单管理器未初始化")
	}
	return a.whitelistMgr.UpdateConfig(&config)
}

// GetPoliciesForIP 查询指定 IP 命中的所有白名单策略
// 用于 UI 反向查询:输入服务器 IP,看它适用哪些策略
func (a *App) GetPoliciesForIP(ip string) ([]security.Policy, error) {
	if a.whitelistMgr == nil {
		return nil, fmt.Errorf("白名单管理器未初始化")
	}
	return a.whitelistMgr.GetPoliciesForIP(ip), nil
}

// GetFileAccessConfig 获取文件访问控制配置
func (a *App) GetFileAccessConfig() (*security.FileAccessConfig, error) {
	if a.fileAccessMgr == nil {
		return nil, fmt.Errorf("文件访问控制管理器未初始化")
	}
	return a.fileAccessMgr.GetConfig(), nil
}

// SaveFileAccessConfig 保存文件访问控制配置
func (a *App) SaveFileAccessConfig(config security.FileAccessConfig) error {
	if a.fileAccessMgr == nil {
		return fmt.Errorf("文件访问控制管理器未初始化")
	}
	return a.fileAccessMgr.UpdateConfig(&config)
}

func (a *App) ImportConfigFromDirectory(dirPath string) string {
	if err := a.configMgr.ImportFromDirectory(dirPath); err != nil {
		msg := a.configMgr.LastImportMessage()
		if msg != "" {
			return msg
		}
		return fmt.Sprintf("导入失败: %v", err)
	}

	cfg := *a.configMgr.Config
	llmConfig := cfg.LLM
	fastModel := llmConfig.FastModel
	if fastModel == "" {
		fastModel = llmConfig.Model
	}
	if fastModel == "" {
		fastModel = "deepseek-chat"
	}
	complexModel := llmConfig.ComplexModel
	if complexModel == "" {
		complexModel = "glm46"
	}
	fastProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, fastModel)
	complexProvider := llm.NewOpenAIProvider(llmConfig.APIKey, llmConfig.BaseURL, complexModel)
	a.aiService.UpdateProviders(fastProvider, complexProvider)

	if err := a.savedSessionMgr.Load(); err != nil {
		slog.Error("failed to reload sessions after import", "error", err)
	}

	return a.configMgr.LastImportMessage()
}

type ftResponse struct {
	OK      bool                         `json:"ok"`
	Message string                       `json:"message,omitempty"`
	Error   *filetransfer.TransferError  `json:"error,omitempty"`
	TaskID  string                       `json:"taskId,omitempty"`
	Entries []filetransfer.Entry         `json:"entries,omitempty"`
	Entry   *filetransfer.Entry          `json:"entry,omitempty"`
	Result  *filetransfer.TransferResult `json:"result,omitempty"`
}

type localFSResponse struct {
	OK      bool                        `json:"ok"`
	Message string                      `json:"message,omitempty"`
	Error   *filetransfer.TransferError `json:"error,omitempty"`
	Entries []filetransfer.Entry        `json:"entries,omitempty"`
	Entry   *filetransfer.Entry         `json:"entry,omitempty"`
}

type remoteFSResponse struct {
	OK      bool                        `json:"ok"`
	Message string                      `json:"message,omitempty"`
	Error   *filetransfer.TransferError `json:"error,omitempty"`
	Content string                      `json:"content,omitempty"`
}

func (a *App) LocalList(localPath string) string {
	p := strings.TrimSpace(localPath)
	if p == "" || p == "." {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			p = home
		} else if wd, err := os.Getwd(); err == nil && wd != "" {
			p = wd
		} else {
			p = "."
		}
	}
	p = filepath.Clean(p)

	entries, err := os.ReadDir(p)
	if err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}

	out := make([]filetransfer.Entry, 0, len(entries))
	for _, de := range entries {
		fi, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, filetransfer.Entry{
			Path:    filepath.Join(p, de.Name()),
			Name:    de.Name(),
			IsDir:   de.IsDir(),
			Size:    fi.Size(),
			Mode:    uint32(fi.Mode()),
			ModTime: fi.ModTime(),
		})
	}
	return mustJSON(localFSResponse{OK: true, Entries: out})
}

func (a *App) LocalStat(localPath string) string {
	p := filepath.Clean(strings.TrimSpace(localPath))
	if p == "" {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "路径为空"}})
	}
	fi, err := os.Stat(p)
	if err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	e := filetransfer.Entry{
		Path:    p,
		Name:    filepath.Base(p),
		IsDir:   fi.IsDir(),
		Size:    fi.Size(),
		Mode:    uint32(fi.Mode()),
		ModTime: fi.ModTime(),
	}
	return mustJSON(localFSResponse{OK: true, Entry: &e})
}

func (a *App) LocalMkdir(localPath string) string {
	p := filepath.Clean(strings.TrimSpace(localPath))
	if p == "" {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "路径为空"}})
	}
	if err := os.MkdirAll(p, 0755); err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	return mustJSON(localFSResponse{OK: true})
}

func (a *App) LocalRemove(localPath string) string {
	p := filepath.Clean(strings.TrimSpace(localPath))
	if p == "" {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "路径为空"}})
	}
	if err := os.RemoveAll(p); err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	return mustJSON(localFSResponse{OK: true})
}

func (a *App) LocalRename(oldPath, newPath string) string {
	oldP := filepath.Clean(strings.TrimSpace(oldPath))
	newP := filepath.Clean(strings.TrimSpace(newPath))
	if oldP == "" || newP == "" {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "路径为空"}})
	}
	if err := os.Rename(oldP, newP); err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	return mustJSON(localFSResponse{OK: true})
}

func (a *App) LocalCopy(src, dst string) string {
	srcP := filepath.Clean(strings.TrimSpace(src))
	dstP := filepath.Clean(strings.TrimSpace(dst))
	if srcP == "" || dstP == "" {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "路径为空"}})
	}

	srcFile, err := os.Open(srcP)
	if err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer srcFile.Close()

	fi, err := srcFile.Stat()
	if err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	if fi.IsDir() {
		return mustJSON(localFSResponse{OK: false, Error: &filetransfer.TransferError{Code: "IS_DIR", Message: "不支持复制目录"}})
	}

	dstFile, err := os.Create(dstP)
	if err != nil {
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer dstFile.Close()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		os.Remove(dstP)
		return mustJSON(localFSResponse{OK: false, Error: toTransferErr(err)})
	}

	return mustJSON(localFSResponse{OK: true})
}

func (a *App) FTRemoteMkdir(sessionID, remotePath string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		if err := relay.Mkdir(context.Background(), remotePath); err != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}

	tr := filetransfer.NewSFTPTransport(info.client)
	if err := tr.Mkdir(context.Background(), remotePath); err != nil {
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if !a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		shell := a.getShellTransport(sessionID, info.client)
		if shellErr := shell.Mkdir(context.Background(), remotePath); shellErr != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(shellErr)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}
	return mustJSON(remoteFSResponse{OK: true})
}

func (a *App) FTRemoteRename(sessionID, oldPath, newPath string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		if err := relay.Rename(context.Background(), oldPath, newPath); err != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}

	tr := filetransfer.NewSFTPTransport(info.client)
	if err := tr.Rename(context.Background(), oldPath, newPath); err != nil {
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if !a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		shell := a.getShellTransport(sessionID, info.client)
		if shellErr := shell.Rename(context.Background(), oldPath, newPath); shellErr != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(shellErr)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}
	return mustJSON(remoteFSResponse{OK: true})
}

func (a *App) FTRemoteRemove(sessionID, remotePath string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		if err := relay.Remove(context.Background(), remotePath, true); err != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}

	tr := filetransfer.NewSFTPTransport(info.client)
	if err := tr.Remove(context.Background(), remotePath, true); err != nil {
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if !a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		shell := a.getShellTransport(sessionID, info.client)
		if shellErr := shell.Remove(context.Background(), remotePath, true); shellErr != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(shellErr)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}
	return mustJSON(remoteFSResponse{OK: true})
}

func (a *App) FTRemoteReadFile(sessionID, remotePath string, maxBytes int64) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		b, err := relay.ReadFile(context.Background(), remotePath, maxBytes)
		if err != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		return mustJSON(remoteFSResponse{OK: true, Content: string(b)})
	}

	tr := filetransfer.NewSFTPTransport(info.client)
	b, err := tr.ReadFile(context.Background(), remotePath, maxBytes)
	if err != nil {
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if !a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		shell := a.getShellTransport(sessionID, info.client)
		content, shellErr := shell.ReadFile(context.Background(), remotePath, maxBytes)
		if shellErr != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(shellErr)})
		}
		return mustJSON(remoteFSResponse{OK: true, Content: string(content)})
	}
	return mustJSON(remoteFSResponse{OK: true, Content: string(b)})
}

func (a *App) FTRemoteWriteFile(sessionID, remotePath string, content string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		if err := relay.WriteFile(context.Background(), remotePath, []byte(content)); err != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}

	tr := filetransfer.NewSFTPTransport(info.client)
	if err := tr.WriteFile(context.Background(), remotePath, []byte(content)); err != nil {
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if !a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(err)})
		}
		shell := a.getShellTransport(sessionID, info.client)
		if shellErr := shell.WriteFile(context.Background(), remotePath, []byte(content)); shellErr != nil {
			return mustJSON(remoteFSResponse{OK: false, Error: toTransferErr(shellErr)})
		}
		return mustJSON(remoteFSResponse{OK: true})
	}
	return mustJSON(remoteFSResponse{OK: true})
}

func (a *App) getPreferredTransferSSHClient(sessionID string) (*ssh.Client, func(), string, error) {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return nil, nil, "", err
	}
	return info.client, info.closeFn, info.identity, nil
}

// transferClientInfo holds the SSH client and metadata for file transfer operations.
type transferClientInfo struct {
	client     *ssh.Client
	closeFn    func()
	identity   string // "login" | "root" | "root-relay"
	viaBastion bool   // true when connection goes through a bastion host
}

func (a *App) getTransferClientWithRelay(sessionID string) (transferClientInfo, error) {
	sess, ok := a.sessionMgr.Get(sessionID)
	if !ok || sess.Conn == nil {
		return transferClientInfo{}, &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "会话不存在"}
	}

	// 文件传输(SFTP/SCP)依赖 *ssh.Client,仅 SSH 连接支持。
	// telnet 等协议断言失败,返回"不支持"错误,前端据此禁用文件传输入口。
	sshConn, ok := sess.Conn.(*sshclient.Client)
	if !ok || sshConn.SSHClient() == nil {
		return transferClientInfo{}, &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotSupported, Message: "当前协议不支持文件传输"}
	}

	base := sshConn.SSHClient()
	baseClose := func() {}
	identity := "login"

	cfg, ok := a.getConfig(sessionID)
	if !ok {
		slog.Debug("ft session has no config, using login identity", "session", sessionID[:8])
		return transferClientInfo{client: base, closeFn: baseClose, identity: identity}, nil
	}

	if cfg.RootPassword == "" {
		slog.Debug("ft session has no root password, using login identity", "session", sessionID[:8], "user", cfg.User)
		return transferClientInfo{client: base, closeFn: baseClose, identity: identity}, nil
	}
	if strings.EqualFold(cfg.User, "root") {
		slog.Debug("ft session already logged in as root", "session", sessionID[:8])
		return transferClientInfo{client: base, closeFn: baseClose, identity: "root"}, nil
	}

	// Through bastion: root direct SSH is typically blocked (bastion restricts root login).
	// Skip the failed attempt and go directly to root-relay mode.
	if cfg.Bastion != nil {
		slog.Debug("ft session via bastion, skipping root direct, using root-relay", "session", sessionID[:8])
		return transferClientInfo{
			client:     base,
			closeFn:    baseClose,
			identity:   "root-relay",
			viaBastion: true,
		}, nil
	}

	// Try root SSH direct connection
	slog.Debug("ft session trying root direct connection", "session", sessionID[:8], "host", cfg.Host)
	rootCfg := &sshclient.ConnectConfig{
		Host:     cfg.Host,
		Port:     cfg.Port,
		User:     "root",
		Password: cfg.RootPassword,
	}
	if cfg.Bastion != nil {
		rootCfg.Bastion = &sshclient.ConnectConfig{
			Host:     cfg.Bastion.Host,
			Port:     cfg.Bastion.Port,
			User:     cfg.Bastion.User,
			Password: cfg.Bastion.Password,
		}
	}

	rootClient, err := sshclient.NewClient(rootCfg)
	if err == nil && rootClient != nil && rootClient.SSHClient() != nil {
		slog.Debug("ft session root direct connection succeeded", "session", sessionID[:8])
		return transferClientInfo{
			client:   rootClient.SSHClient(),
			closeFn:  func() { _ = rootClient.Close() },
			identity: "root",
		}, nil
	}

	// Root SSH failed but we have root password → use relay mode
	slog.Debug("ft session root direct failed, falling back to root-relay", "session", sessionID[:8], "error", err)
	return transferClientInfo{
		client:     base,
		closeFn:    baseClose,
		identity:   "root-relay",
		viaBastion: cfg.Bastion != nil,
	}, nil
}

func (a *App) FTList(sessionID, remotePath string) string {
	return a.ftListContext(context.Background(), sessionID, remotePath)
}
func (a *App) ftListContext(ctx context.Context, sessionID, remotePath string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(ftResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	slog.Debug("ftList session listing directory", "session", sessionID[:8], "path", remotePath, "identity", info.identity)

	var entries []filetransfer.Entry
	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			slog.Debug("ftList session root-relay transport not ready", "session", sessionID[:8])
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		entries, err = relay.List(ctx, remotePath)
	} else {
		tr := filetransfer.NewSFTPTransport(info.client)
		entries, err = tr.List(ctx, remotePath)
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回
		// （路径级失败回退会把上传前的同名检查等高频路径拖进 shell 往返）。
		if err != nil && a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			slog.Debug("ftList session SFTP list failed, falling back to shell", "session", sessionID[:8], "error", err)
			shell := a.getShellTransport(sessionID, info.client)
			entries, err = shell.List(ctx, remotePath)
		}
	}
	if err != nil {
		slog.Error("ftList session list directory failed", "session", sessionID[:8], "error", err)
		te := toTransferErr(err)
		return mustJSON(ftResponse{OK: false, Error: te})
	}
	slog.Debug("ftList session list directory succeeded", "session", sessionID[:8], "entries", len(entries))
	return mustJSON(ftResponse{OK: true, Entries: entries})
}

func (a *App) FTStat(sessionID, remotePath string) string {
	return a.ftStatContext(context.Background(), sessionID, remotePath)
}
func (a *App) ftStatContext(ctx context.Context, sessionID, remotePath string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		return mustJSON(ftResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	var entry filetransfer.Entry
	if info.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return mustJSON(remoteFSResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "root-relay 传输未就绪"}})
		}
		entry, err = relay.Stat(ctx, remotePath)
	} else {
		tr := filetransfer.NewSFTPTransport(info.client)
		entry, err = tr.Stat(ctx, remotePath)
		// SFTP 失败：仅 root 或确认无 SFTP 子系统时回退 shell，否则原样返回。
		if err != nil && a.shouldFallBackToShell(sessionID, info.client, info.identity) {
			shell := a.getShellTransport(sessionID, info.client)
			entry, err = shell.Stat(ctx, remotePath)
		}
	}
	if err != nil {
		te := toTransferErr(err)
		return mustJSON(ftResponse{OK: false, Error: te})
	}
	return mustJSON(ftResponse{OK: true, Entry: &entry})
}

func (a *App) FTUpload(sessionID, localPath, remotePath string) string {
	return a.startFileTransferTask(sessionID, "upload", localPath, remotePath)
}

func (a *App) FTDownload(sessionID, remotePath, localPath string) string {
	return a.startFileTransferTask(sessionID, "download", localPath, remotePath)
}

// FTUploadDir 目录上传（合并语义）：localPath 必须是本地目录。
func (a *App) FTUploadDir(sessionID, localPath, remotePath string) string {
	return a.startFileTransferTask(sessionID, "uploadDir", localPath, remotePath)
}

// FTDownloadDir 目录下载（合并语义）：remotePath 必须是远端目录。
//
// 注意实参次序：startFileTransferTask 的后两个形参是 (localPath, remotePath)，
// 与 FTDownload 入参 (remotePath, localPath) 相反，这里必须显式换位。
func (a *App) FTDownloadDir(sessionID, remotePath, localPath string) string {
	return a.startFileTransferTask(sessionID, "downloadDir", localPath, remotePath)
}

func (a *App) FTCancel(taskID string) string {
	a.ftMu.Lock()
	cancel, ok := a.ftCancels[taskID]
	a.ftMu.Unlock()
	if !ok {
		return mustJSON(ftResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeNotFound, Message: "任务不存在"}})
	}
	cancel()
	return mustJSON(ftResponse{OK: true, Message: "已取消"})
}

func (a *App) FTCheck(sessionID string) string {
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		slog.Error("ftCheck session failed to get transfer client", "session", sessionID[:8], "error", err)
		return mustJSON(ftResponse{OK: false, Error: toTransferErr(err)})
	}
	defer info.closeFn()

	slog.Debug("ftCheck session identity", "session", sessionID[:8], "identity", info.identity)

	// Root relay mode: SFTP works for relay dir operations, so always available
	if info.identity == "root-relay" {
		// Through bastion: SFTP (not enabled on target) and SCP (hangs via bastion) are both unusable.
		// Skip them and go directly to base64 transfer via su session.
		if info.viaBastion {
			slog.Debug("ftCheck session detected bastion, skipping SFTP/SCP, using base64 direct", "session", sessionID[:8])
			return mustJSON(ftResponse{OK: true, Message: "su-relay(root-relay)"})
		}
		sftpTr := filetransfer.NewSFTPTransport(info.client)
		_, _, sftpErr := sftpTr.Check(context.Background())
		if sftpErr == nil {
			slog.Debug("ftCheck session resolved to sftp(root-relay)", "session", sessionID[:8])
			return mustJSON(ftResponse{OK: true, Message: "sftp(root-relay)"})
		}
		// SFTP not available, check SCP as fallback
		slog.Debug("ftCheck sftp unavailable, trying scp fallback", "session", sessionID[:8], "error", sftpErr)
		scpTr := filetransfer.NewSCPTransport(info.client)
		scpOk, _, scpErr := scpTr.Check(context.Background())
		if scpErr == nil && scpOk {
			slog.Debug("ftCheck resolved to scp(root-relay)", "session", sessionID[:8])
			return mustJSON(ftResponse{OK: true, Message: "scp(root-relay)"})
		}
		// Even SFTP and SCP not available, but relay can still work via su
		slog.Debug("ftCheck sftp/scp unavailable, using su-relay mode", "session", sessionID[:8])
		return mustJSON(ftResponse{OK: true, Message: "su-relay(root-relay)"})
	}

	c := info.client
	sftpTr := filetransfer.NewSFTPTransport(c)
	_, _, sftpErr := sftpTr.Check(context.Background())
	if sftpErr == nil {
		if info.identity == "root" {
			slog.Debug("ftCheck resolved to sftp(root)", "session", sessionID[:8])
			return mustJSON(ftResponse{OK: true, Message: "sftp(root)"})
		}
		slog.Debug("ftCheck resolved to sftp(login)", "session", sessionID[:8])
		return mustJSON(ftResponse{OK: true, Message: "sftp(login)"})
	}

	te := toTransferErr(sftpErr)
	slog.Debug("ftCheck sftp check failed", "session", sessionID[:8], "code", te.Code, "error", sftpErr)
	if te != nil && (te.Code == filetransfer.ErrorCodeSFTPNotSupported || te.Code == filetransfer.ErrorCodeUnknown || te.Code == filetransfer.ErrorCodeNetwork) {
		// Root identity can manage files via shell commands even without SFTP
		if info.identity == "root" {
			slog.Debug("ftCheck root identity, sftp unavailable but shell available", "session", sessionID[:8])
			return mustJSON(ftResponse{OK: true, Message: "sftp(root)"})
		}
		scpTr := filetransfer.NewSCPTransport(c)
		ok, _, err := scpTr.Check(context.Background())
		if err != nil {
			return mustJSON(ftResponse{OK: false, Error: toTransferErr(err)})
		}
		if ok {
			if info.identity == "root" {
				return mustJSON(ftResponse{OK: true, Message: "scp(root)"})
			}
			return mustJSON(ftResponse{OK: true, Message: "scp(login)"})
		}
		if te.Code == filetransfer.ErrorCodeSFTPNotSupported {
			return mustJSON(ftResponse{OK: false, Error: &filetransfer.TransferError{Code: filetransfer.ErrorCodeSFTPNotSupported, Message: "对端未开启 SFTP，且未安装 scp"}})
		}
	}
	return mustJSON(ftResponse{OK: false, Error: te})
}

// maxConcurrentTransfersPerSession 限制同一会话并发的传输任务数。
// SSH 服务端默认 MaxSessions=10（单连接并发会话数）、MaxStartups=10:30:100
// （并发建连随机丢弃），批量传输全并发打开 SFTP 通道会被服务端拒绝，导致部分失败。
// 终端 shell 自身占用 1 个会话，取 4 留有余量。
const maxConcurrentTransfersPerSession = 4

// ftLimiter 限制单会话并发传输数。refs 记录关联任务数（含排队中的），
// 归零后由最后一个退出的任务从 ftLimiters 删除条目，避免 map 泄漏。
type ftLimiter struct {
	sem  chan struct{}
	refs int
}

func (a *App) acquireFTLimiter(sessionID string) *ftLimiter {
	a.ftMu.Lock()
	defer a.ftMu.Unlock()
	lim := a.ftLimiters[sessionID]
	if lim == nil {
		lim = &ftLimiter{sem: make(chan struct{}, maxConcurrentTransfersPerSession)}
		a.ftLimiters[sessionID] = lim
	}
	lim.refs++
	return lim
}

func (a *App) releaseFTLimiter(sessionID string, lim *ftLimiter, acquired bool) {
	if acquired {
		<-lim.sem
	}
	a.ftMu.Lock()
	lim.refs--
	if lim.refs <= 0 {
		delete(a.ftLimiters, sessionID)
	}
	a.ftMu.Unlock()
}

// friendlyTransportLabel 把内部传输方式代码翻译成用户可读标签，
// 用于传输完成消息（队列里直接展示）。内部代码仅保留给日志。
func friendlyTransportLabel(code string) string {
	switch code {
	case "sftp", "sftp(login)", "sftp(key)":
		if code == "sftp(key)" {
			return "SFTP · 密钥登录"
		}
		return "SFTP · 密码登录"
	case "sftp(root)":
		return "SFTP · Root 直连"
	case "sftp(root-relay)":
		return "SFTP · Root 中转"
	case "scp(login)", "scp(fallback)":
		return "SCP · 兼容模式"
	case "scp(root)":
		return "SCP · Root 直连"
	default:
		return code
	}
}

func (a *App) startFileTransferTask(sessionID, op, localPath, remotePath string) string {
	return a.startFileTransferTaskContext(context.Background(), sessionID, op, localPath, remotePath, "", nil, nil)
}
func (a *App) startFileTransferTaskContext(parent context.Context, sessionID, op, localPath, remotePath, requestedTaskID string, check func() error, observer func(string, map[string]any)) string {
	if parent.Err() != nil {
		return mustJSON(ftResponse{OK: false, Error: toTransferErr(parent.Err())})
	}
	emit := func(event string, data map[string]any) {
		if observer != nil {
			observer(event, data)
		}
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, event, data)
		}
	}

	prefix := "gui_download"
	if op == "upload" || op == "uploadDir" {
		prefix = "gui_upload"
	}
	done := a.beginUsage(prefix)
	slog.Info("ft transfer started", "op", op, "session", sessionID[:8], "local", localPath, "remote", remotePath)
	info, err := a.getTransferClientWithRelay(sessionID)
	if err != nil {
		slog.Error("ft failed to get transfer client", "error", err)
		done("failure")
		return mustJSON(ftResponse{OK: false, Error: toTransferErr(err)})
	}
	// 预检仅用于快速报错；root 直连分支会新建 SSH 连接，须立即关闭，
	// 实际传输用的连接由 goroutine 内重新解析获取。
	info.closeFn()

	taskID := requestedTaskID
	if taskID == "" {
		taskID = uuid.NewString()
	}
	ctx, cancel := context.WithCancel(parent)

	a.ftMu.Lock()
	a.ftCancels[taskID] = cancel
	a.ftMu.Unlock()

	go func() {
		defer cancel()
		outcome := "failure"
		defer func() {
			if errors.Is(ctx.Err(), context.Canceled) {
				done("cancelled")
			} else {
				done(outcome)
			}
		}()
		defer func() {
			a.ftMu.Lock()
			delete(a.ftCancels, taskID)
			a.ftMu.Unlock()
		}()

		// Re-resolve client inside goroutine (session may have changed)
		taskInfo, err := a.getTransferClientWithRelay(sessionID)
		if err != nil {
			slog.Error("ft task failed to re-resolve transfer client", "task", taskID[:8], "error", err)
			if a.ctx != nil || observer != nil {
				te := toTransferErr(err)
				emit("file-transfer-done", map[string]any{
					"taskId":    taskID,
					"sessionId": sessionID,
					"ok":        false,
					"code":      te.Code,
					"message":   te.Message,
					"cancelled": errors.Is(ctx.Err(), context.Canceled),
				})
			}
			return
		}
		defer taskInfo.closeFn()
		if check != nil {
			if err := check(); err != nil {
				emit("file-transfer-done", map[string]any{"taskId": taskID, "sessionId": sessionID, "ok": false, "message": err.Error()})
				return
			}
		}

		progressFn := func(p filetransfer.Progress) {
			if a.ctx == nil && observer == nil {
				return
			}
			payload := map[string]any{
				"taskId":    taskID,
				"sessionId": sessionID,
			}
			if p.Step != "" {
				// Step-only notification: don't overwrite byte progress
				payload["step"] = p.Step
			} else {
				// 字节进度显式清空 step（如排队提示），否则前端会保留旧文案
				payload["step"] = ""
				payload["bytesDone"] = p.BytesDone
				payload["bytesTotal"] = p.BytesTotal
				payload["speedBps"] = p.SpeedBps
			}
			emit("file-transfer-progress", payload)
		}

		// 并发限流：同一会话最多 maxConcurrentTransfersPerSession 个传输同时执行，
		// 超出的任务排队等待，避免触发服务端 MaxSessions/MaxStartups 限制导致批量传输部分失败。
		lim := a.acquireFTLimiter(sessionID)
		acquired := false
		select {
		case lim.sem <- struct{}{}:
			acquired = true
		default:
			progressFn(filetransfer.Progress{Step: "排队等待其他传输完成..."})
			select {
			case lim.sem <- struct{}{}:
				acquired = true
			case <-ctx.Done():
			}
		}
		if !acquired {
			a.releaseFTLimiter(sessionID, lim, false)
			slog.Info("ft task cancelled while queued", "task", taskID[:8])
			if a.ctx != nil || observer != nil {
				emit("file-transfer-done", map[string]any{
					"taskId":    taskID,
					"sessionId": sessionID,
					"ok":        false,
					"code":      filetransfer.ErrorCodeUnknown,
					"message":   "已取消（排队中）",
					"cancelled": true,
				})
			}
			return
		}
		defer a.releaseFTLimiter(sessionID, lim, true)

		// 目录级传输（FTUploadDir/FTDownloadDir）：走编排层，单任务单进度。
		if op == "uploadDir" || op == "downloadDir" {
			ok, msg, bytes := a.runTreeTransferTask(ctx, sessionID, op, localPath, remotePath, taskInfo, progressFn)
			if ok {
				outcome = "success"
			}
			if a.ctx == nil && observer == nil {
				return
			}
			if ok {
				a.recordCompanion(companion.EventTransferCompleted, "ft:"+taskID)
			}
			emit("file-transfer-done", map[string]any{
				"taskId":    taskID,
				"sessionId": sessionID,
				"ok":        ok,
				"bytes":     bytes,
				"message":   msg,
				"cancelled": errors.Is(ctx.Err(), context.Canceled),
			})
			return
		}

		var (
			res   filetransfer.TransferResult
			opErr error
		)

		// Root relay mode: use RootRelayTransport for actual transfer
		if taskInfo.identity == "root-relay" {
			slog.Debug("ft task using root-relay mode", "task", taskID[:8], "op", op)
			relay := a.getRelayTransport(sessionID)
			if relay == nil {
				slog.Warn("ft task root-relay transport not ready", "task", taskID[:8])
				if a.ctx != nil || observer != nil {
					emit("file-transfer-done", map[string]any{
						"taskId":    taskID,
						"sessionId": sessionID,
						"ok":        false,
						"code":      filetransfer.ErrorCodeNotFound,
						"message":   "root-relay 传输未就绪",
						"cancelled": errors.Is(ctx.Err(), context.Canceled),
					})
				}
				return
			}
			if op == "upload" {
				res, opErr = relay.Upload(ctx, localPath, remotePath, progressFn)
			} else {
				res, opErr = relay.Download(ctx, remotePath, localPath, progressFn)
			}

			// 中转模式的实际传输方式由 relay 自报（Base64 直传 / Root 中转），
			// 跳板机与非跳板机路径不同，不再用一个笼统标签覆盖。
			usedTransport := res.Transport
			if usedTransport == "" {
				usedTransport = "Root 中转"
			}
			if opErr == nil {
				outcome = "success"
			}
			if a.ctx == nil && observer == nil {
				return
			}
			if opErr != nil {
				slog.Error("ft task root-relay transfer failed", "task", taskID[:8], "error", opErr)
				te := toTransferErr(opErr)
				emit("file-transfer-done", map[string]any{
					"taskId":    taskID,
					"sessionId": sessionID,
					"ok":        false,
					"code":      te.Code,
					"message":   te.Message,
					"cancelled": errors.Is(ctx.Err(), context.Canceled),
				})
				return
			}
			a.recordCompanion(companion.EventTransferCompleted, "ft:"+taskID)
			emit("file-transfer-done", map[string]any{
				"taskId":    taskID,
				"sessionId": sessionID,
				"ok":        true,
				"bytes":     res.Bytes,
				"message":   "完成（" + usedTransport + "）",
			})
			return
		}

		// Normal SFTP/SCP path
		c := taskInfo.client
		identity := taskInfo.identity

		slog.Debug("ft task using normal mode", "task", taskID[:8], "identity", identity, "op", op)
		sftpTr := filetransfer.NewSFTPTransport(c)
		if op == "upload" {
			res, opErr = sftpTr.Upload(ctx, localPath, remotePath, progressFn)
		} else {
			res, opErr = sftpTr.Download(ctx, remotePath, localPath, progressFn)
		}

		usedTransport := "sftp"
		if identity == "root" {
			usedTransport = "sftp(root)"
		} else {
			usedTransport = "sftp(login)"
		}

		if opErr != nil && ctx.Err() == nil {
			te := toTransferErr(opErr)
			slog.Debug("ft task sftp failed, trying scp fallback", "task", taskID[:8], "code", te.Code)
			if te != nil && (te.Code == filetransfer.ErrorCodeSFTPNotSupported || (observer == nil && (te.Code == filetransfer.ErrorCodeUnknown || te.Code == filetransfer.ErrorCodeNetwork))) {
				scpTr := filetransfer.NewSCPTransport(c)
				ok, _, checkErr := scpTr.Check(ctx)
				if checkErr == nil && ok {
					if op == "upload" {
						res, opErr = scpTr.Upload(ctx, localPath, remotePath, progressFn)
					} else {
						res, opErr = scpTr.Download(ctx, remotePath, localPath, progressFn)
					}
					if identity == "root" {
						usedTransport = "scp(root)"
					} else {
						usedTransport = "scp(login)"
					}
				} else if checkErr == nil && !ok && te.Code == filetransfer.ErrorCodeSFTPNotSupported {
					opErr = &filetransfer.TransferError{Code: filetransfer.ErrorCodeSFTPNotSupported, Message: "对端未开启 SFTP，且未安装 scp"}
				} else if checkErr != nil {
					opErr = checkErr
				}
			}
		}

		if opErr == nil {
			outcome = "success"
		}
		if a.ctx == nil && observer == nil {
			return
		}
		if opErr != nil {
			slog.Error("ft task transfer failed", "task", taskID[:8], "transport", usedTransport, "error", opErr)
			te := toTransferErr(opErr)
			emit("file-transfer-done", map[string]any{
				"taskId":    taskID,
				"sessionId": sessionID,
				"ok":        false,
				"code":      te.Code,
				"message":   te.Message,
				"cancelled": errors.Is(ctx.Err(), context.Canceled),
			})
			return
		}
		a.recordCompanion(companion.EventTransferCompleted, "ft:"+taskID)
		emit("file-transfer-done", map[string]any{
			"taskId":    taskID,
			"sessionId": sessionID,
			"ok":        true,
			"bytes":     res.Bytes,
			"message":   "完成（" + friendlyTransportLabel(usedTransport) + "）",
		})
		slog.Info("ft task transfer completed", "task", taskID[:8], "transport", usedTransport, "bytes", res.Bytes)
	}()

	return mustJSON(ftResponse{OK: true, TaskID: taskID})
}

// runTreeTransferTask 执行目录级传输（FTUploadDir/FTDownloadDir 的任务体），
// 返回 (是否全部成功, 用户可读完成消息, 传输字节)。
//
// 失败语义：
//   - 整体失败（预检、SFTP 不可用、中转失败、取消）→ ok=false，message 为错误文案；
//   - 部分文件失败（Base64 逐文件模式）→ ok=false，message 附失败清单；
//     已成功的文件保留在目标侧（与单文件批量传输的行为一致）。
//   - SCP 降级模式没有 Mkdir/List 能力，目录传输明确不支持。
func (a *App) runTreeTransferTask(ctx context.Context, sessionID, op, localPath, remotePath string, taskInfo transferClientInfo, progressFn func(filetransfer.Progress)) (bool, string, int64) {
	var (
		res           filetransfer.TreeResult
		err           error
		usedTransport string
	)
	if taskInfo.identity == "root-relay" {
		relay := a.getRelayTransport(sessionID)
		if relay == nil {
			return false, "root-relay 传输未就绪", 0
		}
		if op == "uploadDir" {
			res, err = relay.UploadTree(ctx, localPath, remotePath, progressFn)
		} else {
			res, err = relay.DownloadTree(ctx, remotePath, localPath, progressFn)
		}
		usedTransport = res.Transport
		if usedTransport == "" {
			usedTransport = "Root 中转"
		}
	} else {
		sftpTr := filetransfer.NewSFTPTransport(taskInfo.client)
		usedTransport = "sftp(login)"
		if taskInfo.identity == "root" {
			usedTransport = "sftp(root)"
		}
		if op == "uploadDir" {
			res, err = filetransfer.UploadTree(ctx, localPath, remotePath, progressFn, filetransfer.UploadTreeOps{
				Mkdir:      sftpTr.Mkdir,
				UploadFile: sftpTr.Upload,
			})
		} else {
			res, err = filetransfer.DownloadTree(ctx, remotePath, localPath, progressFn, filetransfer.DownloadTreeOps{
				List:         sftpTr.List,
				DownloadFile: sftpTr.Download,
			})
		}
	}

	if err != nil {
		te := toTransferErr(err)
		msg := te.Message
		if te.Code == filetransfer.ErrorCodeSFTPNotSupported {
			msg = "当前连接为 SCP 降级模式，不支持文件夹传输，请使用单文件传输"
		}
		if len(res.Failures) > 0 {
			msg += "\n失败清单：\n" + treeFailuresText(res.Failures)
		}
		return false, msg, res.Bytes
	}
	if len(res.Failures) > 0 {
		return false, fmt.Sprintf("部分完成（%s）：成功 %d 个文件 / %d 个目录，失败 %d 个：\n%s",
			friendlyTransportLabel(usedTransport), res.Files, res.Dirs, len(res.Failures), treeFailuresText(res.Failures)), res.Bytes
	}
	return true, fmt.Sprintf("完成（%s：%d 个文件 / %d 个目录，%s）",
		friendlyTransportLabel(usedTransport), res.Files, res.Dirs, filetransfer.HumanBytes(res.Bytes)), res.Bytes
}

// treeFailuresText 目录传输失败清单的可读形式（最多列 10 项，其余汇总）。
func treeFailuresText(failures []filetransfer.TreeFileFailure) string {
	const maxShown = 10
	lines := make([]string, 0, len(failures))
	for i, f := range failures {
		if i == maxShown {
			lines = append(lines, fmt.Sprintf("…等共 %d 项失败", len(failures)))
			break
		}
		lines = append(lines, fmt.Sprintf("%s：%s", f.Path, f.Err))
	}
	return strings.Join(lines, "\n")
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"ok":false,"error":{"code":"UNKNOWN","message":"marshal failed"}}`
	}
	return string(b)
}

func toTransferErr(err error) *filetransfer.TransferError {
	if err == nil {
		return nil
	}
	if te, ok := err.(*filetransfer.TransferError); ok {
		return te
	}
	return &filetransfer.TransferError{Code: filetransfer.ErrorCodeUnknown, Message: err.Error()}
}

func (a *App) GetHighlightRules() []config.HighlightRule {
	return a.configMgr.Config.HighlightRules
}

func (a *App) SaveHighlightRules(rules []config.HighlightRule) string {
	if err := a.configMgr.SetHighlightRules(rules); err != nil {
		return err.Error()
	}
	return ""
}

// LoadQuickCommands returns the list of quick commands from config
func (a *App) LoadQuickCommands() []config.QuickCommand {
	return a.configMgr.QuickCommandsSnapshot()
}

// 以下三个意图化接口取代旧的 SaveQuickCommands 全量覆盖保存：
// 多窗口（多进程）各自持有内存快照，全量写回会用旧快照互相覆盖；
// 单条操作 + 文件变化热加载保证各窗口近实时一致。

func (a *App) AddQuickCommand(cmd config.QuickCommand) string {
	if cmd.ID == "" {
		cmd.ID = uuid.NewString()
	}
	write := func() error { return a.configMgr.AddQuickCommand(cmd) }
	var err error
	if a.achievements != nil {
		err = a.achievements.TrackNew(social.MedalQuickCommandCreated, cmd.ID, strings.TrimSpace(cmd.Content) != "", write)
	} else {
		err = write()
	}
	if err := err; err != nil {
		return err.Error()
	}
	a.emitQuickCommandsUpdated()
	return ""
}

func (a *App) UpdateQuickCommand(id string, cmd config.QuickCommand) string {
	write := func() error {
		if !a.configMgr.UpdateQuickCommand(id, cmd) {
			return fmt.Errorf("命令已变化或保存失败，请重新加载")
		}
		return nil
	}
	var err error
	if a.achievements != nil {
		err = a.achievements.TrackExisting(social.MedalQuickCommandCreated, id, strings.TrimSpace(cmd.Content) != "", write)
	} else {
		err = write()
	}
	if err != nil {
		return err.Error()
	}
	a.emitQuickCommandsUpdated()
	return ""
}

func (a *App) DeleteQuickCommand(id string) string {
	write := func() error {
		if !a.configMgr.DeleteQuickCommand(id) {
			return fmt.Errorf("命令已变化或保存失败，请重新加载")
		}
		return nil
	}
	var err error
	if a.achievements != nil {
		err = a.achievements.TrackExisting(social.MedalQuickCommandCreated, id, false, write)
	} else {
		err = write()
	}
	if err != nil {
		return err.Error()
	}
	a.emitQuickCommandsUpdated()
	return ""
}

// ReorderQuickCommands 拖拽排序：按给定 id 顺序重排（其余命令位置不变）
func (a *App) ReorderQuickCommands(ids []string) string {
	if len(ids) >= 2 && !a.configMgr.ReorderQuickCommands(ids) {
		return "排序已变化或保存失败，请重新加载"
	}
	a.emitQuickCommandsUpdated()
	return ""
}

// emitQuickCommandsUpdated 把最新命令列表推送给本进程前端（自己的写操作即时生效）
func (a *App) emitQuickCommandsUpdated() {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, "quick-commands-updated", a.configMgr.QuickCommandsSnapshot())
}

// startQuickCommandsWatcher 轮询 quick_commands.json 变化（其他进程写入），
// 变化时重载并推送前端，实现多窗口热加载。
func (a *App) startQuickCommandsWatcher() {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				changed, cmds := a.configMgr.CheckQuickCommandsChanged()
				if !changed {
					continue
				}
				slog.Debug("quick commands file changed externally, reloaded", "count", len(cmds))
				a.emitQuickCommandsUpdated()
			}
		}
	}()
}

// GetQuickCommandGroups returns a list of all unique groups from quick commands
func (a *App) GetQuickCommandGroups() []string {
	commands := a.configMgr.Config.QuickCommands
	groupMap := make(map[string]bool)

	for _, cmd := range commands {
		if cmd.Group == "" {
			groupMap["default"] = true
		} else {
			groupMap[cmd.Group] = true
		}
	}

	groups := make([]string, 0, len(groupMap))
	for group := range groupMap {
		groups = append(groups, group)
	}

	sort.Strings(groups)
	return groups
}

// PolishRootCause polishes the root cause description
func (a *App) PolishRootCause(input string) string {
	polished, err := a.aiService.PolishContent(input)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return polished
}

func (a *App) GenerateLinuxCommand(request string) (response string) {
	done := a.beginUsage("gui_generate")
	defer func() {
		if strings.HasPrefix(response, "Error:") {
			if a.ctx != nil && errors.Is(a.ctx.Err(), context.Canceled) {
				done("cancelled")
			} else {
				done("failure")
			}
		} else {
			done("success")
		}
	}()
	result, err := a.aiService.GenerateLinuxCommand(request)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return string(b)
}

// GetSessionTimeline returns the current session data including timeline and problem
func (a *App) GetSessionTimeline() *recorder.RecordingSession {
	session := a.coreRecorder.GetCurrentSession()
	if session == nil {
		return nil
	}
	return session
}

// UpdateSessionTimeline updates the current session timeline
func (a *App) UpdateSessionTimeline(events []recorder.TimelineEvent) string {
	err := a.coreRecorder.UpdateTimeline(events)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return ""
}

// GenerateConclusionWithContext generates the conclusion using the provided context (e.g. edited markdown)
func (a *App) GenerateConclusionWithContext(contextStr string, rootCause string) string {
	// Generate Conclusion using AI with provided context
	conclusion, err := a.aiService.GenerateConclusion(contextStr, rootCause)
	if err != nil {
		slog.Error("failed to generate conclusion", "error", err)
		return fmt.Sprintf("Error generating conclusion: %v", err)
	}
	return conclusion
}

// StreamConclusion 流式生成结论，通过 Wails 事件逐步推送给前端
func (a *App) StreamConclusion(contextStr string, rootCause string) string {
	ctx := context.Background()

	onToken := func(token string) {
		runtime.EventsEmit(a.ctx, "conclusion:token", map[string]string{
			"token": token,
		})
	}

	conclusion, err := a.aiService.GenerateConclusionStream(ctx, contextStr, rootCause, onToken)
	if err != nil {
		slog.Error("failed to stream conclusion", "error", err)
		runtime.EventsEmit(a.ctx, "conclusion:error", map[string]string{
			"error": err.Error(),
		})
		return fmt.Sprintf("Error generating conclusion: %v", err)
	}

	// Signal completion
	runtime.EventsEmit(a.ctx, "conclusion:done", map[string]string{
		"conclusion": conclusion,
	})

	return conclusion
}

// SummarizeUpdateNotes 用快速模型流式总结累积更新说明（禁用思考），
// 通过 update-summary:token / :done / :error 事件推送。
// notes 为 CheckUpdate 返回的累积变更日志（多版本合并 Markdown）。
func (a *App) SummarizeUpdateNotes(notes string) string {
	go func() {
		onToken := func(token string) {
			runtime.EventsEmit(a.ctx, "update-summary:token", map[string]string{
				"token": token,
			})
		}

		full, err := a.aiService.SummarizeUpdateNotesStream(context.Background(), notes, onToken)
		if err != nil {
			slog.Error("failed to summarize update notes", "error", err)
			runtime.EventsEmit(a.ctx, "update-summary:error", map[string]string{
				"error": err.Error(),
			})
			return
		}
		runtime.EventsEmit(a.ctx, "update-summary:done", map[string]string{
			"summary": full,
		})
	}()
	return ""
}

// --- 已保存连接树管理 ---
//
// 本层只是门面：不做任何领域判断，全部转发给 pkg/connectionstore。
// 方法一律用 (T, error) 返回，前端适配器据 Promise reject 处理错误，
// 不再依赖"返回串里是否含某段文案"这种脆弱协议。

// toRemoteConfig 把 Wails 边界的驼峰 ConnectConfig 转为持久化用的
// remote.ConnectConfig（下划线 JSON tag），Bastion 递归转换。
//
// 必须逐字段显式转换：Wails 按 JSON tag 反序列化入参，若直接把
// remote.ConnectConfig 当作 Wails 入参类型，前端的 rootPassword 会因 tag
// 不匹配（root_password）被静默丢弃，整体替换保存时清空已存的 root 密码。
func toRemoteConfig(in ConnectConfig) remote.ConnectConfig {
	out := remote.ConnectConfig{
		Name:         in.Name,
		Protocol:     in.Protocol,
		Host:         in.Host,
		Port:         in.Port,
		User:         in.User,
		Password:     in.Password,
		RootPassword: in.RootPassword,
		HostKey:      in.HostKey,
		Group:        in.Group,
	}
	if in.Bastion != nil {
		bastion := toRemoteConfig(*in.Bastion)
		out.Bastion = &bastion
	}
	return out
}

// toAppConfig 是 toRemoteConfig 的逆向：把持久化的 remote.ConnectConfig 转回
// Wails 边界的驼峰形态。会话树的出参（GetConnectionTree 等）若直接返回
// remote.ConnectConfig，多词字段（root_password / host_key）会按下划线 tag
// 序列化，前端按驼峰读取永远拿不到——编辑框显示空、树连接丢凭据，随后整节点
// 保存还会把磁盘上已存的值抹掉。
func toAppConfig(in remote.ConnectConfig) ConnectConfig {
	out := ConnectConfig{
		Name:         in.Name,
		Protocol:     in.Protocol,
		Host:         in.Host,
		Port:         in.Port,
		User:         in.User,
		Password:     in.Password,
		RootPassword: in.RootPassword,
		HostKey:      in.HostKey,
		Bastion:      nil,
		Group:        in.Group,
	}
	if in.Bastion != nil {
		bastion := toAppConfig(*in.Bastion)
		out.Bastion = &bastion
	}
	return out
}

// SessionTreeNode 是 Wails 边界的会话树节点，结构与 connectionstore.Node 一致，
// 唯一差异是 Config 用驼峰的 ConnectConfig（见 toAppConfig）。
type SessionTreeNode struct {
	ID       string               `json:"id"`
	Name     string               `json:"name"`
	Type     connectionstore.Kind `json:"type"`
	Children []*SessionTreeNode   `json:"children,omitempty"`
	Config   *ConnectConfig       `json:"config,omitempty"`
}

// toAppTree 把持久化树快照转为 Wails 出参形态，递归到任意层级文件夹。
func toAppTree(nodes []*connectionstore.Node) []*SessionTreeNode {
	out := make([]*SessionTreeNode, 0, len(nodes))
	for _, n := range nodes {
		node := &SessionTreeNode{ID: n.ID, Name: n.Name, Type: n.Type}
		if n.Config != nil {
			cfg := toAppConfig(*n.Config)
			node.Config = &cfg
		}
		if len(n.Children) > 0 {
			node.Children = toAppTree(n.Children)
		}
		out = append(out, node)
	}
	return out
}

// GetConnectionTree 返回已保存连接树的深拷贝快照（含任意层级的文件夹）。
// 出参的 Config 是驼峰形态（见 toAppConfig），保证 rootPassword/hostKey 等
// 多词字段在前端可读。
func (a *App) GetConnectionTree() ([]*SessionTreeNode, error) {
	return toAppTree(a.savedSessionMgr.Snapshot()), nil
}

// CreateSavedFolder 在 parentID 指定的文件夹下新建文件夹；parentID 为空表示根。
func (a *App) CreateSavedFolder(name, parentID string) (*SessionTreeNode, error) {
	node, err := a.savedSessionMgr.CreateFolder(name, parentID)
	if err != nil {
		return nil, err
	}
	return toAppTree([]*connectionstore.Node{node})[0], nil
}

// CreateSavedConnection 保存一条新连接而不建立实际会话（"新建会话"入口）。
func (a *App) CreateSavedConnection(config ConnectConfig, parentID string) (*SessionTreeNode, error) {
	node, err := a.savedSessionMgr.CreateConnection(toRemoteConfig(config), parentID)
	if err != nil {
		return nil, err
	}
	return toAppTree([]*connectionstore.Node{node})[0], nil
}

// RenameTreeNode 改显示名，文件夹与连接通用。
func (a *App) RenameTreeNode(id, newName string) error {
	return a.savedSessionMgr.RenameNode(id, newName)
}

// UpdateSavedConnection 更新连接配置，节点位置不变（移动请用 MoveTreeNode）。
func (a *App) UpdateSavedConnection(id string, config ConnectConfig) error {
	return a.savedSessionMgr.UpdateConnection(id, toRemoteConfig(config))
}

// MoveTreeNode 把节点移动到 newParentID 下的第 index 位（空 parentID 表示根）。
func (a *App) MoveTreeNode(id, newParentID string, index int) error {
	return a.savedSessionMgr.MoveNode(id, newParentID, index)
}

// ReorderTreeChildren 按 orderedIDs 重排某层子节点。
// 顺序由前端计算（浏览器的 localeCompare 能正确处理中文拼音序），见 ReorderNodes。
func (a *App) ReorderTreeChildren(parentID string, orderedIDs []string) error {
	return a.savedSessionMgr.ReorderNodes(parentID, orderedIDs)
}

// DeleteTreeNode 删除节点；删除文件夹会连带删除其整棵子树。
func (a *App) DeleteTreeNode(id string) error {
	return a.savedSessionMgr.DeleteNode(id)
}

// DuplicateSavedConnection 复制一条已保存连接为新的连接条目（完整配置副本，
// 落在同一文件夹）。副本与源同端点是预期中间态（用户随后编辑副本），不走端点去重。
func (a *App) DuplicateSavedConnection(id string) (*SessionTreeNode, error) {
	node, err := a.savedSessionMgr.DuplicateConnection(id)
	if err != nil {
		return nil, err
	}
	return toAppTree([]*connectionstore.Node{node})[0], nil
}

// DuplicateTerminalSession 以同配置再开一个终端会话（标签页"复制标签"）。
// 入参是运行态会话 ID，与已保存节点无关——复制已保存连接请用 DuplicateSavedConnection。
func (a *App) DuplicateTerminalSession(sessionID string) ConnectResult {
	// 1. 确认运行态会话存在
	_, ok := a.sessionMgr.Get(sessionID)
	if !ok {
		return ConnectResult{Success: false, Message: "Original session not found"}
	}

	// 2. 取回该会话的连接配置
	config, ok := a.getConfig(sessionID)
	if !ok {
		return ConnectResult{Success: false, Message: "Session configuration not found"}
	}

	// 3. 用同一配置重新连接
	return a.Connect(config)
}

// HasActiveWork checks if there are active terminal sessions or ongoing troubleshooting session
func (a *App) HasActiveWork() map[string]interface{} {
	hasTerminals := len(a.sessionMgr.List()) > 0
	hasTroubleshooting := a.coreRecorder.GetCurrentSession() != nil

	return map[string]interface{}{
		"hasActiveTerminals":        hasTerminals,
		"hasTroubleshootingSession": hasTroubleshooting,
		"hasAnyWork":                hasTerminals || hasTroubleshooting,
	}
}

// GetCompletions returns command completion suggestions
func (a *App) GetCompletions(input string, cursor int) string {
	if a.completionService == nil {
		return "[]" // Return empty if service not initialized
	}

	req := completion.CompletionRequest{
		Input:  input,
		Cursor: cursor,
	}

	resp, err := a.completionService.GetCompletions(req)
	if err != nil {
		slog.Error("getCompletions error", "error", err)
		return "[]"
	}

	// Convert to JSON
	data, err := json.Marshal(resp)
	if err != nil {
		slog.Error("getCompletions json error", "error", err)
		return "[]"
	}

	return string(data)
}

// ========== Script Recording & Playback Methods ==========

// SendCommand 实现 script.CommandSender 接口
func (a *App) SendCommand(sessionID string, command string) error {
	sess, ok := a.sessionMgr.Get(sessionID)
	if !ok || sess.Stdin == nil {
		return fmt.Errorf("session not found or not ready: %s", sessionID)
	}

	n, err := sess.Stdin.Write([]byte(command))
	if err == nil && n != len([]byte(command)) {
		return io.ErrShortWrite
	}
	return err
}

// StartScriptRecording 开始脚本录制
func (a *App) StartScriptRecording(name, description, sessionID string) (*script.Script, error) {
	// 检查会话是否存在
	_, ok := a.sessionMgr.Get(sessionID)
	if !ok {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	// 从配置中获取主机信息（优先从 activeConfigs， 如果没有则从 sessionStates 获取）
	config, ok := a.getConfig(sessionID)
	if !ok {
		// 尝试从 sessionStates 获取
		a.sessionStateMu.RLock()
		state, exists := a.sessionStates[sessionID]
		a.sessionStateMu.RUnlock()
		if !exists {
			return nil, fmt.Errorf("session config not found: %s", sessionID)
		}
		config = state.Config
		// 恢复到 activeConfigs 以便后续使用
		a.setConfig(sessionID, config)
	}

	return a.scriptMgr.StartRecording(name, description, sessionID, config.Host, config.User)
}

// StopScriptRecording 停止脚本录制
func (a *App) StopScriptRecording() (*script.Script, error) {
	status := a.scriptMgr.GetRecordingStatus()
	var created *script.Script
	write := func() error { var err error; created, err = a.scriptMgr.StopRecording(); return err }
	var err error
	if a.achievements != nil && status.ScriptID != "" {
		err = a.achievements.Do(social.MedalScriptCreated, status.ScriptID, status.CommandCount > 0, write)
	} else {
		err = write()
	}
	if err == nil && created != nil {
		a.CountServiceUsage("gui_script_created")
	}
	return created, err
}

// GetScriptList 获取脚本列表
func (a *App) GetScriptList() ([]*script.Script, error) {
	return a.scriptMgr.ListScripts()
}

// LoadScript 加载脚本
func (a *App) LoadScript(scriptID string) (*script.Script, error) {
	return a.scriptMgr.LoadScript(scriptID)
}

// UpdateScript 更新脚本
func (a *App) UpdateScript(scriptData *script.Script) error {
	if a.achievements != nil {
		return a.achievements.TrackExisting(social.MedalScriptCreated, scriptData.ID, achievements.EligibleScript(scriptData), func() error { return a.scriptMgr.UpdateScript(scriptData) })
	}
	return a.scriptMgr.UpdateScript(scriptData)
}

// DeleteScript 删除脚本
func (a *App) DeleteScript(scriptID string) error {
	if a.achievements != nil {
		return a.achievements.TrackExisting(social.MedalScriptCreated, scriptID, false, func() error { return a.scriptMgr.DeleteScript(scriptID) })
	}
	return a.scriptMgr.DeleteScript(scriptID)
}

// CreateScript 手动创建空脚本
func (a *App) CreateScript(name, description string) (*script.Script, error) {
	id := uuid.NewString()
	var created *script.Script
	write := func() error {
		var err error
		created, err = a.scriptMgr.CreateScriptWithID(id, name, description)
		return err
	}
	var err error
	if a.achievements != nil {
		err = a.achievements.TrackNew(social.MedalScriptCreated, id, false, write)
	} else {
		err = write()
	}
	if err == nil && created != nil {
		a.CountServiceUsage("gui_script_created")
	}
	return created, err
}

// ReplayScript 回放脚本
func (a *App) ReplayScript(scriptID, sessionID string) (resultErr error) {
	done := a.beginUsage("gui_script")
	defer func() {
		if errors.Is(resultErr, context.Canceled) {
			done("cancelled")
		} else if resultErr != nil {
			done("failure")
		} else {
			done("success")
		}
	}()
	if err := a.scriptMgr.ReplayScript(scriptID, sessionID); err != nil {
		return err
	}
	// 伙伴成长：记录回放派发，不将派发完成视为远端执行成功。
	a.recordCompanion(companion.EventScriptReplayDone, "replay:"+uuid.New().String())
	if a.achievements != nil {
		_ = a.achievements.Record(social.MedalScriptUsed, scriptID, true)
	}
	return nil
}

// ReplayScriptWithVars 带变量值的回放脚本
func (a *App) ReplayScriptWithVars(scriptID, sessionID string, varValues map[string]string) (resultErr error) {
	done := a.beginUsage("gui_script")
	defer func() {
		if errors.Is(resultErr, context.Canceled) {
			done("cancelled")
		} else if resultErr != nil {
			done("failure")
		} else {
			done("success")
		}
	}()
	if err := a.scriptMgr.ReplayScriptWithVars(scriptID, sessionID, varValues); err != nil {
		return err
	}
	a.recordCompanion(companion.EventScriptReplayDone, "replay:"+uuid.New().String())
	if a.achievements != nil {
		_ = a.achievements.Record(social.MedalScriptUsed, scriptID, true)
	}
	return nil
}

// ExportScript 导出脚本为Shell脚本（通过系统文件保存对话框）
func (a *App) ExportScript(scriptID string) error {
	content, err := a.scriptMgr.ExportScript(scriptID)
	if err != nil {
		return err
	}

	path, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		DefaultFilename: "script.sh",
		Filters: []runtime.FileFilter{
			{DisplayName: "Shell 脚本", Pattern: "*.sh"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
	if err != nil || path == "" {
		return err
	}

	return os.WriteFile(path, []byte(content), 0644)
}

// SelectSavePath 弹出系统"另存为"对话框，返回选中的保存路径。
// 用户取消时返回空字符串。
func (a *App) SelectSavePath(defaultName string) string {
	if a.ctx == nil {
		return ""
	}
	path, err := runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
		DefaultFilename: defaultName,
		Filters: []runtime.FileFilter{
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
	if err != nil || path == "" {
		return ""
	}
	return path
}

// GetScriptRecordingStatus 获取脚本录制状态
func (a *App) GetScriptRecordingStatus() script.ScriptStatus {
	return a.scriptMgr.GetRecordingStatus()
}

// storeSessionState 存储会话状态（在Connect成功后调用）
func (a *App) storeSessionState(sessionID string, config ConnectConfig) *SessionState {
	a.sessionStateMu.Lock()
	defer a.sessionStateMu.Unlock()
	if previous := a.sessionStates[sessionID]; previous != nil && previous.Output != nil {
		previous.Output.close()
	}
	if a.sessionStates == nil {
		a.sessionStates = make(map[string]*SessionState)
	}

	st := &SessionState{
		ID:     sessionID,
		Config: config,
		Status: "active",
		Output: newTerminalOutputGate(),
	}
	a.sessionStates[sessionID] = st
	return st
}

// updateSessionState 更新会话状态
func (a *App) updateSessionState(sessionID, status, reason string) {
	a.sessionStateMu.Lock()
	defer a.sessionStateMu.Unlock()

	if state, ok := a.sessionStates[sessionID]; ok {
		state.Status = status
		state.DisconnectReason = reason
	}
}

// ReconnectSession 重新连接断开的会话
func (a *App) ReconnectSession(sessionID string) ConnectResult {
	a.sessionStateMu.RLock()
	state, ok := a.sessionStates[sessionID]
	var config ConnectConfig
	var status string
	if ok {
		config, status = state.Config, state.Status
	}
	a.sessionStateMu.RUnlock()

	if !ok {
		return ConnectResult{
			Success: false,
			Message: "会话不存在或已过期",
		}
	}

	if status != "disconnected" {
		return ConnectResult{
			Success: false,
			Message: "会话未断开，无法重连",
		}
	}

	// 使用原配置和原sessionID重新连接
	result := a.connectTerminal(config, sessionID, remote.Dial, state)

	// 如果连接失败，保持disconnected状态
	// 如果连接成功，ConnectWithID已经更新了状态
	return result
}

// readTerminalChunk aggregates data from a terminal read loop.
// If the initial read (n bytes) filled buf completely, it continues reading
// until a short read, error, or the 256KB size limit. This reduces Wails event
// count during high-throughput scenarios (e.g. cat large file) while keeping
// interactive latency at zero for partial reads.
func readTerminalChunk(r io.Reader, buf []byte, n int) string {
	if n < len(buf) {
		return string(buf[:n])
	}
	// Buffer filled: high-throughput scenario, aggregate reads
	var agg bytes.Buffer
	agg.Write(buf[:n])
	for agg.Len() < 262144 {
		n2, err2 := r.Read(buf)
		if n2 > 0 {
			agg.Write(buf[:n2])
		}
		if n2 < len(buf) || err2 != nil {
			break
		}
	}
	return agg.String()
}

// terminalOutputGate 会话首段输出闸门。
//
// 背景：连接建立瞬间远端往往立刻吐出一批输出（SSH motd/登录 shell 欢迎语/网络设备
// 初始菜单），而前端要等 Connect 返回、创建终端组件、挂上数据监听后才能真正收到。
// 这段窗口内 Wails EventsEmit 因无监听者而直接丢弃——首屏信息就此丢失。闸门在
// "前端监听就绪"之前暂存输出，前端挂好终端后调用 TerminalOutputReady 一次性冲刷，
// 保证首段输出零丢失。
//
// 安全阀：暂存超过 terminalOutputGateMax 后不再累积、直接透传（防止前端迟迟不就绪
// 时无限积压或永久卡住首段输出）；TerminalOutputReady 幂等。
type terminalOutputGate struct {
	mu     sync.Mutex
	closed bool
	ready  bool
	buf    []string
	bufLen int
}

const terminalOutputGateMax = 512 << 10 // 512KB

func newTerminalOutputGate() *terminalOutputGate {
	return &terminalOutputGate{}
}

// Discard old buffered output when the tab closes or a replacement is installed.
func (g *terminalOutputGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.buf = nil
	g.bufLen = 0
}

// feed 处理一段输出。返回 true 表示调用方应立即转发给监听（直接 emit）；
// 返回 false 表示已暂存，等待 TerminalOutputReady 冲刷。
func (g *terminalOutputGate) feed(data string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	if g.ready || g.bufLen+len(data) > terminalOutputGateMax {
		return true
	}
	g.buf = append(g.buf, data)
	g.bufLen += len(data)
	return false
}

// deliver 是生产路径的统一出口：未就绪暂存；就绪后在锁内经 emit 直通。
// 与 markReadyAndEmit 共用同一把锁，保证「旧暂存段冲刷」与「新输出直通」
// 绝不交错——否则重连冲刷期间新输出插队，带光标控制码的旧缓冲段会把
// 新输出覆写掉（Issue #74 的乱序源）。
func (g *terminalOutputGate) deliver(data string, emit func(string)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	if !g.ready && g.bufLen+len(data) <= terminalOutputGateMax {
		g.buf = append(g.buf, data)
		g.bufLen += len(data)
		return
	}
	emit(data)
}

// markReady 标记前端监听已就绪，返回需冲刷的暂存输出（按到达顺序）。
// 幂等：第二次调用返回 nil。
func (g *terminalOutputGate) markReady() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.ready {
		return nil
	}
	g.ready = true
	out := g.buf
	g.buf = nil
	g.bufLen = 0
	return out
}

// markReadyAndEmit 标记就绪并在锁内逐段冲刷暂存输出。与 deliver 的锁内
// 直通互斥，保证冲刷段与新输出严格按到达顺序到达前端。
func (g *terminalOutputGate) markReadyAndEmit(emit func(string)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.ready {
		return
	}
	g.ready = true
	for _, data := range g.buf {
		emit(data)
	}
	g.buf = nil
	g.bufLen = 0
}

// TerminalOutputReady 前端在创建终端并挂好数据监听后调用：冲刷会话建立初期
// 暂存的输出（motd/banner 等），修复连接首包在监听就绪前丢失的问题。
func (a *App) TerminalOutputReady(sessionID string) {
	a.sessionStateMu.RLock()
	state := a.sessionStates[sessionID]
	a.sessionStateMu.RUnlock()
	if state == nil || state.Output == nil {
		return
	}
	state.Output.markReadyAndEmit(func(data string) {
		runtime.EventsEmit(a.ctx, "terminal-data:"+sessionID, data)
	})
}

// initPatchStore 根据配置初始化补丁存储
func (a *App) initPatchStore() {
	cfg := a.configMgr.Config.PatchStore
	remoteURL := strings.TrimSpace(cfg.RemoteURL)
	a.refreshPatchSyncStatusConfig()
	if !cfg.Enabled || remoteURL == "" {
		a.setPatchStore(nil)
		a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
			status.LastSyncMessage = "补丁同步未启用"
		})
		return
	}

	localDir := filepath.Join(filepath.Dir(a.configMgr.Config.Log.Dir), "patchstore")
	branch := strings.TrimSpace(cfg.Branch)
	if branch == "" {
		branch = "main"
	}

	store := patchstore.NewGitPatchStore(
		remoteURL,
		localDir,
		branch,
		"",
		"",
	)
	a.setPatchStore(store)

	go func(store patchstore.PatchStore) {
		if err := a.runPatchSync(store); err != nil {
			slog.Error("initial patch sync failed", "error", err)
		}
	}(store)
}

func (a *App) runPatchSync(store patchstore.PatchStore) error {
	if !a.patchSyncing.CompareAndSwap(false, true) {
		return fmt.Errorf("patch sync already running")
	}
	defer a.patchSyncing.Store(false)

	a.refreshPatchSyncStatusConfig()
	a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
		status.Running = true
		status.Progress = 5
		status.ProgressLabel = "正在拉取远端补丁..."
	})

	err := a.syncPatches(store)
	now := time.Now().Format("2006-01-02 15:04:05")
	if err != nil {
		a.refreshPatchSyncStatusConfig()
		a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
			status.Running = false
			status.LastSyncAt = now
			status.LastSyncSuccess = false
			status.LastSyncMessage = err.Error()
			status.Progress = 0
			status.ProgressLabel = ""
		})
		return err
	}

	a.refreshPatchSyncStatusConfig()
	a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
		status.Running = false
		status.LastSyncAt = now
		status.LastSyncSuccess = true
		status.Progress = 100
		status.ProgressLabel = ""
		if status.PendingCount > 0 {
			status.LastSyncMessage = fmt.Sprintf("同步完成，仍有 %d 条待重试补丁", status.PendingCount)
		} else {
			status.LastSyncMessage = "同步完成"
		}
	})
	return nil
}

// syncPatches 从共享存储同步补丁并重建本地知识文件
func (a *App) syncPatches(store patchstore.PatchStore) error {
	if store == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	remotePatches, err := store.DownloadAll(ctx)
	if err != nil {
		return fmt.Errorf("download patches: %w", err)
	}

	a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
		status.Progress = 40
		status.ProgressLabel = fmt.Sprintf("已拉取 %d 条补丁", len(remotePatches))
	})

	pendingStore := a.newPendingPatchStore()
	pendingPatches, err := pendingStore.List()
	if err != nil {
		return fmt.Errorf("list pending patches: %w", err)
	}

	patches := mergePatches(remotePatches, pendingPatches)
	if len(patches) == 0 {
		return nil
	}

	knowledgeDir := a.resolveKnowledgeBase()
	a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
		status.Progress = 65
		status.ProgressLabel = "重建本地知识文件..."
	})
	count, err := knowledge.RebuildFromPatches(knowledgeDir, patches)
	if err != nil {
		return fmt.Errorf("rebuild from patches: %w", err)
	}

	if count > 0 {
		if err := a.aiService.UpdateCatalog(knowledgeDir); err != nil {
			slog.Error("failed to update catalog after patch sync", "error", err)
		}
		slog.Info("patch sync completed", "patches", len(patches), "files_rebuilt", count)
	}

	if err := a.flushPendingPatches(store, pendingStore, remotePatches, pendingPatches, func(done, total int) {
		a.updatePatchSyncStatus(func(status *PatchSyncStatus) {
			if total > 0 {
				status.Progress = 65 + 30*done/total
				status.ProgressLabel = fmt.Sprintf("推送待上传补丁 (%d/%d)", done, total)
			}
		})
	}); err != nil {
		slog.Warn("flush pending patches failed", "error", err)
	}

	return nil
}

// uploadPatch 异步上传补丁到共享存储
func (a *App) uploadPatch(store patchstore.PatchStore, pendingStore *patchstore.PendingStore, patch patchstore.Patch) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := store.Upload(ctx, patch); err != nil {
		slog.Error("failed to upload patch", "error", err, "service", patch.Service, "patch_id", patch.ID)
		return
	}

	if err := pendingStore.Delete(patch); err != nil {
		slog.Warn("failed to delete pending patch after upload", "error", err, "patch_id", patch.ID)
	}

	slog.Info("patch uploaded", "id", patch.ID, "service", patch.Service, "module", patch.Module)
}

// flushPendingPatches 逐条上传 outbox 中远端缺失的补丁；onProgress 在每条
// 成功后收到 (done, total)，用于同步进度上报。
func (a *App) flushPendingPatches(store patchstore.PatchStore, pendingStore *patchstore.PendingStore, remotePatches []patchstore.Patch, pendingPatches []patchstore.Patch, onProgress func(done, total int)) error {
	remoteByID := make(map[string]struct{}, len(remotePatches))
	for _, patch := range remotePatches {
		remoteByID[patch.ID] = struct{}{}
	}

	sort.Slice(pendingPatches, func(i, j int) bool {
		return pendingPatches[i].Timestamp.Before(pendingPatches[j].Timestamp)
	})

	total := len(pendingPatches)
	done := 0
	for _, patch := range pendingPatches {
		if _, exists := remoteByID[patch.ID]; exists {
			if err := pendingStore.Delete(patch); err != nil {
				return err
			}
			done++
			if onProgress != nil {
				onProgress(done, total)
			}
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := store.Upload(ctx, patch)
		cancel()
		if err != nil {
			return err
		}
		if err := pendingStore.Delete(patch); err != nil {
			return err
		}
		done++
		if onProgress != nil {
			onProgress(done, total)
		}
	}

	return nil
}

func mergePatches(remotePatches []patchstore.Patch, pendingPatches []patchstore.Patch) []patchstore.Patch {
	merged := make([]patchstore.Patch, 0, len(remotePatches)+len(pendingPatches))
	seen := make(map[string]struct{}, len(remotePatches)+len(pendingPatches))

	appendUnique := func(patches []patchstore.Patch) {
		for _, patch := range patches {
			if _, exists := seen[patch.ID]; exists {
				continue
			}
			seen[patch.ID] = struct{}{}
			merged = append(merged, patch)
		}
	}

	appendUnique(remotePatches)
	appendUnique(pendingPatches)
	return merged
}

// migrateScriptsFromLegacyPath 将旧路径下的脚本数据迁移到新的独立目录
// 旧路径: {legacyBase}/script_*.json (脚本数据) + {legacyBase}/script/recording_*.json (冗余录制数据)
// 新路径: {newBase}/script_*.json
func migrateScriptsFromLegacyPath(legacyBase, newBase string) {
	migrateScriptExtFiles(legacyBase, newBase)
	cleanupLegacyRecordingFiles(legacyBase)
}

func migrateScriptExtFiles(srcDir, dstDir string) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "script_") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(dstDir, entry.Name())

		if _, err := os.Stat(dst); err == nil {
			continue
		}

		os.MkdirAll(dstDir, 0755)
		if err := os.Rename(src, dst); err != nil {
			data, err := os.ReadFile(src)
			if err != nil {
				continue
			}
			os.WriteFile(dst, data, 0644)
			os.Remove(src)
		}
	}
}

// cleanupRedundantRecordingFiles 清理脚本目录下冗余的 scripts/script/ 子目录
// 这些 recording_*.json 已不再需要，所有数据已在 script_*.json 中
func cleanupRedundantRecordingFiles(scriptsDir string) {
	recDir := filepath.Join(scriptsDir, "script")
	entries, err := os.ReadDir(recDir)
	if err != nil {
		return // 目录不存在，无需清理
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			os.Remove(filepath.Join(recDir, entry.Name()))
		}
	}
	os.Remove(recDir) // 目录为空则删除
}

// cleanupLegacyRecordingFiles 清理旧路径下冗余的 recording_*.json
// 旧路径: {legacyBase}/script/recording_*.json
func cleanupLegacyRecordingFiles(legacyBase string) {
	recDir := filepath.Join(legacyBase, "script")
	entries, err := os.ReadDir(recDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			os.Remove(filepath.Join(recDir, entry.Name()))
		}
	}
	os.Remove(recDir)
}
