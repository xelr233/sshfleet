// Package sshtest 提供一个进程内的最小 SSH 服务器,仅用于测试。
//
// 它让 pool / exec / daemon 的测试不依赖开发机上真实的 sshd,也不依赖网络,
// 从而可以稳定地回归「连接复用」「断线重连」「channel 限流」等关键行为。
// 本包不是产品代码,不应被 cmd/ 或非测试代码导入。
package sshtest

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// User / Password 是测试服务器接受的固定凭据。
const (
	User     = "testuser"
	Password = "testpass"
)

// Server 是进程内 SSH 服务器。
type Server struct {
	ln   net.Listener
	cfg  *ssh.ServerConfig
	addr string

	// Root 是 SFTP 子系统的本地根目录(虚拟 "/"),为空则用当前工作目录。
	Root string
	// Throttle 非空时为 SFTP 写入注入限速(模拟慢机),见 throttle.go。
	Throttle *Throttle
	// TailInterval 是模拟 tail 流输出行的间隔;0 用 50ms。
	TailInterval time.Duration

	// ForwardBindHost 非空时,把 tcpip-forward 请求里的回环绑定地址改写为它。
	// 仅用于测试:同一台机器上模拟多台主机都能绑定相同端口(如 127.0.0.2)。
	ForwardBindHost string

	handshakes   atomic.Int64 // 成功完成的 SSH 握手次数(用于断言连接复用)
	active       atomic.Int64 // 当前活动会话数
	maxActive    atomic.Int64 // 峰值并发会话数(用于断言并发度上限)
	directConns  atomic.Int64 // direct-tcpip 通道数(正向转发)
	forwardConns atomic.Int64 // tcpip-forward 监听收到的连接数(反向转发)
	mu           sync.Mutex
	conns        []net.Conn
	closed       atomic.Bool
	wg           sync.WaitGroup
}

// Start 在 127.0.0.1 的随机空闲端口启动服务器。
func Start() (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return startWith(ln)
}

// StartAt 在指定监听地址启动服务器(用于重连测试:同一地址重启)。
func StartAt(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return startWith(ln)
}

func startWith(ln net.Listener) (*Server, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			if c.User() == User && string(p) == Password {
				return nil, nil
			}
			return nil, fmt.Errorf("sshtest: 认证失败")
		},
	}
	cfg.AddHostKey(signer)

	s := &Server{ln: ln, cfg: cfg, addr: ln.Addr().String()}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Addr 返回 host:port。
func (s *Server) Addr() string { return s.addr }

// Host / Port 拆分返回,便于填充 config.Host。
func (s *Server) Host() string {
	h, _, _ := net.SplitHostPort(s.addr)
	return h
}

// Port 返回监听端口。
func (s *Server) Port() int {
	_, p, _ := net.SplitHostPort(s.addr)
	n, _ := strconv.Atoi(p)
	return n
}

// Handshakes 返回成功握手次数。
func (s *Server) Handshakes() int64 { return s.handshakes.Load() }

// MaxConcurrent 返回峰值并发会话数(用于断言 batch 的并发度上限)。
func (s *Server) MaxConcurrent() int64 { return s.maxActive.Load() }

// DirectCount 返回经 direct-tcpip 转发到目标的连接数(正向隧道测试用)。
func (s *Server) DirectCount() int64 { return s.directConns.Load() }

// ForwardCount 返回 tcpip-forward 远端监听收到的连接数(反向隧道测试用)。
func (s *Server) ForwardCount() int64 { return s.forwardConns.Load() }

// Close 停止服务器并断开所有活动连接。
func (s *Server) Close() {
	if s.closed.Swap(true) {
		return
	}
	s.ln.Close()
	s.mu.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(c)
		}()
	}
}

func (s *Server) handleConn(nc net.Conn) {
	sconn, chans, reqs, err := ssh.NewServerConn(nc, s.cfg)
	if err != nil {
		nc.Close()
		return
	}
	s.handshakes.Add(1)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.handleRequests(sconn, reqs)
	}()
	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			ch, chReqs, err := newCh.Accept()
			if err != nil {
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleSession(ch, chReqs)
			}()
		case "direct-tcpip":
			s.handleDirectTCPIP(newCh)
		default:
			newCh.Reject(ssh.UnknownChannelType, "仅支持 session / direct-tcpip")
		}
	}
	sconn.Close()
}

// handleSession 实现最小 exec 语义,足以驱动 pool / exec / batch / dist 的测试:
//
//	"exit N"      → 退出码 N
//	"stderr"      → stdout "out" + stderr "err"
//	"sleep"       → 保持会话不返回(用于测试超时 / channel 占用)
//	"delay N"     → 睡眠 N 毫秒后退出 0(用于测试并发度与慢机)
//	"fail"        → 退出码 1 且 stderr 有内容
//	"sftp"        → 转入 SFTP 子系统(见 sftp.go)
//	其它          → 原样回显到 stdout,退出码 0
func (s *Server) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "exec":
			cmd := parseCommand(req.Payload)
			req.Reply(true, nil)
			s.runExec(ch, cmd, reqs)
			return
		case "shell":
			req.Reply(true, nil)
			s.serveShell(ch)
			return
		case "subsystem":
			if parseSubsystem(req.Payload) != "sftp" {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			s.serveSFTP(ch)
			return
		default:
			req.Reply(false, nil)
		}
	}
}

// serveShell 提供最小持久 shell 语义,用于会话测试://
//
//	每读一行(以 \n 结尾),回写 "prompt:$ <输入>\n" 与一行 "echo:<输入>\n"。
//
// 关键是它**保持**在同一个 channel 上,因此 §5.6 的「cd/env 延续」可以这样验证:
// 发 "cd X" 再发 "pwd" 时,服务端记得上一条命令,回显里带上累计的目录状态。
func (s *Server) serveShell(ch ssh.Channel) {
	var (
		mu    sync.Mutex
		dir   string // 模拟的当前目录
		lines int    // 已处理的行数,用于确认状态延续
	)
	mu.Lock()
	dir = "/home/" + User
	mu.Unlock()

	sc := bufio.NewScanner(ch)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		cmd := strings.TrimSpace(sc.Text())
		mu.Lock()
		switch {
		case cmd == "pwd":
			out := dir + "\n"
			ch.Write([]byte(out))
		case strings.HasPrefix(cmd, "cd "):
			arg := strings.TrimSpace(strings.TrimPrefix(cmd, "cd "))
			if strings.HasPrefix(arg, "/") {
				dir = arg
			} else if arg == ".." {
				if i := strings.LastIndex(dir, "/"); i > 0 {
					dir = dir[:i]
				}
			} else if arg != "" {
				dir = strings.TrimRight(dir, "/") + "/" + arg
			}
			ch.Write([]byte("cd ok -> " + dir + "\n"))
		case cmd == "":
			// 空行:忽略
		default:
			ch.Write([]byte("echo:" + cmd + "\n"))
		}
		lines++
		ch.Write([]byte(fmt.Sprintf("[line %d]\n", lines)))
		mu.Unlock()
	}
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
	ch.Close()
}

// streamTail 模拟远端 `tail -f`:按固定间隔持续输出单调递增的行 "tick-N",
// 直到通道关闭。用于验证 tail 的环形缓冲与断线重连不丢事件。
func (s *Server) streamTail(ch ssh.Channel, reqs <-chan *ssh.Request) {
	interval := s.TailInterval
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	done := chanDone(reqs)
	t := time.NewTicker(interval)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-done:
			return
		case <-t.C:
			fmt.Fprintf(ch, "tick-%d\n", n)
		}
	}
}

// runExec 执行一条测试命令并写入退出状态。
func (s *Server) runExec(ch ssh.Channel, cmd string, reqs <-chan *ssh.Request) {
	// 统计活动/峰值并发(供 batch 并发度、distribute 慢机等测试断言)。
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for {
		cur := s.maxActive.Load()
		if n <= cur || s.maxActive.CompareAndSwap(cur, n) {
			break
		}
	}

	switch {
	case strings.HasPrefix(cmd, "exit "):
		code, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "exit ")))
		writeExitStatus(ch, code)
	case strings.HasPrefix(cmd, "delay "):
		ms, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "delay ")))
		time.Sleep(time.Duration(ms) * time.Millisecond)
		writeExitStatus(ch, 0)
	case cmd == "stderr":
		ch.Write([]byte("out\n"))
		ch.Stderr().Write([]byte("err\n"))
		writeExitStatus(ch, 0)
	case cmd == "fail":
		ch.Stderr().Write([]byte("boom\n"))
		writeExitStatus(ch, 1)
	case cmd == "gbk":
		// 以 GBK 输出「中文」,用于验证远端输出解码(README §5.9)。
		enc, _, _ := transform.Bytes(simplifiedchinese.GBK.NewEncoder(), []byte("中文"))
		ch.Write(enc)
		ch.Write([]byte("\n"))
		writeExitStatus(ch, 0)
	case cmd == "sleep":
		// 不回复退出状态,让客户端阻塞(由测试主动取消)。
		<-chanDone(reqs)
		return
	case strings.HasPrefix(cmd, "tail "):
		s.streamTail(ch, reqs)
		return
	default:
		ch.Write([]byte("echo:" + cmd + "\n"))
		writeExitStatus(ch, 0)
	}
	ch.Close()
}

// directTCPIPMsg 是 RFC 4254 direct-tcpip 通道请求的负载。
type directTCPIPMsg struct {
	Host       string
	Port       uint32
	OriginHost string
	OriginPort uint32
}

// tcpipForwardMsg 是 tcpip-forward / cancel-tcpip-forward 全局请求的负载。
type tcpipForwardMsg struct {
	Addr string
	Port uint32
}

// forwardedTCPIPMsg 是 forwarded-tcpip 通道请求的负载。
type forwardedTCPIPMsg struct {
	Addr       string
	Port       uint32
	OriginAddr string
	OriginPort uint32
}

// handleDirectTCPIP 实现 sshtest 侧的 direct-tcpip:连到请求里的目标并双向转发。
func (s *Server) handleDirectTCPIP(newCh ssh.NewChannel) {
	var msg directTCPIPMsg
	if err := ssh.Unmarshal(newCh.ExtraData(), &msg); err != nil {
		newCh.Reject(ssh.Prohibited, "direct-tcpip 负载非法")
		return
	}
	target, err := net.Dial("tcp", net.JoinHostPort(msg.Host, strconv.Itoa(int(msg.Port))))
	if err != nil {
		newCh.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := newCh.Accept()
	if err != nil {
		target.Close()
		return
	}
	s.directConns.Add(1)
	go ssh.DiscardRequests(reqs)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		relayBoth(ch, target)
	}()
}

// handleRequests 处理连接级全局请求:实现 tcpip-forward / cancel-tcpip-forward,
// 维护该 SSH 连接上的远端监听(反向隧道测试用)。
func (s *Server) handleRequests(conn *ssh.ServerConn, reqs <-chan *ssh.Request) {
	var mu sync.Mutex
	listeners := map[string]net.Listener{}
	defer func() {
		mu.Lock()
		lns := make([]net.Listener, 0, len(listeners))
		for _, ln := range listeners {
			lns = append(lns, ln)
		}
		listeners = map[string]net.Listener{}
		mu.Unlock()
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()

	for req := range reqs {
		switch req.Type {
		case "tcpip-forward":
			var msg tcpipForwardMsg
			if err := ssh.Unmarshal(req.Payload, &msg); err != nil {
				req.Reply(false, nil)
				continue
			}
			bindHost := msg.Addr
			if s.ForwardBindHost != "" && (bindHost == "" || bindHost == "127.0.0.1" || bindHost == "localhost") {
				bindHost = s.ForwardBindHost
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(int(msg.Port))))
			if err != nil {
				req.Reply(false, nil)
				continue
			}
			port := msg.Port
			if port == 0 {
				port = uint32(ln.Addr().(*net.TCPAddr).Port)
			}
			key := net.JoinHostPort(msg.Addr, strconv.Itoa(int(port)))
			mu.Lock()
			_, exists := listeners[key]
			if !exists {
				listeners[key] = ln
			}
			mu.Unlock()
			if exists {
				_ = ln.Close()
				req.Reply(false, nil)
				continue
			}

			var payload []byte
			if msg.Port == 0 {
				payload = ssh.Marshal(struct{ Port uint32 }{port})
			}
			req.Reply(true, payload)
			s.wg.Add(1)
			go func(ln net.Listener, addr string, port uint32) {
				defer s.wg.Done()
				s.serveForwardListener(conn, ln, addr, port)
			}(ln, msg.Addr, port)
		case "cancel-tcpip-forward":
			var msg tcpipForwardMsg
			if err := ssh.Unmarshal(req.Payload, &msg); err != nil {
				req.Reply(false, nil)
				continue
			}
			key := net.JoinHostPort(msg.Addr, strconv.Itoa(int(msg.Port)))
			mu.Lock()
			ln, ok := listeners[key]
			if ok {
				delete(listeners, key)
			}
			mu.Unlock()
			if !ok {
				req.Reply(false, nil)
				continue
			}
			_ = ln.Close()
			req.Reply(true, nil)
		case "keepalive@openssh.com":
			req.Reply(true, nil)
		default:
			if req.WantReply {
				req.Reply(false, nil)
			}
		}
	}
}

// serveForwardListener 接受远端监听上的连接,并以 forwarded-tcpip 通道回传给客户端。
func (s *Server) serveForwardListener(conn *ssh.ServerConn, ln net.Listener, addr string, port uint32) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.forwardConns.Add(1)
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			originHost, originPort := "127.0.0.1", uint32(1)
			if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
				originHost = ta.IP.String()
				if ta.Port > 0 {
					originPort = uint32(ta.Port)
				}
			}
			payload := ssh.Marshal(forwardedTCPIPMsg{
				Addr: addr, Port: port, OriginAddr: originHost, OriginPort: originPort,
			})
			ch, reqs, err := conn.OpenChannel("forwarded-tcpip", payload)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(reqs)
			relayBoth(ch, c)
		}(c)
	}
}

// testCloseWriter 是 TCP 连接与 ssh.Channel 都支持的半关闭能力。
type testCloseWriter interface {
	CloseWrite() error
}

// relayBoth 双向拷贝并在一个方向结束时半关闭另一侧(测试用)。
func relayBoth(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		if cw, ok := b.(testCloseWriter); ok {
			_ = cw.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		if cw, ok := a.(testCloseWriter); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// serveSFTP 在通道上跑 SFTP 子系统;Root 非空时把它作为虚拟 "/"。
func (s *Server) serveSFTP(ch ssh.Channel) {
	opts := []sftp.ServerOption{}
	if s.Root != "" {
		opts = append(opts, sftp.WithServerWorkingDirectory(s.Root))
	}
	svr, err := newThrottledServer(ch, s.Throttle, opts...)
	if err != nil {
		return
	}
	_ = svr.Serve()
}

// chanDone 在请求通道关闭(会话结束)时返回。
func chanDone(reqs <-chan *ssh.Request) chan struct{} {
	done := make(chan struct{})
	go func() {
		for range reqs {
		}
		close(done)
	}()
	return done
}

// parseCommand 从 exec 请求负载中取出命令行(前 4 字节为长度)。
func parseCommand(payload []byte) string {
	return parseSSHString(payload)
}

// parseSubsystem 从 subsystem 请求负载中取出子系统名。
func parseSubsystem(payload []byte) string {
	return parseSSHString(payload)
}

// parseSSHString 解析 SSH 字符串定长编码(uint32 长度 + 内容)。
func parseSSHString(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(payload[:4])
	if int(n) > len(payload)-4 {
		n = uint32(len(payload) - 4)
	}
	return string(payload[4 : 4+n])
}

// writeExitStatus 发送 exit-status 请求。
func writeExitStatus(ch ssh.Channel, code int) {
	payload := ssh.Marshal(struct{ Status uint32 }{uint32(code)})
	ch.SendRequest("exit-status", false, payload)
}
