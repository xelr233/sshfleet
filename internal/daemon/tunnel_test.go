package daemon

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xelr233/sshfleet/internal/config"
	"github.com/xelr233/sshfleet/internal/protocol"
	"github.com/xelr233/sshfleet/internal/sshtest"
)

// startTunnelDaemon 启动 daemon 与 n 台 sshtest 主机(a、b、...),组名 all。
func startTunnelDaemon(t *testing.T, n int) (*Daemon, []string, []*sshtest.Server) {
	t.Helper()
	home := t.TempDir()
	t.Setenv(config.HomeEnv, home)

	servers := make([]*sshtest.Server, 0, n)
	names := make([]string, 0, n)
	var b strings.Builder
	b.WriteString("hosts:\n")
	for i := 0; i < n; i++ {
		srv, err := sshtest.Start()
		if err != nil {
			t.Fatalf("启动测试 SSH 服务器: %v", err)
		}
		t.Cleanup(srv.Close)
		name := string(rune('a' + i))
		names = append(names, name)
		servers = append(servers, srv)
		fmt.Fprintf(&b, "  %s:\n    addr: %s\n    port: %d\n    user: %s\n    password: %s\n",
			name, srv.Host(), srv.Port(), sshtest.User, sshtest.Password)
	}
	b.WriteString("groups:\n  all:\n")
	for _, name := range names {
		fmt.Fprintf(&b, "    - %s\n", name)
	}
	cfgPath := filepath.Join(home, "hosts.yaml")
	if err := os.WriteFile(cfgPath, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("写 hosts.yaml: %v", err)
	}

	d := New(Options{Addr: "127.0.0.1:0", ConfigPath: cfgPath, Version: "test", IdleTimeout: time.Hour})
	if err := d.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Serve(ctx) }()
	t.Cleanup(func() { cancel(); d.Stop(); <-done })
	return d, names, servers
}

// startEcho 启动一个回显服务器。label 非空时连接建立后先写出该标签(用于区分目标端口)。
func startEcho(t *testing.T, label string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动回显服务器: %v", err)
	}
	serveEcho(t, ln, label)
	return ln.Addr().(*net.TCPAddr).Port
}

// startEchoAt 在指定地址启动回显服务器(用于需要连续目标端口的用例)。
func startEchoAt(t *testing.T, addr, label string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("在 %s 启动回显服务器: %v", addr, err)
	}
	serveEcho(t, ln, label)
}

// serveEcho 在已绑定的监听上提供回显服务。
func serveEcho(t *testing.T, ln net.Listener, label string) {
	t.Helper()
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if label != "" {
					if _, err := c.Write([]byte(label)); err != nil {
						return
					}
				}
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
}

// daemonFreePort 借操作系统分配一个当前空闲的端口。
func daemonFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("找空闲端口: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// daemonFreePortRange 找一段连续空闲端口。
func daemonFreePortRange(t *testing.T, n int) int {
	t.Helper()
	for attempt := 0; attempt < 300; attempt++ {
		base := daemonFreePort(t)
		if base+n-1 > 65535 {
			continue
		}
		var lns []net.Listener
		ok := true
		for i := 0; i < n; i++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", base+i))
			if err != nil {
				ok = false
				break
			}
			lns = append(lns, ln)
		}
		for _, ln := range lns {
			ln.Close()
		}
		if ok {
			return base
		}
	}
	t.Fatalf("找不到 %d 个连续空闲端口", n)
	return 0
}

// echoThrough 经 addr 完成一次「可选标签 + 回显」往返。
func echoThrough(t *testing.T, addr, label, payload string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("连接隧道 %s: %v", addr, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if label != "" {
		got := make([]byte, len(label))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("读目标标签 %s: %v", addr, err)
		}
		if string(got) != label {
			t.Fatalf("经 %s 到达的目标标签应为 %q, got %q", addr, label, got)
		}
	}
	if _, err := io.WriteString(c, payload); err != nil {
		t.Fatalf("写 %s: %v", addr, err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("读回显 %s: %v", addr, err)
	}
	if string(got) != payload {
		t.Fatalf("经 %s 回显不符: got %q want %q", addr, got, payload)
	}
}

func startTunnel(t *testing.T, c *Client, p protocol.TunnelStartParams) protocol.TunnelStartResult {
	t.Helper()
	resp, err := c.Do(context.Background(), protocol.CmdTunnelStart, p)
	if err != nil {
		t.Fatalf("tunnel_start: %v", err)
	}
	if err := resp.Err(); err != nil {
		t.Fatalf("tunnel_start 错误: %v", err)
	}
	var res protocol.TunnelStartResult
	if err := resp.Bind(&res); err != nil {
		t.Fatalf("解析 tunnel_start: %v", err)
	}
	if res.TunnelID == "" {
		t.Fatal("tunnel_start 应返回 tunnel_id")
	}
	return res
}

func stopTunnel(t *testing.T, c *Client, id string) {
	t.Helper()
	resp, err := c.Do(context.Background(), protocol.CmdTunnelStop, protocol.TunnelStopParams{TunnelID: id})
	if err != nil {
		t.Fatalf("tunnel_stop: %v", err)
	}
	if err := resp.Err(); err != nil {
		t.Fatalf("tunnel_stop 错误: %v", err)
	}
	var res protocol.TunnelStopResult
	if err := resp.Bind(&res); err != nil {
		t.Fatalf("解析 tunnel_stop: %v", err)
	}
	if len(res.Stopped) != 1 || res.Stopped[0] != id {
		t.Fatalf("tunnel_stop 返回不符: %+v", res)
	}
}

func listTunnels(t *testing.T, c *Client) []protocol.TunnelInfo {
	t.Helper()
	resp, err := c.Do(context.Background(), protocol.CmdTunnelList, nil)
	if err != nil {
		t.Fatalf("tunnel_list: %v", err)
	}
	if err := resp.Err(); err != nil {
		t.Fatalf("tunnel_list 错误: %v", err)
	}
	var res protocol.TunnelListResult
	if err := resp.Bind(&res); err != nil {
		t.Fatalf("解析 tunnel_list: %v", err)
	}
	return res.Tunnels
}

// waitTunnelInfo 轮询 tunnel_list 直到条件成立或超时。
func waitTunnelInfo(t *testing.T, c *Client, id string, timeout time.Duration, cond func(protocol.TunnelInfo) bool) protocol.TunnelInfo {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last protocol.TunnelInfo
	found := false
	for time.Now().Before(deadline) {
		for _, info := range listTunnels(t, c) {
			if info.TunnelID == id {
				last = info
				found = true
			}
		}
		if found && cond(last) {
			return last
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !found {
		t.Fatalf("隧道 %s 不在 tunnel_list 中", id)
	}
	t.Fatalf("等待隧道 %s 状态超时: %+v", id, last)
	return last
}

func assertDialFails(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatalf("%s 应已关闭,但仍可连接", addr)
	}
}

// 正向单开:本机端口 → 一台主机的目标端口,支持多连接,停止后端口释放。
func TestDaemonTunnelForwardSingle(t *testing.T) {
	d, _, servers := startTunnelDaemon(t, 1)
	_ = d
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	echoPort := startEcho(t, "")
	localPort := daemonFreePort(t)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionForward,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: localPort, To: localPort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	if res.State != "running" || len(res.Listeners) != 1 || res.Listeners[0].State != "running" {
		t.Fatalf("启动结果不符: %+v", res)
	}

	listenAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	echoThrough(t, listenAddr, "", "hello-forward")
	echoThrough(t, listenAddr, "", "second-connection")

	infos := listTunnels(t, c)
	if len(infos) != 1 {
		t.Fatalf("应只有 1 条隧道, got %d", len(infos))
	}
	info := infos[0]
	if info.TunnelID != res.TunnelID || info.Direction != "forward" || info.State != "running" {
		t.Fatalf("tunnel_list 不符: %+v", info)
	}
	if info.Total < 2 || info.Listeners[0].Total < 2 {
		t.Fatalf("应至少统计到 2 条转发连接: %+v", info)
	}
	assertOneDecimal(t, "tunnel elapsed", info.Elapsed)
	if servers[0].DirectCount() < 2 {
		t.Fatalf("测试 SSH 服务器应收到 direct-tcpip 通道, got %d", servers[0].DirectCount())
	}

	stopTunnel(t, c, res.TunnelID)
	if infos := listTunnels(t, c); len(infos) != 0 {
		t.Fatalf("停止后应无隧道: %+v", infos)
	}
	assertDialFails(t, listenAddr)
}

// 正向多机:一个本机端口 → 一批机器,每个连接按 round-robin 选主机。
func TestDaemonTunnelForwardRoundRobin(t *testing.T) {
	_, _, servers := startTunnelDaemon(t, 2)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	echoPort := startEcho(t, "")
	localPort := daemonFreePort(t)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionForward,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: localPort, To: localPort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	listenAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	const n = 6
	for i := 0; i < n; i++ {
		echoThrough(t, listenAddr, "", fmt.Sprintf("rr-%d", i))
	}

	// hosts 按名字排序(a, b);6 个连接应各命中 3 次。
	deadline := time.Now().Add(3 * time.Second)
	for {
		a, b := servers[0].DirectCount(), servers[1].DirectCount()
		if a == 3 && b == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("round-robin 应各命中 3 次, got a=%d b=%d", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	info := waitTunnelInfo(t, c, res.TunnelID, 2*time.Second, func(info protocol.TunnelInfo) bool {
		return info.Total >= n && info.Active == 0
	})
	if len(info.Hosts) != 2 || info.Hosts[0] != "a" || info.Hosts[1] != "b" {
		t.Fatalf("隧道主机列表不符: %+v", info.Hosts)
	}
	stopTunnel(t, c, res.TunnelID)
}

// 正向 per_port:每个本地端口固定到一台主机(按主机顺序分配)。
func TestDaemonTunnelForwardPerPort(t *testing.T) {
	_, _, servers := startTunnelDaemon(t, 2)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	targetBase := daemonFreePortRange(t, 2)
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase), "A")
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase+1), "B")
	base := daemonFreePortRange(t, 2)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionForward,
		Strategy:    protocol.TunnelStrategyPerPort,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: base, To: base + 1},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: targetBase, To: targetBase + 1},
	})
	if len(res.Listeners) != 2 || res.Listeners[0].Host != "a" || res.Listeners[1].Host != "b" {
		t.Fatalf("per_port 监听端应按主机顺序固定: %+v", res.Listeners)
	}

	// 第一个本地端口连 4 次,第二个连 1 次:per_port 下应全部落在 a / b,
	// 而不是 round_robin 的「每个端口各轮询两台主机」。
	for i := 0; i < 4; i++ {
		echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base), "A", fmt.Sprintf("port0-%d", i))
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base+1), "B", "port1")
	deadline := time.Now().Add(3 * time.Second)
	for {
		a, b := servers[0].DirectCount(), servers[1].DirectCount()
		if a == 4 && b == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("per_port 分配应为 a=4 b=1, got a=%d b=%d", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	info := waitTunnelInfo(t, c, res.TunnelID, 2*time.Second, func(info protocol.TunnelInfo) bool {
		return info.Strategy == protocol.TunnelStrategyPerPort && info.Total >= 5 && info.Active == 0
	})
	if info.Listeners[0].Host != "a" || info.Listeners[1].Host != "b" {
		t.Fatalf("tunnel_list 中 per_port 主机不符: %+v", info.Listeners)
	}
	stopTunnel(t, c, res.TunnelID)
}

// 正向端口段:本机端口段与远端端口段按起点偏移一一对应。
func TestDaemonTunnelForwardPortRange(t *testing.T) {
	_, _, _ = startTunnelDaemon(t, 1)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	targetBase := daemonFreePortRange(t, 2)
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase), "A")
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase+1), "B")
	base := daemonFreePortRange(t, 2)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionForward,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: base, To: base + 1},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: targetBase, To: targetBase + 1},
	})
	if len(res.Listeners) != 2 {
		t.Fatalf("端口段应产生 2 个监听端: %+v", res.Listeners)
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base), "A", "to-A")
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base+1), "B", "to-B")
	stopTunnel(t, c, res.TunnelID)
}

// 反向单开:远端监听 → 本机目标;停止后远端端口释放。
func TestDaemonTunnelReverseSingle(t *testing.T) {
	_, _, servers := startTunnelDaemon(t, 1)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	echoPort := startEcho(t, "")
	remotePort := daemonFreePort(t)
	remoteAddr := fmt.Sprintf("127.0.0.1:%d", remotePort)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionReverse,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: remotePort, To: remotePort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	if res.State != "running" || len(res.Listeners) != 1 {
		t.Fatalf("启动结果不符: %+v", res)
	}
	listener := res.Listeners[0]
	if listener.Host != "a" || listener.Listen != remoteAddr || listener.State != "running" {
		t.Fatalf("反向监听端不符: %+v", listener)
	}

	echoThrough(t, remoteAddr, "", "hello-reverse")
	if servers[0].ForwardCount() < 1 {
		t.Fatalf("测试 SSH 服务器应收到 tcpip-forward 连接, got %d", servers[0].ForwardCount())
	}
	info := listTunnels(t, c)[0]
	if info.Direction != "reverse" || info.TargetHost != "127.0.0.1" || info.Total < 1 {
		t.Fatalf("tunnel_list 不符: %+v", info)
	}
	assertOneDecimal(t, "tunnel elapsed", info.Elapsed)

	stopTunnel(t, c, res.TunnelID)
	assertDialFails(t, remoteAddr)
}

// 反向端口段:远端端口段与本机目标端口段按起点偏移对应。
func TestDaemonTunnelReversePortRange(t *testing.T) {
	_, _, _ = startTunnelDaemon(t, 1)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	targetBase := daemonFreePortRange(t, 2)
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase), "A")
	startEchoAt(t, fmt.Sprintf("127.0.0.1:%d", targetBase+1), "B")
	base := daemonFreePortRange(t, 2)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionReverse,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: base, To: base + 1},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: targetBase, To: targetBase + 1},
	})
	if len(res.Listeners) != 2 {
		t.Fatalf("端口段应产生 2 个监听端: %+v", res.Listeners)
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base), "A", "remote-to-A")
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", base+1), "B", "remote-to-B")
	stopTunnel(t, c, res.TunnelID)
}

// 反向多机:一批机器的同端口都转发到本机同一目标。
func TestDaemonTunnelReverseMultiHost(t *testing.T) {
	_, names, servers := startTunnelDaemon(t, 2)
	// 同一台机器上模拟两台主机各绑同一端口:第二台把 127.0.0.1 改写为 127.0.0.2。
	servers[1].ForwardBindHost = "127.0.0.2"
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	echoPort := startEcho(t, "")
	remotePort := daemonFreePort(t)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionReverse,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: remotePort, To: remotePort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	if len(res.Listeners) != 2 {
		t.Fatalf("两台主机应各有一个监听端: %+v", res.Listeners)
	}
	for _, l := range res.Listeners {
		if l.State != "running" || l.Listen != fmt.Sprintf("127.0.0.1:%d", remotePort) {
			t.Fatalf("反向监听端不符: %+v", l)
		}
		if l.Host != names[0] && l.Host != names[1] {
			t.Fatalf("监听端主机不符: %+v", l)
		}
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", remotePort), "", "via-a")
	echoThrough(t, fmt.Sprintf("127.0.0.2:%d", remotePort), "", "via-b")
	if servers[0].ForwardCount() < 1 || servers[1].ForwardCount() < 1 {
		t.Fatalf("两台主机都应收到反向转发连接: %d / %d", servers[0].ForwardCount(), servers[1].ForwardCount())
	}
	stopTunnel(t, c, res.TunnelID)
	assertDialFails(t, fmt.Sprintf("127.0.0.1:%d", remotePort))
	assertDialFails(t, fmt.Sprintf("127.0.0.2:%d", remotePort))
}

// 反向隧道部分监听初始失败(端口被占用):隧道以 degraded 启动,后台重试后恢复。
func TestDaemonTunnelReversePartialRecovers(t *testing.T) {
	_, _, servers := startTunnelDaemon(t, 2)
	servers[1].ForwardBindHost = "127.0.0.2"
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var occupied net.Listener
	remotePort := 0
	for attempt := 0; attempt < 200 && occupied == nil; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Fatalf("占用 127.0.0.2 端口: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		probe, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			ln.Close()
			continue
		}
		probe.Close()
		occupied, remotePort = ln, port
	}
	if occupied == nil {
		t.Fatal("找不到同时空闲于 127.0.0.1/127.0.0.2 的端口")
	}
	t.Cleanup(func() { occupied.Close() })

	echoPort := startEcho(t, "")
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionReverse,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: remotePort, To: remotePort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	if res.State != "degraded" || len(res.Listeners) != 2 {
		t.Fatalf("应有 1 个监听失败并启动为 degraded: %+v", res)
	}
	byHost := map[string]protocol.TunnelListener{}
	for _, l := range res.Listeners {
		byHost[l.Host] = l
	}
	if byHost["a"].State != "running" || byHost["b"].State == "running" || byHost["b"].Err == "" {
		t.Fatalf("初始监听端状态不符: %+v", res.Listeners)
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", remotePort), "", "via-a")

	// 释放被占用的端口:后台退避重试应重新注册 b 的远端监听。
	occupied.Close()
	waitTunnelInfo(t, c, res.TunnelID, 8*time.Second, func(info protocol.TunnelInfo) bool {
		if len(info.Listeners) != 2 {
			return false
		}
		for _, l := range info.Listeners {
			if l.Host == "b" && l.State == "running" {
				return true
			}
		}
		return false
	})
	echoThrough(t, fmt.Sprintf("127.0.0.2:%d", remotePort), "", "via-b")
	stopTunnel(t, c, res.TunnelID)
}

// 反向隧道:SSH 连接断开后自动重连并重新注册远端监听。
func TestDaemonTunnelReverseReconnects(t *testing.T) {
	home := t.TempDir()
	t.Setenv(config.HomeEnv, home)

	fixedPort := daemonFreePort(t)
	serverAddr := fmt.Sprintf("127.0.0.1:%d", fixedPort)
	srv, err := sshtest.StartAt(serverAddr)
	if err != nil {
		t.Fatalf("启动测试 SSH 服务器: %v", err)
	}
	t.Cleanup(srv.Close)

	cfgPath := filepath.Join(home, "hosts.yaml")
	yaml := fmt.Sprintf("hosts:\n  h1:\n    addr: 127.0.0.1\n    port: %d\n    user: %s\n    password: %s\ngroups:\n  all:\n    - h1\n",
		fixedPort, sshtest.User, sshtest.Password)
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(Options{Addr: "127.0.0.1:0", ConfigPath: cfgPath, Version: "test", IdleTimeout: time.Hour})
	if err := d.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Serve(ctx) }()
	t.Cleanup(func() { cancel(); d.Stop(); <-done })

	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	echoPort := startEcho(t, "")
	remotePort := daemonFreePort(t)
	remoteAddr := fmt.Sprintf("127.0.0.1:%d", remotePort)
	res := startTunnel(t, c, protocol.TunnelStartParams{
		Direction:   protocol.DirectionReverse,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: remotePort, To: remotePort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	echoThrough(t, remoteAddr, "", "before-restart")

	// 断开 SSH 服务器:隧道应进入重连状态。
	srv.Close()
	waitTunnelInfo(t, c, res.TunnelID, 5*time.Second, func(info protocol.TunnelInfo) bool {
		return len(info.Listeners) == 1 && info.Listeners[0].State != "running"
	})

	// 在同一地址重启服务器:连接池重连后,远端监听应自动重新注册。
	srv2, err := sshtest.StartAt(serverAddr)
	if err != nil {
		t.Fatalf("重启测试 SSH 服务器: %v", err)
	}
	t.Cleanup(srv2.Close)
	waitTunnelInfo(t, c, res.TunnelID, 15*time.Second, func(info protocol.TunnelInfo) bool {
		return len(info.Listeners) == 1 && info.Listeners[0].State == "running"
	})
	echoThrough(t, remoteAddr, "", "after-restart")
	stopTunnel(t, c, res.TunnelID)
}

// 隧道事件:同连接上推送连接建立/关闭事件(CLI 前台实时展示依赖它)。
func TestDaemonTunnelEvents(t *testing.T) {
	_, _, _ = startTunnelDaemon(t, 1)
	streamer, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer streamer.Close()
	actor, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer actor.Close()

	echoPort := startEcho(t, "")
	localPort := daemonFreePort(t)
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startedCh := make(chan protocol.TunnelStartResult, 1)
	eventsCh := make(chan protocol.TunnelEvent, 16)
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- streamer.Stream(streamCtx, protocol.CmdTunnelStart, protocol.TunnelStartParams{
			Direction:   protocol.DirectionForward,
			Sel:         protocol.HostSel{Group: "all"},
			BindHost:    "127.0.0.1",
			ListenPorts: protocol.PortRange{From: localPort, To: localPort},
			TargetHost:  "127.0.0.1",
			TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
		}, func(ev *protocol.Event) {
			if ev.Event != protocol.EventTunnel {
				return
			}
			var te protocol.TunnelEvent
			if ev.Bind(&te) == nil {
				select {
				case eventsCh <- te:
				default:
				}
			}
		}, func(resp *protocol.Response) {
			var res protocol.TunnelStartResult
			if err := resp.Bind(&res); err == nil {
				startedCh <- res
			}
		})
	}()

	var res protocol.TunnelStartResult
	select {
	case res = <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("未收到 tunnel_start 响应")
	}
	echoThrough(t, fmt.Sprintf("127.0.0.1:%d", localPort), "", "events")

	sawOpen, sawClose := false, false
	timeout := time.After(5 * time.Second)
	for !(sawOpen && sawClose) {
		select {
		case te := <-eventsCh:
			if te.TunnelID != res.TunnelID {
				t.Fatalf("事件隧道 id 不符: %+v", te)
			}
			switch te.Kind {
			case "open":
				sawOpen = true
				if te.Host == "" || te.Listen == "" || te.Target == "" {
					t.Fatalf("open 事件缺字段: %+v", te)
				}
			case "close":
				sawClose = true
			}
		case <-timeout:
			t.Fatalf("等待隧道事件超时: open=%v close=%v", sawOpen, sawClose)
		}
	}

	cancel()
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("取消 Stream 后未返回")
	}
	stopTunnel(t, actor, res.TunnelID)
}

// 参数错误与启动失败:方向非法、端口段数量不一致、监听端口被占用、未知 id。
func TestDaemonTunnelErrorsAndStopAll(t *testing.T) {
	_, _, _ = startTunnelDaemon(t, 1)
	c, err := Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()

	bad := []protocol.TunnelStartParams{
		{
			Direction: "sideways", Sel: protocol.HostSel{Group: "all"},
			ListenPorts: protocol.PortRange{From: 8080, To: 8080},
			TargetPorts: protocol.PortRange{From: 80, To: 80},
		},
		{
			Direction: protocol.DirectionForward, Sel: protocol.HostSel{Group: "all"},
			ListenPorts: protocol.PortRange{From: 8000, To: 8001},
			TargetPorts: protocol.PortRange{From: 80, To: 80},
		},
		{
			Direction: protocol.DirectionForward, Sel: protocol.HostSel{},
			ListenPorts: protocol.PortRange{From: 8080, To: 8080},
			TargetPorts: protocol.PortRange{From: 80, To: 80},
		},
		{
			Direction: protocol.DirectionForward, Sel: protocol.HostSel{Group: "all"},
			ListenPorts: protocol.PortRange{From: 0, To: 0},
			TargetPorts: protocol.PortRange{From: 80, To: 80},
		},
	}
	for i, p := range bad {
		resp, err := c.Do(ctx, protocol.CmdTunnelStart, p)
		if err != nil {
			t.Fatalf("bad[%d] Do: %v", i, err)
		}
		if resp.Err() == nil {
			t.Fatalf("bad[%d] 应返回参数错误: %+v", i, p)
		}
	}

	// 本机端口被占用时启动应失败(不会注册半成品隧道)。
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	occPort := occupied.Addr().(*net.TCPAddr).Port
	resp, err := c.Do(ctx, protocol.CmdTunnelStart, protocol.TunnelStartParams{
		Direction:   protocol.DirectionForward,
		Sel:         protocol.HostSel{Group: "all"},
		BindHost:    "127.0.0.1",
		ListenPorts: protocol.PortRange{From: occPort, To: occPort},
		TargetHost:  "127.0.0.1",
		TargetPorts: protocol.PortRange{From: 80, To: 80},
	})
	if err != nil {
		t.Fatalf("tunnel_start: %v", err)
	}
	if resp.Err() == nil {
		t.Fatal("监听端口被占用时应返回错误")
	}
	if infos := listTunnels(t, c); len(infos) != 0 {
		t.Fatalf("失败启动不应留下隧道: %+v", infos)
	}

	// 未知 id 停止 → 404 语义错误。
	resp, err = c.Do(ctx, protocol.CmdTunnelStop, protocol.TunnelStopParams{TunnelID: "tun-999"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Err() == nil || resp.Error.Code != protocol.CodeNotFound {
		t.Fatalf("未知隧道应返回 404: %+v", resp.Error)
	}

	// 启动两条,再 --all 停止。
	echoPort := startEcho(t, "")
	p1 := daemonFreePort(t)
	p2 := daemonFreePort(t)
	first := startTunnel(t, c, protocol.TunnelStartParams{
		Direction: protocol.DirectionForward, Sel: protocol.HostSel{Group: "all"},
		BindHost: "127.0.0.1", ListenPorts: protocol.PortRange{From: p1, To: p1},
		TargetHost: "127.0.0.1", TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	second := startTunnel(t, c, protocol.TunnelStartParams{
		Direction: protocol.DirectionForward, Sel: protocol.HostSel{Group: "all"},
		BindHost: "127.0.0.1", ListenPorts: protocol.PortRange{From: p2, To: p2},
		TargetHost: "127.0.0.1", TargetPorts: protocol.PortRange{From: echoPort, To: echoPort},
	})
	if first.TunnelID == second.TunnelID {
		t.Fatalf("隧道 id 应递增: %s / %s", first.TunnelID, second.TunnelID)
	}
	resp, err = c.Do(ctx, protocol.CmdTunnelStop, protocol.TunnelStopParams{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Err(); err != nil {
		t.Fatalf("tunnel_stop --all: %v", err)
	}
	var stopRes protocol.TunnelStopResult
	if err := resp.Bind(&stopRes); err != nil {
		t.Fatal(err)
	}
	if len(stopRes.Stopped) != 2 {
		t.Fatalf("应停止 2 条隧道: %+v", stopRes)
	}
	if infos := listTunnels(t, c); len(infos) != 0 {
		t.Fatalf("停止全部后应无隧道: %+v", infos)
	}
}
