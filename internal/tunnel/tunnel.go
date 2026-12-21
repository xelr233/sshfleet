// Package tunnel 实现 SSH 端口转发隧道:正向(本机监听 → SSH 主机 → 目标)与
// 反向(SSH 主机监听 → 本机目标)。
//
// 隧道由 daemon 持有:CLI 只负责发请求/收事件,进程退出后隧道仍存活,直到
// tunnel_stop 或 daemon 关闭。该包只依赖 pool 与 ssh 转发 API,不依赖
// protocol / daemon,由上层做协议映射。
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xelr233/sshfleet/internal/pool"
)

// 方向与状态取值。状态同时用于 tunnel / listener 两级。
const (
	DirectionForward = "forward"
	DirectionReverse = "reverse"

	// StrategyRoundRobin 每个本地端口的连接在主机间轮询(默认)。
	// StrategyPerPort 每个本地端口固定到一台主机(按主机顺序分配)。
	StrategyRoundRobin = "round_robin"
	StrategyPerPort    = "per_port"

	StateRunning  = "running"
	StateDegraded = "degraded"
	StateFailed   = "failed"
	StateRetrying = "retrying"

	EventOpen     = "open"
	EventClose    = "close"
	EventListener = "listener"
	EventError    = "error"
)

// 反向监听断开后的重连退避、停止时的收尾上限。
const (
	reverseRetryMin = time.Second
	reverseRetryMax = 30 * time.Second
	closeGrace      = 3 * time.Second
	stopGrace       = 5 * time.Second
)

// 两类可判定的错误,供上层映射成协议错误码。
var (
	ErrInvalidSpec = errors.New("tunnel: 参数非法")
	ErrNotFound    = errors.New("tunnel: 隧道不存在")
)

// PortRange 是闭区间端口段 [From, To];To 为 0 时等同 From(单端口)。
type PortRange struct {
	From int
	To   int
}

func (r PortRange) normalized() PortRange {
	if r.To == 0 {
		r.To = r.From
	}
	return r
}

// Len 返回端口个数(非法范围返回 0)。
func (r PortRange) Len() int {
	if r.To < r.From {
		return 0
	}
	return r.To - r.From + 1
}

func (r PortRange) String() string {
	if r.To == r.From {
		return strconv.Itoa(r.From)
	}
	return fmt.Sprintf("%d-%d", r.From, r.To)
}

func (r PortRange) validate() error {
	if r.From < 1 || r.From > 65535 || r.To < 1 || r.To > 65535 {
		return fmt.Errorf("端口 %s 越界(需在 1-65535)", r.String())
	}
	if r.To < r.From {
		return fmt.Errorf("端口段 %s 的结束端口小于起始端口", r.String())
	}
	return nil
}

// Spec 是一次隧道的完整配置。Hosts 由上层从主机选择条件解析得到。
type Spec struct {
	Direction   string
	Strategy    string // forward: round_robin(默认) / per_port
	Hosts       []string
	BindHost    string // forward: 本机监听地址;reverse: 远端监听地址
	ListenPorts PortRange
	TargetHost  string // forward: SSH 主机侧目标地址;reverse: 本机目标地址
	TargetPorts PortRange
}

// normalize 补齐缺省值并校验。主机去重并保持传入顺序(上层已按名排序)。
func (s Spec) normalize() (Spec, error) {
	out := s
	out.Direction = strings.ToLower(strings.TrimSpace(out.Direction))
	switch out.Direction {
	case DirectionForward, DirectionReverse:
	default:
		return out, fmt.Errorf("%w: direction 必须是 forward 或 reverse(收到 %q)", ErrInvalidSpec, s.Direction)
	}

	out.Strategy = strings.ToLower(strings.TrimSpace(out.Strategy))
	if out.Strategy == "" {
		out.Strategy = StrategyRoundRobin
	}
	switch out.Strategy {
	case StrategyRoundRobin:
	case StrategyPerPort:
		if out.Direction != DirectionForward {
			return out, fmt.Errorf("%w: strategy=per_port 仅适用于 forward 隧道", ErrInvalidSpec)
		}
	default:
		return out, fmt.Errorf("%w: strategy 必须是 round_robin 或 per_port(收到 %q)", ErrInvalidSpec, s.Strategy)
	}

	hosts := make([]string, 0, len(s.Hosts))
	seen := map[string]bool{}
	for _, h := range s.Hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			return out, fmt.Errorf("%w: 主机名不能为空", ErrInvalidSpec)
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	if len(hosts) == 0 {
		return out, fmt.Errorf("%w: 至少需要一台主机", ErrInvalidSpec)
	}
	out.Hosts = hosts

	out.BindHost = strings.TrimSpace(out.BindHost)
	if out.BindHost == "" {
		out.BindHost = "127.0.0.1"
	}
	out.TargetHost = strings.TrimSpace(out.TargetHost)
	if out.TargetHost == "" {
		out.TargetHost = "127.0.0.1"
	}

	out.ListenPorts = out.ListenPorts.normalized()
	if err := out.ListenPorts.validate(); err != nil {
		return out, fmt.Errorf("%w: 监听端口: %v", ErrInvalidSpec, err)
	}
	if out.TargetPorts.From == 0 {
		out.TargetPorts = out.ListenPorts
	} else {
		out.TargetPorts = out.TargetPorts.normalized()
		if err := out.TargetPorts.validate(); err != nil {
			return out, fmt.Errorf("%w: 目标端口: %v", ErrInvalidSpec, err)
		}
	}
	if out.ListenPorts.Len() != out.TargetPorts.Len() {
		return out, fmt.Errorf("%w: 监听端口段 %s 与目标端口段 %s 数量不一致(需按起点偏移一一对应)",
			ErrInvalidSpec, out.ListenPorts, out.TargetPorts)
	}
	return out, nil
}

// Event 是隧道推送的事件(连接建立/关闭、监听端状态变化、连接失败)。
type Event struct {
	TunnelID string
	Kind     string
	Host     string
	Listen   string
	Target   string
	State    string
	Err      string
}

// ListenerInfo 是单个监听端的快照。
type ListenerInfo struct {
	Host   string
	Listen string
	Target string
	State  string
	Err    string
	Active int
	Total  int64
}

// Info 是一条隧道的快照(供 tunnel_list)。
type Info struct {
	ID          string
	Direction   string
	Strategy    string
	State       string
	Hosts       []string
	BindHost    string
	ListenPorts PortRange
	TargetHost  string
	TargetPorts PortRange
	StartedAt   time.Time
	Elapsed     time.Duration
	Active      int
	Total       int64
	Listeners   []ListenerInfo
}

// listenerState 是隧道内部的可变监听端记录,字段受 Tunnel.mu 保护。
type listenerState struct {
	host   string // 反向监听所在主机;正向 per_port 时为固定主机,round_robin 为空
	listen string
	target string
	state  string
	err    string
	active int
	total  int64
	ln     net.Listener
	rr     atomic.Uint64 // 正向监听:round-robin 起点
}

// Tunnel 是一条活动隧道。生命周期由 Manager 管理。
type Tunnel struct {
	id        string
	seq       uint64
	spec      Spec
	pool      *pool.Pool
	startedAt time.Time

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	listeners []*listenerState
	onEvent   func(Event)
	active    int
	total     int64

	wg       sync.WaitGroup
	done     chan struct{}
	stopOnce sync.Once
}

// ID 返回隧道 id。
func (t *Tunnel) ID() string { return t.id }

// SetOnEvent 设置(或清除,传 nil)事件回调。daemon 的连接断开时会清除,
// 避免继续向死连接推送。
func (t *Tunnel) SetOnEvent(fn func(Event)) {
	t.mu.Lock()
	t.onEvent = fn
	t.mu.Unlock()
}

// Emit 把事件交给当前回调(不持有锁,避免回调阻塞隧道内部状态更新)。
func (t *Tunnel) emit(ev Event) {
	t.mu.Lock()
	fn := t.onEvent
	t.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

// Info 返回隧道快照。
func (t *Tunnel) Info() Info {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := Info{
		ID:          t.id,
		Direction:   t.spec.Direction,
		Strategy:    t.spec.Strategy,
		State:       t.stateLocked(),
		Hosts:       append([]string(nil), t.spec.Hosts...),
		BindHost:    t.spec.BindHost,
		ListenPorts: t.spec.ListenPorts,
		TargetHost:  t.spec.TargetHost,
		TargetPorts: t.spec.TargetPorts,
		StartedAt:   t.startedAt,
		Elapsed:     time.Since(t.startedAt),
		Active:      t.active,
		Total:       t.total,
		Listeners:   make([]ListenerInfo, 0, len(t.listeners)),
	}
	for _, ls := range t.listeners {
		out.Listeners = append(out.Listeners, ListenerInfo{
			Host: ls.host, Listen: ls.listen, Target: ls.target,
			State: ls.state, Err: ls.err, Active: ls.active, Total: ls.total,
		})
	}
	return out
}

// stateLocked 汇总监听端状态:全部 running 为 running,部分为 degraded,全挂为 failed。
func (t *Tunnel) stateLocked() string {
	running := 0
	for _, ls := range t.listeners {
		if ls.state == StateRunning {
			running++
		}
	}
	switch {
	case len(t.listeners) > 0 && running == len(t.listeners):
		return StateRunning
	case running > 0:
		return StateDegraded
	default:
		return StateFailed
	}
}

// setListenerState 更新监听端状态,变化时推送 listener 事件。
func (t *Tunnel) setListenerState(ls *listenerState, state, errText string) {
	t.mu.Lock()
	changed := ls.state != state || ls.err != errText
	ls.state = state
	ls.err = errText
	t.mu.Unlock()
	if changed {
		t.emit(Event{
			TunnelID: t.id, Kind: EventListener, Host: ls.host,
			Listen: ls.listen, Target: ls.target, State: state, Err: errText,
		})
	}
}

// opened 记录一条转发连接建立(累计 + 当前活动),并推送 open 事件。
func (t *Tunnel) opened(ls *listenerState, host string) {
	t.mu.Lock()
	ls.active++
	ls.total++
	t.active++
	t.total++
	ev := Event{TunnelID: t.id, Kind: EventOpen, Host: host, Listen: ls.listen, Target: ls.target}
	t.mu.Unlock()
	t.emit(ev)
}

// closed 记录一条转发连接关闭,并推送 close 事件。
func (t *Tunnel) closed(ls *listenerState, host string) {
	t.mu.Lock()
	if ls.active > 0 {
		ls.active--
	}
	if t.active > 0 {
		t.active--
	}
	ev := Event{TunnelID: t.id, Kind: EventClose, Host: host, Listen: ls.listen, Target: ls.target}
	t.mu.Unlock()
	t.emit(ev)
}

// emitError 在 tunnel 仍工作时推送连接失败事件(取消导致的失败不推送)。
func (t *Tunnel) emitError(ls *listenerState, err error) {
	if err == nil || t.ctx.Err() != nil {
		return
	}
	t.emit(Event{
		TunnelID: t.id, Kind: EventError, Host: ls.host,
		Listen: ls.listen, Target: ls.target, Err: err.Error(),
	})
}

// closeAllListeners 并发关闭所有监听端。远端监听的 Close 需要发取消请求,
// 可能因连接异常而阻塞,故并发执行(外层用超时兜底)。
func (t *Tunnel) closeAllListeners() {
	t.mu.Lock()
	lns := make([]net.Listener, 0, len(t.listeners))
	for _, ls := range t.listeners {
		if ls.ln != nil {
			lns = append(lns, ls.ln)
		}
	}
	t.mu.Unlock()
	var wg sync.WaitGroup
	for _, ln := range lns {
		wg.Add(1)
		go func(l net.Listener) {
			defer wg.Done()
			_ = l.Close()
		}(ln)
	}
	wg.Wait()
}

// stop 关闭隧道并等待后台 goroutine 退出(有上限,避免异常 sshd 挂住请求)。
func (t *Tunnel) stop() {
	t.stopOnce.Do(func() {
		t.cancel()
		closeDone := make(chan struct{})
		go func() {
			t.closeAllListeners()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(closeGrace):
		}
		select {
		case <-t.done:
		case <-time.After(stopGrace):
		}
	})
}

// Manager 持有所有活动隧道。并发安全。
type Manager struct {
	pool *pool.Pool

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	tunnels map[string]*Tunnel
	seq     atomic.Uint64
}

// NewManager 构造空管理器。隧道生命周期挂在 Manager 的上下文上,
// 与发起请求的客户端连接解耦(CLI 退出后隧道仍运行)。
func NewManager(p *pool.Pool) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		pool:    p,
		ctx:     ctx,
		cancel:  cancel,
		tunnels: map[string]*Tunnel{},
	}
}

// Start 建立所有监听端。initCtx 只约束初始化(建连/绑定),成功后的生命周期
// 由 Manager 上下文决定。至少一个监听端成功才注册;全部失败时返回错误。
func (m *Manager) Start(initCtx context.Context, spec Spec, onEvent func(Event)) (*Tunnel, error) {
	norm, err := spec.normalize()
	if err != nil {
		return nil, err
	}
	seq := m.seq.Add(1)
	id := fmt.Sprintf("tun-%d", seq)
	ctx, cancel := context.WithCancel(m.ctx)
	t := &Tunnel{
		id: id, seq: seq, spec: norm, pool: m.pool,
		startedAt: time.Now(), ctx: ctx, cancel: cancel,
		onEvent: onEvent, done: make(chan struct{}),
	}

	switch norm.Direction {
	case DirectionForward:
		t.initForward()
	case DirectionReverse:
		t.initReverse(initCtx)
	}

	if t.countRunning() == 0 {
		cancel()
		t.closeAllListeners()
		return nil, t.startupError()
	}
	if err := initCtx.Err(); err != nil {
		cancel()
		t.closeAllListeners()
		return nil, fmt.Errorf("tunnel: 启动被取消: %w", err)
	}
	for _, ls := range t.listeners {
		switch norm.Direction {
		case DirectionForward:
			if ls.state != StateRunning {
				continue
			}
			t.wg.Add(1)
			go t.serveForward(ls)
		default:
			// 反向:初始失败的监听端也在后台按退避重试(至少一个成功的隧道才会注册)。
			t.wg.Add(1)
			go t.serveReverse(ls)
		}
	}
	go func() {
		t.wg.Wait()
		close(t.done)
	}()
	// 全部监听端就绪后再登记,保证 Manager.Stop/List 看到的是完整隧道。
	m.mu.Lock()
	if err := m.ctx.Err(); err != nil {
		m.mu.Unlock()
		t.stop()
		return nil, fmt.Errorf("tunnel: daemon 正在关闭: %w", err)
	}
	m.tunnels[id] = t
	m.mu.Unlock()
	return t, nil
}

// countRunning 统计处于 running 的监听端数量。
func (t *Tunnel) countRunning() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, ls := range t.listeners {
		if ls.state == StateRunning {
			n++
		}
	}
	return n
}

// startupError 汇总所有监听端的初始错误。
func (t *Tunnel) startupError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	msgs := make([]string, 0, len(t.listeners))
	for _, ls := range t.listeners {
		if ls.err != "" {
			msgs = append(msgs, ls.err)
		}
	}
	if len(msgs) == 0 {
		return fmt.Errorf("tunnel: 没有可用监听")
	}
	return fmt.Errorf("tunnel: 没有可用监听: %s", strings.Join(msgs, "; "))
}

// initForward 绑定本机监听端。每个端口一个 listener,多主机时按连接轮询。
func (t *Tunnel) initForward() {
	for off := 0; off < t.spec.ListenPorts.Len(); off++ {
		listenAddr := net.JoinHostPort(t.spec.BindHost, strconv.Itoa(t.spec.ListenPorts.From+off))
		targetAddr := net.JoinHostPort(t.spec.TargetHost, strconv.Itoa(t.spec.TargetPorts.From+off))
		ls := &listenerState{listen: listenAddr, target: targetAddr, state: StateRunning}
		if t.spec.Strategy == StrategyPerPort {
			ls.host = t.spec.Hosts[off%len(t.spec.Hosts)]
		}
		ln, err := net.Listen("tcp", listenAddr)
		if err != nil {
			ls.state = StateFailed
			ls.err = fmt.Sprintf("监听 %s: %v", listenAddr, err)
		} else {
			ls.ln = ln
			ls.listen = ln.Addr().String()
		}
		t.listeners = append(t.listeners, ls)
	}
}

// initReverse 在每台主机上注册每个端口的远端监听。并发建连,避免逐台串行等待。
func (t *Tunnel) initReverse(initCtx context.Context) {
	for _, host := range t.spec.Hosts {
		for off := 0; off < t.spec.ListenPorts.Len(); off++ {
			ls := &listenerState{
				host:   host,
				listen: net.JoinHostPort(t.spec.BindHost, strconv.Itoa(t.spec.ListenPorts.From+off)),
				target: net.JoinHostPort(t.spec.TargetHost, strconv.Itoa(t.spec.TargetPorts.From+off)),
				state:  StateFailed,
			}
			t.listeners = append(t.listeners, ls)
		}
	}

	type result struct {
		ls  *listenerState
		ln  net.Listener
		err error
	}
	results := make(chan result, len(t.listeners))
	for _, ls := range t.listeners {
		go func(ls *listenerState) {
			ln, err := openReverseListener(initCtx, t.pool, ls.host, ls.listen)
			results <- result{ls: ls, ln: ln, err: err}
		}(ls)
	}
	for range t.listeners {
		r := <-results
		if r.err != nil {
			r.ls.state = StateFailed
			r.ls.err = r.err.Error()
			continue
		}
		r.ls.state = StateRunning
		r.ls.ln = r.ln
	}
}

// openReverseListener 在 host 上请求远端监听 addr。直接使用 ssh.Client.Listen
// (内部发 tcpip-forward 全局请求),不占用 pool 的会话 channel 名额:转发 channel
// 不是 session channel,不受 sshd MaxSessions 限制,不应被默认 4 的会话并发卡住。
func openReverseListener(ctx context.Context, p *pool.Pool, host, addr string) (net.Listener, error) {
	c, err := p.Get(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("连接 %s: %w", host, err)
	}
	ln, err := c.Client().Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s 远端监听 %s: %w", host, addr, err)
	}
	return ln, nil
}

// serveForward 接受本机连接并转发。每个新连接按 round-robin 选主机,
// 选中的主机连接失败时依次尝试其余主机。
func (t *Tunnel) serveForward(ls *listenerState) {
	defer t.wg.Done()
	for {
		conn, err := ls.ln.Accept()
		if err != nil {
			if t.ctx.Err() != nil {
				return
			}
			t.setListenerState(ls, StateFailed, fmt.Sprintf("接受连接: %v", err))
			return
		}
		t.wg.Add(1)
		go func(c net.Conn) {
			defer t.wg.Done()
			t.forwardConn(ls, c)
		}(conn)
	}
}

// forwardConn 把一条本机连接转发到远端目标。
func (t *Tunnel) forwardConn(ls *listenerState, local net.Conn) {
	defer local.Close()

	hosts := t.spec.Hosts
	if ls.host != "" {
		// per_port:该监听端固定走这一台主机。
		hosts = []string{ls.host}
	}
	start := int(ls.rr.Add(1) - 1)
	if len(hosts) == 1 {
		start = 0
	}
	var lastErr error
	for i := 0; i < len(hosts); i++ {
		if t.ctx.Err() != nil {
			return
		}
		host := hosts[(start+i)%len(hosts)]
		c, err := t.pool.Get(t.ctx, host)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", host, err)
			continue
		}
		remote, err := c.Client().DialContext(t.ctx, "tcp", ls.target)
		if err != nil {
			lastErr = fmt.Errorf("%s → %s: %w", host, ls.target, err)
			continue
		}
		t.opened(ls, host)
		relay(t.ctx, local, remote)
		_ = remote.Close()
		t.closed(ls, host)
		return
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用主机")
	}
	t.emitError(ls, lastErr)
}

// serveReverse 接受远端监听上的连接并转发到本机目标。远端监听会随 SSH 连接
// 断开而失效,此时按退避自动重新注册(README §5.8 的透明重连延伸到隧道)。
func (t *Tunnel) serveReverse(ls *listenerState) {
	defer t.wg.Done()

	ln := ls.ln
	if ln == nil {
		t.setListenerState(ls, StateRetrying, ls.err)
		ln = t.reestablishReverse(ls)
		if ln == nil {
			return
		}
	}
	for {
		incoming, err := ln.Accept()
		if err != nil {
			if t.ctx.Err() != nil {
				return
			}
			t.setListenerState(ls, StateRetrying, fmt.Sprintf("远端监听断开: %v", err))
			newLn := t.reestablishReverse(ls)
			if newLn == nil {
				return
			}
			ln = newLn
			continue
		}
		t.wg.Add(1)
		go func(c net.Conn) {
			defer t.wg.Done()
			t.forwardReverse(ls, c)
		}(incoming)
	}
}

// reestablishReverse 循环重新建立远端监听。ctx 取消时返回 nil。
func (t *Tunnel) reestablishReverse(ls *listenerState) net.Listener {
	backoff := reverseRetryMin
	for {
		if t.ctx.Err() != nil {
			return nil
		}
		ln, err := openReverseListener(t.ctx, t.pool, ls.host, ls.listen)
		if err == nil {
			if t.ctx.Err() != nil {
				_ = ln.Close()
				return nil
			}
			t.mu.Lock()
			ls.ln = ln
			ls.state = StateRunning
			ls.err = ""
			t.mu.Unlock()
			t.emit(Event{
				TunnelID: t.id, Kind: EventListener, Host: ls.host,
				Listen: ls.listen, Target: ls.target, State: StateRunning,
			})
			return ln
		}
		if t.ctx.Err() != nil {
			return nil
		}
		t.setListenerState(ls, StateRetrying, err.Error())
		timer := time.NewTimer(backoff)
		select {
		case <-t.ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > reverseRetryMax {
			backoff = reverseRetryMax
		}
	}
}

// forwardReverse 把一条远端连接转发到本机目标。
func (t *Tunnel) forwardReverse(ls *listenerState, incoming net.Conn) {
	defer incoming.Close()
	var d net.Dialer
	target, err := d.DialContext(t.ctx, "tcp", ls.target)
	if err != nil {
		t.emitError(ls, fmt.Errorf("连接本机目标 %s: %w", ls.target, err))
		return
	}
	t.opened(ls, ls.host)
	relay(t.ctx, incoming, target)
	_ = target.Close()
	t.closed(ls, ls.host)
}

// closeWriter 由 TCP 连接与 ssh channel 共同实现(半关闭)。
type closeWriter interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}

// relay 双向拷贝数据,支持 TCP 风格的半关闭;ctx 取消(隧道停止)时关闭两端,
// 解除阻塞中的拷贝。
func relay(ctx context.Context, a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = a.Close()
			_ = b.Close()
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	wg.Wait()
	close(done)
}

// Stop 停止指定隧道并从表中移除。未知 id 返回 ErrNotFound。
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	t := m.tunnels[id]
	delete(m.tunnels, id)
	m.mu.Unlock()
	if t == nil {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	t.stop()
	return nil
}

// StopAll 停止全部隧道,返回按启动顺序排列的 id。
func (m *Manager) StopAll() []string {
	m.mu.Lock()
	ts := make([]*Tunnel, 0, len(m.tunnels))
	for _, t := range m.tunnels {
		ts = append(ts, t)
	}
	m.tunnels = map[string]*Tunnel{}
	m.mu.Unlock()

	sort.Slice(ts, func(i, j int) bool { return ts[i].seq < ts[j].seq })
	ids := make([]string, 0, len(ts))
	for _, t := range ts {
		ids = append(ids, t.id)
	}
	for _, t := range ts {
		t.stop()
	}
	return ids
}

// List 返回所有活动隧道快照,按启动顺序排列。
func (m *Manager) List() []Info {
	m.mu.Lock()
	ts := make([]*Tunnel, 0, len(m.tunnels))
	for _, t := range m.tunnels {
		ts = append(ts, t)
	}
	m.mu.Unlock()
	sort.Slice(ts, func(i, j int) bool { return ts[i].seq < ts[j].seq })
	out := make([]Info, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Info())
	}
	return out
}

// CloseAll 取消管理器上下文并停止全部隧道(daemon 关闭时调用)。
func (m *Manager) CloseAll() {
	m.cancel()
	_ = m.StopAll()
}
