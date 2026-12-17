package filetransfer

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type testSSHServerOptions struct {
	RootDir    string
	EnableSFTP bool
	EnableSCP  bool
	// SilentSFTP 模拟"接受 sftp subsystem 请求但从不响应 SFTP 协议"的设备
	// (网络设备/嵌入式 sshd 等)：无超时的 sftp.NewClient 握手会在其上永久
	// 阻塞，即 Issue #64 的卡死源。用于回归验证有界握手。
	SilentSFTP bool
	// SystemShell runs actual POSIX commands for the Linux compatibility tests.
	// It is never enabled by production code or the ordinary protocol fixtures.
	SystemShell          bool
	EchoShellInput       bool
	SystemPTY            bool
	ShellLifetimeSeconds int
	BlockedPTY           chan struct{} // signal receipt without replying until channel closes
}

type testSSHServer struct {
	t      *testing.T
	ln     net.Listener
	cfg    *ssh.ServerConfig
	opts   testSSHServerOptions
	wg     sync.WaitGroup
	closed chan struct{}
}

func newTestSSHServer(t *testing.T, opts testSSHServerOptions) *testSSHServer {
	t.Helper()

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "u" && string(pass) == "p" {
				return nil, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s := &testSSHServer{
		t:      t,
		ln:     ln,
		cfg:    cfg,
		opts:   opts,
		closed: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.serve()
	return s
}

func (s *testSSHServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *testSSHServer) ClientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            "u",
		Auth:            []ssh.AuthMethod{ssh.Password("p")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}
}

func (s *testSSHServer) Close() {
	_ = s.ln.Close()
	close(s.closed)
	s.wg.Wait()
}

func (s *testSSHServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
				return
			}
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleConn(c)
		}(conn)
	}
}

func (s *testSSHServer) handleConn(nc net.Conn) {
	defer nc.Close()

	sc, chans, reqs, err := ssh.NewServerConn(nc, s.cfg)
	if err != nil {
		return
	}
	defer sc.Close()

	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, requests, err := newChannel.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func(ch ssh.Channel, in <-chan *ssh.Request) {
			defer s.wg.Done()
			defer ch.Close()
			s.handleSession(ch, in)
		}(ch, requests)
	}
}

func (s *testSSHServer) handleSession(ch ssh.Channel, requests <-chan *ssh.Request) {
	for req := range requests {
		switch req.Type {
		case "subsystem":
			var payload struct {
				Name string
			}
			_ = ssh.Unmarshal(req.Payload, &payload)
			if payload.Name == "sftp" && s.opts.EnableSFTP {
				_ = req.Reply(true, nil)
				srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.opts.RootDir))
				if err != nil {
					return
				}
				_ = srv.Serve()
				return
			}
			if payload.Name == "sftp" && s.opts.SilentSFTP {
				// 接受 subsystem 请求后装死：不回任何 SFTP 协议字节，
				// 也不关闭通道，直到服务关闭。
				_ = req.Reply(true, nil)
				<-s.closed
				return
			}
			_ = req.Reply(false, nil)
			return
		case "exec":
			var payload struct {
				Command string
			}
			_ = ssh.Unmarshal(req.Payload, &payload)
			cmd := strings.TrimSpace(payload.Command)

			if s.opts.EnableSCP && strings.HasPrefix(cmd, "scp -t ") {
				_ = req.Reply(true, nil)
				scpSink(ch, s.opts.RootDir, strings.TrimSpace(strings.TrimPrefix(cmd, "scp -t ")))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
				return
			}
			if s.opts.EnableSCP && strings.HasPrefix(cmd, "scp -f ") {
				_ = req.Reply(true, nil)
				scpSource(ch, s.opts.RootDir, strings.TrimSpace(strings.TrimPrefix(cmd, "scp -f ")))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
				return
			}

			if s.opts.EnableSCP && strings.Contains(cmd, "command -v scp") {
				_ = req.Reply(true, nil)
				_, _ = ch.Write([]byte("1\n"))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
				return
			}

			if strings.HasPrefix(cmd, "find ") || strings.HasPrefix(cmd, "ls ") || strings.HasPrefix(cmd, "stat ") {
				_ = req.Reply(true, nil)
				if out := shellExec(cmd); out != "" {
					_, _ = ch.Write([]byte(out + "\n"))
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
				return
			}

			_ = req.Reply(true, nil)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 127}))
			return
		case "pty-req", "shell":
			if req.Type == "pty-req" && s.opts.BlockedPTY != nil {
				close(s.opts.BlockedPTY)
				_, _ = io.Copy(io.Discard, ch)
				return
			}
			// RootRelayTransport 的 shell 会话（PTY + Shell 请求）。
			// 对所有写进 stdin 的命令统一回 OK 标记；特定命令输出可控
			// 的内容（见 shellExec），供 List/Stat 的 find/ls 解析测试用。
			_ = req.Reply(true, nil)
			if req.Type == "shell" {
				if s.opts.SystemShell {
					cmd := exec.Command("/bin/sh")
					if s.opts.SystemPTY {
						lifetime := s.opts.ShellLifetimeSeconds
						if lifetime <= 0 {
							lifetime = 20
						}
						cmd = exec.Command("timeout", strconv.Itoa(lifetime), "script", "-q", "-c", "/bin/sh", "/dev/null")
						cmd.Env = append(os.Environ(), "PS1=", "PS2=", "TERM=dumb")
					}
					cmd.Dir = s.opts.RootDir
					cmd.Stdin = ch
					if s.opts.EchoShellInput {
						cmd.Stdin = &echoShellReader{r: ch, w: ch}
					}
					input := &trackedShellInput{r: cmd.Stdin, ended: make(chan struct{})}
					cmd.Stdin = input
					cmd.Stdout = ch
					cmd.Stderr = ch.Stderr()
					if err := cmd.Start(); err != nil {
						return
					}
					finished := make(chan struct{})
					go func() {
						select {
						case <-input.ended:
							_ = cmd.Process.Kill()
						case <-finished:
						}
					}()
					_ = cmd.Wait()
					close(finished)
					return
				}
				s.shellSession(ch)
				return
			}
		default:
			_ = req.Reply(false, nil)
		}
	}
}

type echoShellReader struct {
	r io.Reader
	w io.Writer
}

type trackedShellInput struct {
	r     io.Reader
	ended chan struct{}
	once  sync.Once
}

func (r *trackedShellInput) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil {
		r.once.Do(func() { close(r.ended) })
	}
	return n, err
}

func (e *echoShellReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if n > 0 {
		if _, writeErr := e.w.Write(p[:n]); writeErr != nil {
			return n, writeErr
		}
	}
	return n, err
}

// shellExec 模拟一个极简 shell：按命令内容给出可控输出（不带尾部换行）。
func shellExec(line string) string {
	switch {
	case strings.Contains(line, "id -u"):
		// 非零 UID：模拟 su 提权失败回落登录用户（verifyRootUID 必须拒绝）
		return "1000"
	case strings.Contains(line, "find ") && strings.Contains(line, "-printf"):
		// 严格模拟真实 GNU find 行为：
		// - 若误用 %F（文件系统类型），返回真实 ext4，暴露静默把目录标成文件的 bug；
		// - 若漏掉 -mindepth 1，首行会包含目标目录自身（如 preset），暴露幽灵目录 bug；
		// - 正确使用 -H -mindepth 1 -maxdepth 1 -printf '%Y\t...' 时返回真实单字符类型。
		if strings.Contains(line, "%F") {
			return "ext4\t4096\t1700000000.000000000\tu\tu\tdata\next4\t12\t1700000001.000000000\tu\tu\thello.txt"
		}
		if !strings.Contains(line, "-mindepth 1") {
			return "d\t4096\t1700000000.000000000\tu\tu\tdata\nd\t4096\t1700000000.000000000\tu\tu\tsubdir\nf\t12\t1700000001.000000000\tu\tu\thello.txt"
		}
		if strings.Contains(line, "'/empty'") {
			return ""
		}
		return "d\t4096\t1700000000.000000000\tu\tu\tsubdir\nf\t12\t1700000001.000000000\tu\tu\thello.txt"
	case strings.HasPrefix(line, "ls "):
		return "total 4\ndrwxr-xr-x 2 u u 4096 2026-03-28 10:30 .\ndrwxr-xr-x 2 u u 4096 2026-03-28 10:30 subdir\n-rw-r--r-- 1 u u 12 2026-03-28 10:30 hello.txt"
	case strings.HasPrefix(line, "stat "):
		// stat -L -c '%F\t%s\t%Y\t%U\t%G' 的输出：type\tsize\tmtime\towner\tgroup
		if strings.Contains(line, "'/data/subdir'") {
			return "directory\t4096\t1700000000\tu\tu"
		}
		return "regular file\t12\t1700000001\tu\tu"
	default:
		return ""
	}
}

// writeMarked 按标记协议回写：START 行 + 命令输出 + 终止标记行。
// 与 extractMarked 的定界约定一致：提示符等杂散字节挡在 START 之前。
func writeMarked(ch ssh.Channel, out string, ok bool) {
	end := "__RELAY_OK__"
	if !ok {
		end = "__RELAY_FAIL__"
	}
	_, _ = ch.Write([]byte("\r\n__RELAY_START__\r\n" + out + "\r\n" + end + "\r\n"))
}

func (s *testSSHServer) shellSession(ch ssh.Channel) {
	defer ch.Close()
	// 注意：客户端不再读初始提示符（START 标记定界），这里也不写。
	br := bufio.NewReader(ch)
	expectPassword := false // "su -" 之后的一行是密码（此处为空密码）
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		switch {
		case cmd == "su -":
			expectPassword = true
			// 客户端等待 "Password:" 提示（不带换行）
			_, _ = ch.Write([]byte("Password: "))
		case expectPassword:
			// 收到密码行：模拟认证失败，回落到登录用户提示符
			expectPassword = false
			_, _ = ch.Write([]byte("\r\nsu: Authentication failure\r\n$ "))
		default:
			writeMarked(ch, shellExec(shellExecBody(cmd)), true)
		}
	}
}

// shellExecBody 从标记化命令中剥离 START 前缀与 OK/FAIL 后缀，留下真实命令体。
func shellExecBody(cmd string) string {
	body := cmd
	if idx := strings.Index(body, `__RELAY""_START__; `); idx >= 0 {
		body = body[idx+len(`__RELAY""_START__; `):]
	}
	if idx := strings.Index(body, " && echo "); idx >= 0 {
		body = body[:idx]
	}
	return body
}

func scpSink(ch ssh.Channel, rootDir, target string) {
	br := bufio.NewReader(ch)
	bw := bufio.NewWriter(ch)

	writeAck := func() {
		_ = bw.WriteByte(0)
		_ = bw.Flush()
	}
	writeErr := func(msg string) {
		_, _ = bw.WriteString("\x01" + msg + "\n")
		_ = bw.Flush()
	}

	writeAck()

	// Real OpenSSH scp -t loops waiting for the next file header or EOF on stdin.
	// Do not exit after a single file until the client closes stdin.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return
			}
			writeErr("read header failed")
			return
		}
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "C") {
			writeErr("bad header")
			return
		}
		parts := strings.SplitN(line[1:], " ", 3)
		if len(parts) != 3 {
			writeErr("bad header parts")
			return
		}
		size, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			writeErr("bad size")
			return
		}
		name := parts[2]

		writeAck()

		b := make([]byte, size)
		if _, err := io.ReadFull(br, b); err != nil {
			writeErr("read data failed")
			return
		}
		_, _ = br.ReadByte()

		dstDir := strings.Trim(target, "'")
		if dstDir == "" {
			dstDir = "."
		}
		dst := filepath.Join(rootDir, filepath.FromSlash(dstDir), filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(dst), 0755)
		_ = os.WriteFile(dst, b, 0644)

		writeAck()
	}
}

func scpSource(ch ssh.Channel, rootDir, target string) {
	br := bufio.NewReader(ch)
	bw := bufio.NewWriter(ch)

	readAck := func() error {
		b, err := br.ReadByte()
		if err != nil {
			return err
		}
		if b == 0 {
			return nil
		}
		if b == 1 || b == 2 {
			msg, _ := br.ReadString('\n')
			return fmt.Errorf("%s", strings.TrimSpace(msg))
		}
		return fmt.Errorf("bad ack")
	}

	writeErr := func(msg string) {
		_, _ = bw.WriteString("\x01" + msg + "\n")
		_ = bw.Flush()
	}

	if err := readAck(); err != nil {
		return
	}

	p := strings.Trim(target, "'")
	src := filepath.Join(rootDir, filepath.FromSlash(p))
	b, err := os.ReadFile(src)
	if err != nil {
		writeErr("not found")
		return
	}
	name := filepath.Base(src)
	header := fmt.Sprintf("C0644 %d %s\n", len(b), name)
	_, _ = bw.WriteString(header)
	_ = bw.Flush()

	if err := readAck(); err != nil {
		return
	}

	_, _ = bw.Write(b)
	_ = bw.WriteByte(0)
	_ = bw.Flush()

	_ = readAck()
}

func writeTestFile(t *testing.T, root, p string, content []byte) {
	t.Helper()
	ap := filepath.Join(root, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(ap), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(ap, content, 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func readAll(r io.Reader) []byte {
	b, _ := io.ReadAll(r)
	return b
}

func equalBytes(a, b []byte) bool {
	return bytes.Equal(a, b)
}
