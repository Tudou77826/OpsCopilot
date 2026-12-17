package filetransfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const defaultRelayBaseDir = "/tmp/opscopilot"

const maxBase64DirectBytes = 100 * 1024 * 1024 // 100 MiB per file, bounded block transfer

const (
	rootRelayOK   = "__RELAY_OK__"
	rootRelayFail = "__RELAY_FAIL__"
	// rootRelayStart 标记命令输出的起点。命令里以 __RELAY""_START__ 的
	// 引号拼接形式发送，shell 求值后输出本常量——这样即使 PTY 回显了
	// 整条命令，回显文本里也不含任何标记的字面形态，不会误触发判定。
	rootRelayStart = "__RELAY_START__"
)

// rootShellSession holds a persistent su session on an SSH channel.
// Commands are serialized; a cancelled caller can leave the queue immediately.
type rootShellSession struct {
	session      *ssh.Session
	stdin        io.WriteCloser
	stdout       io.Reader
	commands     chan struct{}
	base64Ready  bool // protected by commands; only this private file channel is changed
	base64Stream bool
}

func (s *rootShellSession) lockCommand(ctx context.Context) (func(), error) {
	select {
	case s.commands <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.commands
			return nil, err
		}
		return func() { <-s.commands }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// RootRelayTransport implements file operations via su + /tmp/opscopilot/ relay directory.
// When root SSH direct login is disabled (PermitRootLogin=no), this transport uses
// the existing SSH connection with su escalation to access root-owned files.
//
// The su session is created once and reused across multiple commands to avoid
// the overhead of repeated SSH session + PTY + su setup (especially through bastion hosts).
type RootRelayTransport struct {
	sshClient    *ssh.Client
	rootPassword string
	loginUser    string // login username, used to chown relay directory for SCP access
	skipRelay    bool   // when true, skip SFTP/SCP/relay-dir and go directly to base64
	useExec      bool   // when true, run stateless non-PTY SSH exec commands (no su, no PTY wrapping)

	mu         sync.Mutex
	shell      *rootShellSession // cached su session, nil if not yet created
	creating   chan struct{}
	generation uint64
}

func NewRootRelayTransport(client *ssh.Client, rootPassword string, loginUser string) *RootRelayTransport {
	return &RootRelayTransport{
		sshClient:    client,
		rootPassword: rootPassword,
		loginUser:    loginUser,
	}
}

// NewExecShellTransport creates a stateless shell FS transport that runs each
// command over a clean non-PTY SSH exec channel (no su, no 80-col PTY wrapping,
// no MOTD/prompt noise, real exit status).
func NewExecShellTransport(client *ssh.Client) *RootRelayTransport {
	return &RootRelayTransport{
		sshClient: client,
		useExec:   true,
	}
}

// Close releases any cached root shell session.
func (t *RootRelayTransport) Close() {
	t.mu.Lock()
	shell := t.shell
	t.shell = nil
	t.generation++
	t.mu.Unlock()
	// Closing the SSH channel must not wait for a blocked command's stdin.
	if shell != nil {
		shell.session.Close()
	}
}

// SetSkipRelay controls whether the transport skips SFTP/SCP relay directory
// and goes directly to base64 transfer. Set to true when connecting through
// a bastion host where SFTP/SCP are unreliable.
func (t *RootRelayTransport) SetSkipRelay(skip bool) {
	t.skipRelay = skip
}

// getSession returns the cached root shell session, creating one if needed.
func (t *RootRelayTransport) getSession(ctx context.Context) (*rootShellSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.creating == nil {
		t.creating = make(chan struct{}, 1)
	}
	gate := t.creating
	shell := t.shell
	t.mu.Unlock()
	if shell != nil {
		return shell, nil
	}
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	t.mu.Lock()
	if t.shell != nil {
		shell = t.shell
		t.mu.Unlock()
		return shell, nil
	}
	generation := t.generation
	t.mu.Unlock()
	shell, err := t.createSession(ctx)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		shell.session.Close()
		return nil, err
	}
	if t.generation != generation {
		shell.session.Close()
		return nil, fmt.Errorf("文件传输会话已关闭，请重试")
	}
	t.shell = shell
	return shell, nil
}

func (t *RootRelayTransport) createSession(ctx context.Context) (*rootShellSession, error) {
	slog.Debug("rootRelay creating new su session", "loginUser", t.loginUser)
	type opened struct {
		session *ssh.Session
		err     error
	}
	ready := make(chan opened)
	go func() {
		session, err := t.sshClient.NewSession()
		select {
		case ready <- opened{session, err}:
		case <-ctx.Done():
			if session != nil {
				session.Close()
			}
		}
	}()
	var session *ssh.Session
	var err error
	select {
	case value := <-ready:
		session, err = value.session, value.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("创建 SSH 会话失败: %s", err)}
	}
	// Closing only this owned channel interrupts PTY, shell and su setup. A
	// stalled server must not hold the transport mutex or delay queued cancels.
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()

	modes := ssh.TerminalModes{
		ssh.ECHO:          0,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := session.RequestPty("xterm", 50, 80, modes); err != nil {
		session.Close()
		return nil, &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("请求 PTY 失败: %s", err)}
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return nil, &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("获取 stdin 失败: %s", err)}
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		return nil, &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("获取 stdout 失败: %s", err)}
	}

	if err := session.Shell(); err != nil {
		session.Close()
		return nil, &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("启动 shell 失败: %s", err)}
	}

	// 不读初始提示符：静默设备（受限 CLI 不回显任何内容）会让这里的读
	// 永久阻塞。命令输出靠 START/OK 标记定界，提示符等杂散字节会被
	// extractMarked 连同回显一起丢弃。

	// If loginUser is empty, we are already the target user (e.g., connected as root).
	// Skip su entirely and use the shell directly.
	if t.loginUser == "" {
		slog.Debug("rootRelay loginUser empty, skipping su, using current shell")
	} else {
		// Send "su -"
		if _, err := io.WriteString(stdin, "su -\n"); err != nil {
			session.Close()
			return nil, &TransferError{Code: ErrorCodeAuthFailed, Message: fmt.Sprintf("发送 su 命令失败: %s", err)}
		}

		// Wait for password prompt
		if err := waitForOutput(stdout, []string{"Password:", "密码："}, 10*time.Second); err != nil {
			session.Close()
			return nil, &TransferError{Code: ErrorCodeAuthFailed, Message: fmt.Sprintf("等待密码提示超时: %s", err)}
		}

		// Send root password
		if _, err := io.WriteString(stdin, t.rootPassword+"\n"); err != nil {
			session.Close()
			return nil, &TransferError{Code: ErrorCodeAuthFailed, Message: fmt.Sprintf("发送密码失败: %s", err)}
		}

		// Wait for root shell prompt (# or $) — 提示符只表示"shell 就绪"：
		// su 失败（密码错/PAM 拒绝）回落后同样是登录用户的 "$ " 提示符，
		// 不能据此认定提权成功，必须再用 id -u 严格验证（#75）。
		if err := waitForOutput(stdout, []string{"# ", "$ "}, 10*time.Second); err != nil {
			slog.Error("rootRelay su auth failed", "error", err)
			session.Close()
			return nil, &TransferError{Code: ErrorCodeAuthFailed, Message: "su 认证失败或超时"}
		}
		if err := verifyRootUID(ctx, stdin, stdout); err != nil {
			slog.Error("rootRelay su verification failed", "error", err)
			session.Close()
			return nil, err
		}
		slog.Debug("rootRelay su auth succeeded")
	}

	shell := &rootShellSession{
		session:  session,
		stdin:    stdin,
		stdout:   stdout,
		commands: make(chan struct{}, 1),
	}
	slog.Debug("rootRelay session created")
	return shell, nil
}

// verifyRootUID 在 su 会话上执行 id -u 并要求结果为 0（root）。
// 仅凭提示符（"# "/"$ "）判断提权成功会把 su 失败回落到登录用户的 "$ " 误判为
// 成功，整个 relay 静默以登录用户身份运行——文件面板呈现登录用户权限，
// 会话重建后又变回 root，出现"列表与上传权限不一致"（#75）。
// 标记以引号拼接形式发送，回显文本里不含字面标记，不会提前命中。
func verifyRootUID(ctx context.Context, stdin io.Writer, stdout io.Reader) error {
	if _, err := io.WriteString(stdin, `echo __RELAY""_START__; id -u && echo __RELAY""_OK__ || echo __RELAY""_FAIL__`+"\n"); err != nil {
		return &TransferError{Code: ErrorCodeAuthFailed, Message: fmt.Sprintf("发送提权验证命令失败: %s", err)}
	}
	out, err := readUntilMarker(ctx, stdout, rootRelayOK, rootRelayFail, 10*time.Second)
	if err != nil {
		return &TransferError{Code: ErrorCodeAuthFailed, Message: "su 提权验证读取失败: " + err.Error()}
	}
	if out.failed {
		return &TransferError{Code: ErrorCodeAuthFailed, Message: "su 提权验证命令执行失败"}
	}
	if !containsUIDZero(out.raw) {
		return &TransferError{Code: ErrorCodeAuthFailed, Message: "su 提权未生效：会话仍是登录用户（请检查 root 密码）"}
	}
	return nil
}

// containsUIDZero 判断 id -u 输出中是否存在独立一行的 0。PTY 输出可能带
// 提示符前缀或命令回显，逐行 trim 后比较整行。
func containsUIDZero(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "0" {
			return true
		}
	}
	return false
}

// invalidateSession closes and discards the current root shell session.
func (t *RootRelayTransport) invalidateSession(expected *rootShellSession) {
	t.mu.Lock()
	if t.shell == expected {
		slog.Debug("rootRelay session invalid, closing and recreating")
		t.shell = nil
	}
	t.mu.Unlock()
	// A queued command may still hold an old session after another caller has
	// recreated it. Never close the replacement because that old command failed.
	if expected != nil && expected.session != nil {
		expected.session.Close()
	}
}

// runAsRoot executes a single command as root using a persistent su session.
// If the session is dead, it is invalidated and a fresh one is created on the next call.
func (t *RootRelayTransport) runAsRoot(ctx context.Context, cmd string) (string, error) {
	if t.useExec {
		return t.runExec(ctx, cmd)
	}
	// Trate long commands (e.g. base64 chunks) to avoid flooding logs
	logCmd := cmd
	if len(logCmd) > 200 {
		logCmd = logCmd[:200] + fmt.Sprintf("... (truncated, total %d bytes)", len(cmd))
	}
	slog.Debug("rootRelay executing root command", "cmd", logCmd)
	shell, err := t.getSession(ctx)
	if err != nil {
		return "", err
	}

	unlock, err := shell.lockCommand(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()

	// 发送实际命令。前置 echo START 定界输出起点（把登录提示符、命令回显
	// 等杂散字节挡在标记之前）；三个标记都以引号拼接形式写入命令，回显
	// 文本不含字面标记，ECHO 开启的设备也不会提前命中。
	fullCmd := `echo __RELAY""_START__; ` + cmd + ` && echo __RELAY""_OK__ || echo __RELAY""_FAIL__`
	if _, err := io.WriteString(shell.stdin, fullCmd+"\n"); err != nil {
		t.invalidateSession(shell)
		return "", &TransferError{Code: ErrorCodeNetwork, Message: fmt.Sprintf("发送命令失败: %s", err)}
	}

	// Read output until we see the marker, with context cancellation support
	output, err := readUntilMarker(ctx, shell.stdout, rootRelayOK, rootRelayFail, 60*time.Second)
	if err != nil {
		t.invalidateSession(shell)
		return "", err
	}

	if output.failed {
		slog.Error("rootRelay command failed", "output", output.raw)
		return "", &TransferError{Code: ErrorCodePermissionDenied, Message: fmt.Sprintf("root 命令执行失败: %s", output.raw)}
	}

	slog.Debug("rootRelay command succeeded", "outputLen", len(output.raw))
	return output.raw, nil
}

// runExec executes a single remote command over a clean non-PTY SSH exec session.
func (t *RootRelayTransport) runExec(ctx context.Context, cmd string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", &TransferError{Code: ErrorCodeNetwork, Message: "操作已取消"}
	}
	session, err := t.sshClient.NewSession()
	if err != nil {
		return "", toTransferError(err)
	}
	defer func() { go session.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		done <- session.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = session.Close()
		return "", &TransferError{Code: ErrorCodeNetwork, Message: "操作已取消"}
	case err := <-done:
		out := strings.TrimRight(strings.ReplaceAll(stdout.String(), "\r", ""), "\n")
		if err != nil {
			errMsg := strings.TrimSpace(stderr.String())
			if errMsg == "" {
				errMsg = strings.TrimSpace(out)
			}
			if errMsg == "" {
				errMsg = err.Error()
			}
			return "", &TransferError{Code: ErrorCodePermissionDenied, Message: fmt.Sprintf("远端命令执行失败: %s", errMsg)}
		}
		return out, nil
	}
}

type relayOutput struct {
	raw    string
	failed bool
}

// prepareRelayDir creates a unique relay directory under /tmp/opscopilot/.
// Returns the relay directory path and a cleanup function.
func (t *RootRelayTransport) prepareRelayDir(ctx context.Context) (relayDir string, cleanup func(), err error) {
	id := uuid.New().String()[:8]
	relayDir = defaultRelayBaseDir + "/" + id + "/"
	slog.Debug("rootRelay creating relay directory", "dir", relayDir)

	// Ensure base directory exists
	if _, err := t.runAsRoot(ctx, "mkdir -p "+defaultRelayBaseDir); err != nil {
		return "", nil, &TransferError{Code: ErrorCodeRelayFailed, Message: fmt.Sprintf("创建中转目录失败: %s", err)}
	}

	// Create relay directory
	if _, err := t.runAsRoot(ctx, "mkdir -p "+relayDir); err != nil {
		return "", nil, &TransferError{Code: ErrorCodeRelayFailed, Message: fmt.Sprintf("创建中转目录失败: %s", err)}
	}

	// Chown relay directory to login user so SCP (running as login user) can write to it
	if t.loginUser != "" {
		if _, err := t.runAsRoot(ctx, "chown "+shellSingleQuote(t.loginUser)+" "+shellSingleQuote(relayDir)); err != nil {
			return "", nil, &TransferError{Code: ErrorCodeRelayFailed, Message: fmt.Sprintf("chown 中转目录失败: %s", err)}
		}
	}

	cleanup = func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = t.runAsRoot(cleanupCtx, "rm -rf "+shellSingleQuote(relayDir))
	}

	return relayDir, cleanup, nil
}

// checkTmpSpace checks if /tmp has enough space for the transfer.
func (t *RootRelayTransport) checkTmpSpace(ctx context.Context, requiredBytes int64) error {
	cmd := "df -B1 /tmp | tail -1 | awk '{print $4}'"
	output, err := t.runAsRoot(ctx, cmd)
	if err != nil {
		return nil // If we can't check, proceed anyway
	}
	avail, parseErr := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	if parseErr != nil {
		return nil
	}
	if avail < requiredBytes {
		return &TransferError{
			Code:    ErrorCodeRelayNoSpace,
			Message: fmt.Sprintf("/tmp 空间不足: 需要 %d 字节，可用 %d 字节", requiredBytes, avail),
		}
	}
	return nil
}

// emitStep sends a step notification through the progress callback.
func emitStep(progress func(Progress), step string) {
	if progress != nil {
		progress(Progress{BytesTotal: -1, Step: step})
	}
}

// computeLocalMD5 computes the MD5 hash of a local file and returns the hex digest.
func computeLocalMD5(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("读取文件失败: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// computeRemoteMD5 computes the MD5 hash of a remote file via runAsRoot.
func (t *RootRelayTransport) computeRemoteMD5(ctx context.Context, remotePath string) (string, error) {
	output, err := t.runAsRoot(ctx, fmt.Sprintf("md5sum %s", shellSingleQuote(remotePath)))
	if err != nil {
		return "", fmt.Errorf("远程 md5sum 执行失败: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) < 1 {
		return "", fmt.Errorf("md5sum 输出格式异常: %q", output)
	}
	return fields[0], nil
}

// Upload uploads a local file to a remote path via root relay.
func (t *RootRelayTransport) Upload(ctx context.Context, localPath, remotePath string, progress func(Progress)) (TransferResult, error) {
	slog.Debug("rootRelay upload starting", "src", localPath, "dst", remotePath)
	emitStep(progress, "正在检查本地文件...")

	// Get local file size for space check
	lp := filepath.Clean(localPath)
	st, err := os.Stat(lp)
	if err != nil {
		return TransferResult{}, toTransferError(err)
	}
	fileSize := st.Size()

	// Through bastion: skip SFTP/SCP relay entirely, go directly to base64
	if t.skipRelay {
		slog.Debug("rootRelay skipping SFTP/SCP relay, using base64 direct mode")
		emitStep(progress, "正在通过 base64 直传...")
		return t.uploadViaBase64(ctx, lp, normalizeRemotePath(remotePath), fileSize, progress)
	}

	// Check space
	emitStep(progress, "正在检查中转空间...")
	if err := t.checkTmpSpace(ctx, fileSize); err != nil {
		return TransferResult{}, err
	}

	slog.Debug("rootRelay file size", "bytes", fileSize)

	// Prepare relay directory
	emitStep(progress, "正在创建中转目录...")
	relayDir, cleanup, err := t.prepareRelayDir(ctx)
	if err != nil {
		return TransferResult{}, err
	}
	defer cleanup()

	slog.Debug("rootRelay using relay directory", "dir", relayDir)

	// Upload to relay directory via SFTP (as normal user), fallback to SCP
	fileName := path.Base(normalizeRemotePath(remotePath))
	relayPath := relayDir + fileName

	// Try SFTP → SCP → base64 direct upload.
	// Handshake/startup timeouts are enforced inside DialSFTP and SCPTransport
	// so large-file streaming is never killed by a fixed total timeout.
	emitStep(progress, "正在上传到中转目录...")
	sftpTr := NewSFTPTransport(t.sshClient)
	res, err := sftpTr.Upload(ctx, localPath, relayPath, progress)
	if err != nil {
		if ctx.Err() != nil {
			return TransferResult{}, err
		}
		slog.Debug("rootRelay SFTP upload to relay failed", "error", err)
		// SFTP failed, fallback to SCP
		emitStep(progress, "SFTP 不可用，切换 SCP 上传...")
		scpTr := NewSCPTransport(t.sshClient)
		res, err = scpTr.Upload(ctx, localPath, relayPath, progress)
		if err != nil {
			if ctx.Err() != nil {
				return TransferResult{}, err
			}
			// Both SFTP and SCP failed, fallback to base64 direct upload via su
			emitStep(progress, "SFTP/SCP 均不可用，使用 base64 直传...")
			slog.Debug("rootRelay SFTP/SCP both failed, falling back to base64 direct mode")
			cleanup() // clean relay dir, we don't need it
			return t.uploadViaBase64(ctx, lp, normalizeRemotePath(remotePath), fileSize, progress)
		}
	}

	// Copy from relay to target as root.
	emitStep(progress, "正在提权复制到目标路径...")
	// chown is best-effort (||true) but cp must succeed.
	parentDir := path.Dir(normalizeRemotePath(remotePath))
	cmd := fmt.Sprintf(
		"cp %s %s && (chown --reference=%s %s 2>/dev/null || true)",
		shellSingleQuote(relayPath),
		shellSingleQuote(normalizeRemotePath(remotePath)),
		shellSingleQuote(parentDir),
		shellSingleQuote(normalizeRemotePath(remotePath)),
	)
	if _, err := t.runAsRoot(ctx, cmd); err != nil {
		return TransferResult{}, err
	}

	if res.Transport == "" {
		res.Transport = "Root 中转（SFTP/SCP）"
	}
	slog.Info("rootRelay upload done", "src", localPath, "dst", remotePath, "bytes", res.Bytes)
	return res, nil
}

// Base64 data uses bounded commands and staged destination files.
func (t *RootRelayTransport) uploadViaBase64(ctx context.Context, lp, remotePath string, fileSize int64, progress func(Progress)) (TransferResult, error) {
	return (base64Transfer{run: t.runBase64Command, uploadChunk: t.uploadBase64Block}).upload(ctx, lp, remotePath, progress)
}
func (t *RootRelayTransport) downloadViaBase64(ctx context.Context, remotePath, localPath string, fileSize int64, progress func(Progress)) (TransferResult, error) {
	return (base64Transfer{run: t.runBase64Command}).download(ctx, remotePath, localPath, fileSize, progress)
}

// Download downloads a remote file to a local path via root relay.
func (t *RootRelayTransport) Download(ctx context.Context, remotePath, localPath string, progress func(Progress)) (TransferResult, error) {
	slog.Debug("rootRelay download starting", "src", remotePath, "dst", localPath)
	emitStep(progress, "正在获取远程文件信息...")

	rp := normalizeRemotePath(remotePath)

	// Get remote file size
	statOutput, err := t.runAsRoot(ctx, fmt.Sprintf("test -f %s && stat -Lc '%%s' -- %s", shellSingleQuote(rp), shellSingleQuote(rp)))
	if err != nil {
		return TransferResult{}, err
	}
	fileSize, parseErr := strconv.ParseInt(strings.TrimSpace(statOutput), 10, 64)
	if parseErr != nil || fileSize < 0 {
		return TransferResult{}, fmt.Errorf("无法确定远端普通文件大小")
	}

	// Through bastion: skip SFTP/SCP relay entirely, go directly to base64
	if t.skipRelay {
		slog.Debug("rootRelay skipping SFTP/SCP relay, using base64 direct download mode")
		emitStep(progress, "正在通过 base64 直传下载...")
		return t.downloadViaBase64(ctx, normalizeRemotePath(remotePath), localPath, fileSize, progress)
	}

	// Check space
	if fileSize > 0 {
		emitStep(progress, "正在检查中转空间...")
		if err := t.checkTmpSpace(ctx, fileSize); err != nil {
			return TransferResult{}, err
		}
	}

	// Prepare relay directory
	emitStep(progress, "正在创建中转目录...")
	relayDir, cleanup, err := t.prepareRelayDir(ctx)
	if err != nil {
		return TransferResult{}, err
	}
	defer cleanup()

	// Copy to relay as root, preserving filename
	fileName := path.Base(rp)
	relayPath := relayDir + fileName

	emitStep(progress, "正在提权复制到中转目录...")
	cmd := fmt.Sprintf("cp %s %s && chmod 644 %s",
		shellSingleQuote(rp),
		shellSingleQuote(relayPath),
		shellSingleQuote(relayPath),
	)
	if _, err := t.runAsRoot(ctx, cmd); err != nil {
		return TransferResult{}, err
	}

	// Download from relay via SFTP (as normal user), fallback to SCP, then base64.
	// Handshake timeouts are bounded inside DialSFTP and SCPTransport without capping
	// large-file streaming duration.
	emitStep(progress, "正在下载到本地...")
	sftpTr := NewSFTPTransport(t.sshClient)
	res, err := sftpTr.Download(ctx, relayPath, localPath, progress)
	if err != nil {
		if ctx.Err() != nil {
			return TransferResult{}, err
		}
		// SFTP failed, fallback to SCP
		emitStep(progress, "SFTP 不可用，切换 SCP 下载...")
		scpTr := NewSCPTransport(t.sshClient)
		res, err = scpTr.Download(ctx, relayPath, localPath, progress)
		if err != nil {
			if ctx.Err() != nil {
				return TransferResult{}, err
			}
			// Both SFTP and SCP failed, fallback to base64 direct download
			emitStep(progress, "SFTP/SCP 均不可用，使用 base64 直传下载...")
			slog.Debug("rootRelay SFTP/SCP download both failed, falling back to base64 direct mode")
			cleanup() // clean relay dir
			return t.downloadViaBase64(ctx, normalizeRemotePath(remotePath), localPath, fileSize, progress)
		}
	}
	slog.Info("rootRelay download done", "src", remotePath, "dst", localPath, "bytes", res.Bytes)
	return res, nil
}

// UploadTree 目录上传（合并语义：目标目录并入、同名文件覆盖）。
//
// 跳板机（skipRelay）走 base64 逐文件直传：先预扫描并整体拒绝超限文件
// （单文件 10MB 上限，一次列全，避免传到一半才失败），再逐目录 mkdir、
// 逐文件传输；单文件失败收集进 Failures 后继续。
//
// 非跳板机走"整树一次中转"：本地整树先经 SFTP 传到中转目录（整个任务只
// prepareRelayDir 一次，避免逐文件建/删中转目录的开销），root 一次
// cp -r 落位（staging 目录名与目标同名，cp 进父目录天然形成"存在即合并"）。
// 中转阶段任一文件失败即中止且不落位——把半棵树 cp 到目标会让用户误以为
// 传输完成，宁可整体失败重试。
func (t *RootRelayTransport) UploadTree(ctx context.Context, localDir, remoteDir string, progress func(Progress)) (TreeResult, error) {
	lp := filepath.Clean(localDir)
	if st, err := os.Stat(lp); err != nil {
		return TreeResult{}, toTransferError(err)
	} else if !st.IsDir() {
		return TreeResult{}, &TransferError{Code: ErrorCodeUnknown, Message: "仅支持上传目录: " + localDir}
	}
	rp := normalizeRemotePath(remoteDir)

	if t.skipRelay {
		res, err := UploadTree(ctx, lp, rp, progress, UploadTreeOps{
			Mkdir:      t.Mkdir,
			UploadFile: t.Upload,
			OnPlan:     RejectOversizedLocal,
		})
		if err == nil {
			res.Transport = "Base64 直传"
		}
		return res, err
	}

	plan, err := WalkLocalTree(lp)
	if err != nil {
		return TreeResult{}, err
	}
	var total int64
	for _, f := range plan.Files {
		total += f.Size
	}
	emitStep(progress, "正在检查中转空间...")
	if err := t.checkTmpSpace(ctx, total); err != nil {
		return TreeResult{}, err
	}

	relayDir, cleanup, err := t.prepareRelayDir(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	defer cleanup()

	staging := relayDir + path.Base(rp)
	sftpTr := NewSFTPTransport(t.sshClient)
	res, err := UploadTree(ctx, lp, staging, progress, UploadTreeOps{
		Mkdir:      sftpTr.Mkdir,
		UploadFile: sftpTr.Upload,
	})
	if err != nil {
		return res, err
	}
	if res.Files != len(plan.Files) {
		return res, &TransferError{
			Code:    ErrorCodeRelayFailed,
			Message: fmt.Sprintf("%d 个文件上传到中转目录失败，已中止（目标未做任何改动）", len(plan.Files)-res.Files),
		}
	}

	emitStep(progress, "正在提权复制到目标路径...")
	parent := path.Dir(rp)
	cmd := fmt.Sprintf("mkdir -p %s && cp -r -- %s %s",
		shellSingleQuote(parent), shellSingleQuote(staging), shellSingleQuote(parent+"/"))
	if _, err := t.runAsRoot(ctx, cmd); err != nil {
		return res, err
	}
	slog.Info("rootRelay tree upload done", "src", lp, "dst", rp, "files", res.Files, "bytes", res.Bytes)
	res.Transport = "Root 中转（SFTP/SCP）"
	return res, nil
}

// DownloadTree 目录下载（合并语义，语义与单文件下载一致：本地同名文件覆盖）。
//
// 跳板机走 base64 逐文件下载（同样预扫描单文件上限）；非跳板机整树一次中转：
// root 一次 cp -r 到中转目录（chmod 保证登录身份可读），再经 SFTP 整树拉回
// 本地（本地目录由编排层 MkdirAll，存在即合并）。
func (t *RootRelayTransport) DownloadTree(ctx context.Context, remoteDir, localDir string, progress func(Progress)) (TreeResult, error) {
	rp := normalizeRemotePath(remoteDir)
	lp := filepath.Clean(localDir)

	if t.skipRelay {
		res, err := DownloadTree(ctx, rp, lp, progress, DownloadTreeOps{
			List:         t.List,
			DownloadFile: t.Download,
			OnPlan:       RejectOversizedRemote,
		})
		if err == nil {
			res.Transport = "Base64 直传"
		}
		return res, err
	}

	emitStep(progress, "正在枚举远端目录...")
	plan, err := WalkRemoteTree(ctx, rp, t.List)
	if err != nil {
		return TreeResult{}, err
	}
	var total int64
	for _, f := range plan.Files {
		total += f.Size
	}
	emitStep(progress, "正在检查中转空间...")
	if err := t.checkTmpSpace(ctx, total); err != nil {
		return TreeResult{}, err
	}

	relayDir, cleanup, err := t.prepareRelayDir(ctx)
	if err != nil {
		return TreeResult{}, err
	}
	defer cleanup()

	staging := relayDir + path.Base(rp)
	emitStep(progress, "正在提权复制到中转目录...")
	cmd := fmt.Sprintf("cp -r -- %s %s && chmod -R a+rX %s",
		shellSingleQuote(rp), shellSingleQuote(staging), shellSingleQuote(staging))
	if _, err := t.runAsRoot(ctx, cmd); err != nil {
		return TreeResult{}, err
	}

	sftpTr := NewSFTPTransport(t.sshClient)
	res, err := DownloadTree(ctx, staging, lp, progress, DownloadTreeOps{
		List:         sftpTr.List,
		DownloadFile: sftpTr.Download,
	})
	if err == nil {
		res.Transport = "Root 中转（SFTP/SCP）"
	}
	slog.Info("rootRelay tree download done", "src", rp, "dst", lp, "files", res.Files, "bytes", res.Bytes, "error", err)
	return res, err
}

// List lists directory contents via shell (su root or direct login user).
func (t *RootRelayTransport) List(ctx context.Context, remotePath string) ([]Entry, error) {
	p := normalizeRemotePath(remotePath)
	slog.Debug("rootRelay listing directory", "path", p)

	// Primary path: GNU find with -H (dereference target path if it is a symlink),
	// -mindepth 1 (exclude the directory itself so it never appears as a phantom child),
	// -maxdepth 1 (direct children only), and %Y (dereferenced single-char file type:
	// d/f/l/N/...; NOT %F which is filesystem type like ext4/xfs).
	cmd := fmt.Sprintf(
		`find -H %s -mindepth 1 -maxdepth 1 -printf '%%Y\t%%s\t%%T@\t%%u\t%%g\t%%f\n' 2>/dev/null`,
		shellSingleQuote(p),
	)
	output, findErr := t.runAsRoot(ctx, cmd)
	if findErr == nil {
		if strings.TrimSpace(output) == "" {
			// Command succeeded with empty output: valid empty directory.
			return []Entry{}, nil
		}
		if entries := parseFindOutput(output); entries != nil {
			for i := range entries {
				if entries[i].Path == "" {
					entries[i].Path = joinRemote(p, entries[i].Name)
				}
			}
			return entries, nil
		}
	} else {
		// Propagate auth/network/cancel errors immediately without masking them behind ls fallback.
		if ctx.Err() != nil {
			return nil, findErr
		}
		if te, ok := findErr.(*TransferError); ok && (te.Code == ErrorCodeAuthFailed || te.Code == ErrorCodeNetwork) {
			return nil, findErr
		}
	}

	// Fallback for non-GNU find (e.g. BusyBox/BSD):
	// 1) Try `ls -laL --time-style=long-iso` first so symlinks to directories resolve as `d`;
	// 2) Fall back to `ls -laH --time-style=long-iso` (handles directories containing broken symlinks);
	// 3) Fall back to POSIX `ls -laH` when `--time-style` is unsupported.
	lsCandidates := []string{
		fmt.Sprintf(`ls -laL --time-style=long-iso %s 2>/dev/null`, shellSingleQuote(p)),
		fmt.Sprintf(`ls -laH --time-style=long-iso %s 2>/dev/null`, shellSingleQuote(p)),
		fmt.Sprintf(`ls -laH %s`, shellSingleQuote(p)),
	}
	var (
		lsOutput string
		err      error
	)
	for _, lsCmd := range lsCandidates {
		lsOutput, err = t.runAsRoot(ctx, lsCmd)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, err
		}
		if te, ok := err.(*TransferError); ok && (te.Code == ErrorCodeAuthFailed || te.Code == ErrorCodeNetwork) {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	return parseLsOutput(lsOutput, p)
}

// Stat gets file metadata via shell. Uses stat -L to follow symlinks,
// falling back to non-dereferencing stat for dangling symlinks.
func (t *RootRelayTransport) Stat(ctx context.Context, remotePath string) (Entry, error) {
	p := normalizeRemotePath(remotePath)

	cmd := fmt.Sprintf(
		"stat -L -c '%%F\t%%s\t%%Y\t%%U\t%%G' %s 2>/dev/null || stat -c '%%F\t%%s\t%%Y\t%%U\t%%G' %s",
		shellSingleQuote(p),
		shellSingleQuote(p),
	)
	output, err := t.runAsRoot(ctx, cmd)
	if err != nil {
		return Entry{}, err
	}

	return parseStatOutput(output, p)
}

// Mkdir creates a directory via su.
func (t *RootRelayTransport) Mkdir(ctx context.Context, remotePath string) error {
	p := normalizeRemotePath(remotePath)
	_, err := t.runAsRoot(ctx, "mkdir -p "+shellSingleQuote(p))
	return err
}

// Remove removes a file or directory via su.
func (t *RootRelayTransport) Remove(ctx context.Context, remotePath string, recursive bool) error {
	p := normalizeRemotePath(remotePath)
	cmd := "rm "
	if recursive {
		cmd += "-rf "
	} else {
		cmd += "-f "
	}
	cmd += shellSingleQuote(p)
	_, err := t.runAsRoot(ctx, cmd)
	return err
}

// Rename renames a file or directory via su.
func (t *RootRelayTransport) Rename(ctx context.Context, oldPath, newPath string) error {
	cmd := fmt.Sprintf("mv %s %s",
		shellSingleQuote(normalizeRemotePath(oldPath)),
		shellSingleQuote(normalizeRemotePath(newPath)),
	)
	_, err := t.runAsRoot(ctx, cmd)
	return err
}

// ReadFile reads a remote file's content via base64 encoding through su.
func (t *RootRelayTransport) ReadFile(ctx context.Context, remotePath string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}
	p := normalizeRemotePath(remotePath)
	slog.Debug("rootRelay reading file", "path", p, "maxBytes", maxBytes)

	// Use base64 encoding to safely transfer content
	cmd := fmt.Sprintf("base64 %s | head -c %d", shellSingleQuote(p), maxBytes*2)
	output, err := t.runAsRoot(ctx, cmd)
	if err != nil {
		return nil, err
	}

	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(output))
	if err != nil {
		return nil, &TransferError{Code: ErrorCodeUnknown, Message: fmt.Sprintf("base64 解码失败: %s", err)}
	}

	if int64(len(decoded)) > maxBytes {
		return nil, &TransferError{Code: ErrorCodeNotSupported, Message: "文件过大，暂不支持直接编辑"}
	}

	return decoded, nil
}

// WriteFile writes content to a remote file via base64 decoding through su.
func (t *RootRelayTransport) WriteFile(ctx context.Context, remotePath string, content []byte) error {
	p := normalizeRemotePath(remotePath)
	slog.Debug("rootRelay writing file", "path", p, "bytes", len(content))
	encoded := base64.StdEncoding.EncodeToString(content)

	// Write base64 content and decode on remote
	cmd := fmt.Sprintf("echo '%s' | base64 -d > %s", encoded, shellSingleQuote(p))
	_, err := t.runAsRoot(ctx, cmd)
	return err
}

// --- Internal helper functions ---

// waitForOutput reads from stdout until one of the expected strings is found
// or timeout. 单次 Read 必须可被打断：对端沉默（受限 CLI 认证失败后不再
// 回显）时，同步 Read 会无视 deadline 永久挂起——超时后放弃本次读取，
// 挂着的 Read 随调用方的 session.Close() 一起消亡（所有错误路径都会关会话）。
func waitForOutput(stdout io.Reader, expected []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 4096)
	accumulated := ""

	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		readCh := make(chan struct{})
		var (
			n   int
			err error
		)
		go func() {
			n, err = stdout.Read(buf)
			close(readCh)
		}()
		select {
		case <-readCh:
			if n > 0 {
				accumulated += string(buf[:n])
				for _, exp := range expected {
					if strings.Contains(accumulated, exp) {
						return nil
					}
				}
			}
			if err != nil {
				return fmt.Errorf("read error: %v, got: %q", err, accumulated)
			}
		case <-time.After(remaining):
			return fmt.Errorf("timeout waiting for %v, got: %q", expected, accumulated)
		}
	}

	return fmt.Errorf("timeout waiting for %v, got: %q", expected, accumulated)
}

// readUntilMarker reads output until RELAY_OK or RELAY_FAIL marker is found.
// Supports context cancellation — if ctx is done, returns ctx.Err() immediately.
func readUntilMarker(ctx context.Context, stdout io.Reader, okMarker, failMarker string, timeout time.Duration) (*relayOutput, error) {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 8192)
	accumulated := ""

	type readResult struct {
		n   int
		err error
	}

	for time.Now().Before(deadline) {
		// Check context cancellation
		select {
		case <-ctx.Done():
			return nil, &TransferError{Code: ErrorCodeNetwork, Message: "操作已取消"}
		default:
		}

		// Read in a goroutine so we can select on ctx.Done()
		readCh := make(chan readResult, 1)
		go func() {
			n, err := stdout.Read(buf)
			readCh <- readResult{n, err}
		}()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}

		select {
		case <-ctx.Done():
			return nil, &TransferError{Code: ErrorCodeNetwork, Message: "操作已取消"}
		case result := <-readCh:
			if result.n > 0 {
				accumulated += string(buf[:result.n])
			}

			if strings.Contains(accumulated, okMarker) {
				raw := extractMarked(accumulated, okMarker)
				return &relayOutput{raw: raw, failed: false}, nil
			}
			if strings.Contains(accumulated, failMarker) {
				raw := extractMarked(accumulated, failMarker)
				return &relayOutput{raw: raw, failed: true}, nil
			}
		}
	}

	return nil, &TransferError{Code: ErrorCodeNetwork, Message: "等待命令执行结果超时"}
}

// extractMarked 截取 START 标记之后、endMarker 之前的命令输出。
//
// 旧实现"丢弃标记前的第一行（假定是命令回显）"有两个缺陷：ECHO 关闭时
// 丢掉的是真实输出的第一行（单行命令如 stat/base64 直接丢空）；提示符
// 残留（如 "# "）无换行地与输出首行粘连，同样污染解析。改为以 START
// 标记定界：登录提示符、su 报错、命令回显全部挡在标记之前，标记之后
// 即为纯净输出。未见 START 时退化为截取 endMarker 之前的内容。
func extractMarked(output, endMarker string) string {
	body := output
	if startIdx := strings.Index(output, rootRelayStart); startIdx >= 0 {
		body = output[startIdx+len(rootRelayStart):]
	}
	if endIdx := strings.Index(body, endMarker); endIdx >= 0 {
		body = body[:endIdx]
	}
	return strings.TrimSpace(strings.ReplaceAll(body, "\r", ""))
}

// parseFindFileType strictly validates GNU find -printf '%Y' / '%y' file type codes.
// Rejecting unknown tokens (such as filesystem types like "ext4"/"xfs" from %F) prevents
// silently classifying every directory as a regular file.
func parseFindFileType(token string) (isDir bool, ok bool) {
	switch token {
	case "d":
		return true, true
	case "f", "l", "b", "c", "p", "s", "N", "L", "U", "?":
		return false, true
	default:
		return false, false
	}
}

// parseFindOutput parses GNU find -printf '%Y\t%s\t%T@\t%u\t%g\t%f\n' output.
// Returns nil if the output does not strictly conform to the expected format so callers can fall back.
func parseFindOutput(output string) []Entry {
	trimmed := strings.Trim(output, "\r\n")
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")

	entries := make([]Entry, 0, len(lines))
	hasValid := false

	for _, line := range lines {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 6)
		if len(parts) != 6 && len(parts) != 4 {
			// Not find output format, return nil to trigger ls fallback
			return nil
		}

		isDir, typeOK := parseFindFileType(parts[0])
		if !typeOK {
			return nil
		}

		size, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil
		}
		// %T@ returns epoch seconds with fractional part (e.g. "1712345678.123456789")
		// Take only the integer part before the dot
		modTimeStr := parts[2]
		if dotIdx := strings.Index(modTimeStr, "."); dotIdx >= 0 {
			modTimeStr = modTimeStr[:dotIdx]
		}
		modTimeSec, err := strconv.ParseInt(modTimeStr, 10, 64)
		if err != nil {
			return nil
		}

		nameIndex := 3
		if len(parts) == 6 {
			nameIndex = 5
		}
		name := parts[nameIndex]
		hasValid = true
		if name == "" || name == "." || name == ".." {
			continue
		}

		var mode uint32
		if isDir {
			mode = 0040755
		} else {
			mode = 0100644
		}

		entry := Entry{
			Name:    name,
			IsDir:   isDir,
			Size:    size,
			Mode:    mode,
			ModTime: time.Unix(modTimeSec, 0),
		}
		if len(parts) == 6 {
			entry.Owner = parts[3]
			entry.Group = parts[4]
		}
		entries = append(entries, entry)
	}

	if !hasValid {
		return nil
	}
	return entries
}

// parseLsOutput parses both GNU `ls -la --time-style=long-iso` and POSIX `ls -la` output.
// GNU long-iso: perms links owner group size YYYY-MM-DD HH:MM name [-> target]
// POSIX ls:     perms links owner group size Mon DD HH:MM|YYYY name [-> target]
func parseLsOutput(output, parentPath string) ([]Entry, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	entries := make([]Entry, 0, len(lines))

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "total") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}

		perms := fields[0]
		if len(perms) == 0 {
			continue
		}
		isDir := perms[0] == 'd'
		isSymlink := perms[0] == 'l'

		size, _ := strconv.ParseInt(fields[4], 10, 64)

		var (
			modTime time.Time
			name    string
		)
		// Detect GNU long-iso (fields[5] = YYYY-MM-DD, fields[6] = HH:MM) vs POSIX (fields[5..7] = Mon DD HH:MM|YYYY)
		if t, err := time.Parse("2006-01-02T15:04", fields[5]+"T"+fields[6]); err == nil {
			modTime = t
			name = strings.Join(fields[7:], " ")
		} else if len(fields) >= 9 {
			if t, err := time.Parse("Jan 2 2006", fields[5]+" "+fields[6]+" "+fields[7]); err == nil {
				modTime = t
			} else if t, err := time.Parse("Jan 2 15:04", fields[5]+" "+fields[6]+" "+fields[7]); err == nil {
				modTime = t.AddDate(time.Now().Year(), 0, 0)
			}
			name = strings.Join(fields[8:], " ")
		} else {
			continue
		}

		if isSymlink {
			if arrowIdx := strings.Index(name, " -> "); arrowIdx >= 0 {
				name = name[:arrowIdx]
			}
		}
		if name == "" || name == "." || name == ".." {
			continue
		}

		var mode uint32
		if isDir {
			mode = 0040755
		} else {
			mode = 0100644
		}

		entryPath := joinRemote(parentPath, name)
		entries = append(entries, Entry{
			Path:    entryPath,
			Name:    name,
			IsDir:   isDir,
			Size:    size,
			Mode:    mode,
			ModTime: modTime,
			Owner:   fields[2],
			Group:   fields[3],
		})
	}

	return entries, nil
}

// parseStatOutput parses stat -c '%F\t%s\t%Y' output.
func parseStatOutput(output, filePath string) (Entry, error) {
	parts := strings.SplitN(strings.TrimSpace(output), "\t", 5)
	if len(parts) != 5 && len(parts) != 3 {
		return Entry{}, &TransferError{Code: ErrorCodeNotFound, Message: "stat 解析失败: " + output}
	}

	size, _ := strconv.ParseInt(parts[1], 10, 64)
	modTimeSec, _ := strconv.ParseInt(parts[2], 10, 64)
	isDir := parts[0] == "directory"

	var mode uint32
	if isDir {
		mode = 0040755
	} else {
		mode = 0100644
	}

	entry := Entry{
		Path:    filePath,
		Name:    path.Base(filePath),
		IsDir:   isDir,
		Size:    size,
		Mode:    mode,
		ModTime: time.Unix(modTimeSec, 0),
	}
	if len(parts) == 5 {
		entry.Owner = parts[3]
		entry.Group = parts[4]
	}
	return entry, nil
}
