package ops

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"opscopilot/pkg/core/security"
	"opscopilot/pkg/remote"
)

// ensureSFTP 确保连接有可用的 SFTP 客户端
// 首次调用时尝试创建，成功则缓存，失败则标记不可用
//
// SFTP 是 SSH 专属能力:通过 remote.SFTPCapable 类型断言查询。
// telnet 等协议不实现该接口,断言失败即标记不可用(缓存结果,
// 后续调用直接返回"不支持",不再重复尝试)。
func (m *Manager) ensureSFTP(conn *Connection) (*sftp.Client, error) {
	conn.sftpMu.Lock()
	defer conn.sftpMu.Unlock()

	if conn.sftpClient != nil {
		return conn.sftpClient, nil
	}
	if conn.sftpTested && !conn.sftpAvailable {
		return nil, fmt.Errorf("该服务器不支持 SFTP 文件传输")
	}

	// 类型断言查询 SFTP 能力。SSH 实现了 SFTPCapable;telnet 未实现。
	sftpConn, ok := conn.Conn.(remote.SFTPCapable)
	if !ok {
		conn.sftpTested = true
		conn.sftpAvailable = false
		return nil, fmt.Errorf("当前协议(非 SSH)不支持 SFTP 文件传输")
	}

	client, err := sftpConn.SFTPClient()
	if err != nil {
		conn.sftpTested = true
		conn.sftpAvailable = false
		slog.Warn("sftp not available", "name", conn.Name, "error", err)
		return nil, fmt.Errorf("该服务器不支持 SFTP 文件传输: %w", err)
	}

	conn.sftpClient = client
	conn.sftpTested = true
	conn.sftpAvailable = true
	slog.Debug("SFTP client established", "name", conn.Name)
	return client, nil
}

// closeSFTP 关闭连接的 SFTP 客户端（线程安全）
func closeSFTP(conn *Connection) {
	conn.sftpMu.Lock()
	defer conn.sftpMu.Unlock()

	if conn.sftpClient != nil {
		conn.sftpClient.Close()
		conn.sftpClient = nil
	}
}

// DownloadOptions 下载选项
type DownloadOptions struct {
	LocalPath string // 本地落地路径
	MaxBytes  int    // 最大下载字节数，默认 10MB
	// Progress 可选进度回调：done 为已传输字节数，total 为文件总大小。
	// 由内核按拷贝节流触发（约每 128KB 一次），可为 nil。
	Progress func(done, total int64)
	// Context 可选取消信号：取消后拷贝尽快中止并返回错误。nil 等价 Background。
	Context context.Context
}

// DownloadResult 下载结果
type DownloadResult struct {
	Success bool           `json:"success"`
	Meta    map[string]any `json:"meta"`
}

// Download 从远程服务器下载文件到本地
// 安全闸门内置：文件路径和大小必须通过 file_access 校验。
func (m *Manager) Download(serverName, remotePath string, opts DownloadOptions) (*DownloadResult, error) {
	if serverName == "" {
		return nil, fmt.Errorf("缺少 server 参数")
	}
	if remotePath == "" {
		return nil, fmt.Errorf("缺少 remote_path 参数")
	}
	localPath := opts.LocalPath
	if localPath == "" {
		return nil, fmt.Errorf("缺少 local_path 参数")
	}
	maxBytes := 10 * 1024 * 1024 // 默认 10MB
	if opts.MaxBytes > 0 {
		maxBytes = opts.MaxBytes
	}

	m.mu.RLock()
	conn, exists := m.connections[serverName]
	m.mu.RUnlock()

	// 若尚未连接，则自动连接（惰性）
	if !exists {
		if _, err := m.Connect(serverName); err != nil {
			return nil, err
		}
		m.mu.RLock()
		conn, exists = m.connections[serverName]
		m.mu.RUnlock()
		if !exists {
			return nil, fmt.Errorf("服务器 '%s' 连接后仍不可用", serverName)
		}
	}

	// === 安全闸门：文件访问校验（不可绕过）===
	if err := m.fileChecker.Reload(); err != nil {
		return nil, fmt.Errorf("加载文件访问配置失败: %w", err)
	}
	checkResult := m.fileChecker.CheckRead(remotePath, localPath, conn.Host, 0)
	if !checkResult.Allowed {
		m.observe("cli_policy_" + checkResult.Code)
		return nil, fmt.Errorf("%s", checkResult.Reason)
	}

	sftpClient, err := m.ensureSFTP(conn)
	if err != nil {
		return nil, err
	}

	stat, err := sftpClient.Stat(remotePath)
	if err != nil {
		return nil, fmt.Errorf("无法获取远程文件信息: %w", err)
	}
	if stat.IsDir() {
		return nil, fmt.Errorf("远程路径 %s 是目录，不支持下载目录", remotePath)
	}

	fileSize := stat.Size()

	checkResult = m.fileChecker.CheckRead(remotePath, localPath, conn.Host, fileSize)
	if !checkResult.Allowed {
		m.observe("cli_policy_" + checkResult.Code)
		return nil, fmt.Errorf("%s", checkResult.Reason)
	}

	// 覆盖 maxBytes（如果配置中更小）
	cfg := m.fileChecker.GetConfig()
	for _, policy := range cfg.Policies {
		if security.MatchesIPRange(conn.Host, policy.IPRanges) {
			if policy.MaxReadBytes > 0 && policy.MaxReadBytes < maxBytes {
				maxBytes = policy.MaxReadBytes
			}
			break
		}
	}

	if fileSize > int64(maxBytes) {
		return nil, fmt.Errorf("文件大小 %d 字节超过限制 %d 字节", fileSize, maxBytes)
	}

	// 创建本地目录
	localDir := filepath.Dir(localPath)
	if localDir != "." && localDir != "" {
		if err := os.MkdirAll(localDir, 0755); err != nil {
			return nil, fmt.Errorf("创建本地目录失败: %w", err)
		}
	}

	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		return nil, fmt.Errorf("打开远程文件失败: %w", err)
	}
	defer remoteFile.Close()

	localFile, err := os.Create(localPath)
	if err != nil {
		return nil, fmt.Errorf("创建本地文件失败: %w", err)
	}
	defer localFile.Close()

	written, err := copyWithLimit(downloadContext(opts.Context), localFile, remoteFile, fileSize, int64(maxBytes), opts.Progress)
	if err != nil {
		os.Remove(localPath)
		return nil, fmt.Errorf("下载文件失败: %w", err)
	}

	conn.LastActive.Store(time.Now().UnixNano())

	slog.Info("file downloaded", "server", serverName, "remote", remotePath, "local", localPath, "bytes", written)

	return &DownloadResult{
		Success: true,
		Meta: map[string]any{
			"server":          serverName,
			"remote_path":     remotePath,
			"local_path":      localPath,
			"size":            written,
			"remote_mode":     fmt.Sprintf("%04o", stat.Mode().Perm()),
			"remote_mod_time": stat.ModTime().Format(time.RFC3339),
		},
	}, nil
}

// UploadOptions 上传选项
type UploadOptions struct {
	LocalPath string // 本地源文件路径
	Backup    bool   // 覆盖前自动备份远程文件，默认 true
	Mkdir     bool   // 自动创建远程目标目录，默认 false
	// Progress 可选进度回调：done 为已传输字节数，total 为文件总大小。
	// 由内核按拷贝节流触发（约每 128KB 一次），可为 nil。
	Progress func(done, total int64)
	// Context 可选取消信号：取消后拷贝尽快中止并返回错误。nil 等价 Background。
	Context context.Context
}

// UploadResult 上传结果
type UploadResult struct {
	Success bool           `json:"success"`
	Meta    map[string]any `json:"meta"`
}

// Upload 从本地上传文件到远程服务器
// 安全闸门内置：文件路径和大小必须通过 file_access 校验。
func (m *Manager) Upload(serverName, remotePath string, opts UploadOptions) (*UploadResult, error) {
	if serverName == "" {
		return nil, fmt.Errorf("缺少 server 参数")
	}
	localPath := opts.LocalPath
	if localPath == "" {
		return nil, fmt.Errorf("缺少 local_path 参数")
	}
	if remotePath == "" {
		return nil, fmt.Errorf("缺少 remote_path 参数")
	}
	// 备份开关：由调用方显式控制（CLI flag 默认 true）
	backup := opts.Backup

	m.mu.RLock()
	conn, exists := m.connections[serverName]
	m.mu.RUnlock()

	// 若尚未连接，则自动连接（惰性）
	if !exists {
		if _, err := m.Connect(serverName); err != nil {
			return nil, err
		}
		m.mu.RLock()
		conn, exists = m.connections[serverName]
		m.mu.RUnlock()
		if !exists {
			return nil, fmt.Errorf("服务器 '%s' 连接后仍不可用", serverName)
		}
	}

	// === 安全闸门：文件访问校验（不可绕过）===
	if err := m.fileChecker.Reload(); err != nil {
		return nil, fmt.Errorf("加载文件访问配置失败: %w", err)
	}
	checkResult := m.fileChecker.CheckWrite(remotePath, localPath, conn.Host, 0)
	if !checkResult.Allowed {
		m.observe("cli_policy_" + checkResult.Code)
		return nil, fmt.Errorf("%s", checkResult.Reason)
	}

	localInfo, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("本地文件不存在: %w", err)
	}
	if localInfo.IsDir() {
		return nil, fmt.Errorf("本地路径 %s 是目录，不支持上传目录", localPath)
	}
	fileSize := localInfo.Size()

	checkResult = m.fileChecker.CheckWrite(remotePath, localPath, conn.Host, fileSize)
	if !checkResult.Allowed {
		m.observe("cli_policy_" + checkResult.Code)
		return nil, fmt.Errorf("%s", checkResult.Reason)
	}

	sftpClient, err := m.ensureSFTP(conn)
	if err != nil {
		return nil, err
	}

	// 备份远程文件（如果存在且 backup=true）
	backupPath := ""
	backupCreated := false
	if backup {
		if remoteStat, err := sftpClient.Stat(remotePath); err == nil && !remoteStat.IsDir() {
			backupPath = remotePath + ".bak." + time.Now().Format("20060102-150405")
			if err := sftpBackupFile(sftpClient, remotePath, backupPath); err != nil {
				return nil, fmt.Errorf("备份远程文件失败: %w", err)
			}
			backupCreated = true
			slog.Debug("remote file backed up", "src", remotePath, "dst", backupPath)
		}
	}

	// 创建远程目录
	if opts.Mkdir {
		remoteDir := remotePath
		if idx := strings.LastIndex(remotePath, "/"); idx > 0 {
			remoteDir = remotePath[:idx]
		}
		if err := sftpClient.MkdirAll(remoteDir); err != nil {
			return nil, fmt.Errorf("创建远程目录失败: %w", err)
		}
	}

	localFile, err := os.Open(localPath)
	if err != nil {
		return nil, fmt.Errorf("打开本地文件失败: %w", err)
	}
	defer localFile.Close()

	remoteFile, err := sftpClient.Create(remotePath)
	if err != nil {
		return nil, fmt.Errorf("创建远程文件失败: %w", err)
	}
	defer remoteFile.Close()

	written, err := copyWithProgress(downloadContext(opts.Context), remoteFile, localFile, fileSize, opts.Progress)
	if err != nil {
		return nil, fmt.Errorf("上传文件失败: %w", err)
	}

	conn.LastActive.Store(time.Now().UnixNano())

	slog.Info("file uploaded", "local", localPath, "server", serverName, "remote", remotePath, "bytes", written)

	return &UploadResult{
		Success: true,
		Meta: map[string]any{
			"server":         serverName,
			"local_path":     localPath,
			"remote_path":    remotePath,
			"bytes_written":  written,
			"backup_path":    backupPath,
			"backup_created": backupCreated,
		},
	}, nil
}

// sftpBackupFile 通过 SFTP 备份远程文件
func sftpBackupFile(client *sftp.Client, src string, dst string) error {
	srcFile, err := client.Open(src)
	if err != nil {
		return fmt.Errorf("打开源文件失败: %w", err)
	}
	defer srcFile.Close()

	dstFile, err := client.Create(dst)
	if err != nil {
		return fmt.Errorf("创建备份文件失败: %w", err)
	}
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	return err
}

type concurrentReaderFrom interface {
	ReadFromWithConcurrency(r io.Reader, concurrency int) (int64, error)
}

type opsProgressReader struct {
	ctx      context.Context
	r        io.Reader
	total    int64
	done     int64
	last     int64
	progress func(done, total int64)
}

func (pr *opsProgressReader) Read(p []byte) (int, error) {
	if err := pr.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.done += int64(n)
		if pr.progress != nil && pr.done-pr.last >= 128*1024 {
			pr.progress(pr.done, pr.total)
			pr.last = pr.done
		}
	}
	return n, err
}

type opsProgressWriter struct {
	ctx      context.Context
	w        io.Writer
	total    int64
	limit    int64 // > 0 时强制限制最大写入字节数
	done     int64
	last     int64
	progress func(done, total int64)
}

func (pw *opsProgressWriter) Write(p []byte) (int, error) {
	if err := pw.ctx.Err(); err != nil {
		return 0, err
	}
	chunk := p
	truncated := false
	if pw.limit > 0 && pw.done+int64(len(chunk)) > pw.limit {
		remain := pw.limit - pw.done
		if remain <= 0 {
			return 0, fmt.Errorf("文件下载超过限制 %d 字节", pw.limit)
		}
		chunk = chunk[:remain]
		truncated = true
	}
	n, err := pw.w.Write(chunk)
	if n > 0 {
		pw.done += int64(n)
		if pw.progress != nil && pw.done-pw.last >= 128*1024 {
			pw.progress(pw.done, pw.total)
			pw.last = pw.done
		}
	}
	if err != nil {
		return n, err
	}
	if truncated {
		return n, fmt.Errorf("文件下载超过限制 %d 字节", pw.limit)
	}
	return n, nil
}

// copyWithProgress 带取消与进度回调的拷贝：优先复用 SFTP 的 ReadFromWithConcurrency / WriteTo
// 并发流水线，进度按字节步进节流（约每 128KB 一次），拷贝正常结束后补发一次终值。
func copyWithProgress(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	return copyWithLimit(ctx, dst, src, total, 0, progress)
}

func copyWithLimit(ctx context.Context, dst io.Writer, src io.Reader, total, limit int64, progress func(done, total int64)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if limit == 0 {
		if rf, ok := dst.(concurrentReaderFrom); ok {
			pr := &opsProgressReader{ctx: ctx, r: src, total: total, progress: progress}
			n, err := rf.ReadFromWithConcurrency(pr, 0)
			if err != nil {
				return n, err
			}
			if progress != nil {
				progress(n, total)
			}
			return n, nil
		}
	}
	if wt, ok := src.(io.WriterTo); ok {
		pw := &opsProgressWriter{ctx: ctx, w: dst, total: total, limit: limit, progress: progress}
		n, err := wt.WriteTo(pw)
		if err != nil {
			return n, err
		}
		if progress != nil {
			progress(n, total)
		}
		return n, nil
	}
	buf := make([]byte, 256*1024)
	var done, last int64
	if limit > 0 {
		src = io.LimitReader(src, limit)
	}
	for {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return done, writeErr
			}
			done += int64(n)
			if progress != nil && done-last >= 128*1024 {
				progress(done, total)
				last = done
			}
		}
		if readErr == io.EOF {
			if progress != nil {
				progress(done, total)
			}
			return done, nil
		}
		if readErr != nil {
			return done, readErr
		}
	}
}

// downloadContext 归一化调用方传入的取消信号。
func downloadContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
