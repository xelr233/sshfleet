package protocol

import "time"

// 本文件定义各命令的参数与结果类型。它们是 daemon 与客户端的完整契约,
// 参数类型与 CmdXxx 同名加 Params 后缀,结果类型加 Result 后缀。

// HostSel 是一组主机选择条件:显式主机名列表,或一个 group(二者可并用,取并集)。
type HostSel struct {
	Hosts []string `json:"hosts,omitempty"`
	Group string   `json:"group,omitempty"`
}

// ---- status ----

// StatusResult 是 status 命令的结果。
type StatusResult struct {
	Version string        `json:"version"`
	Uptime  string        `json:"uptime"`
	Pool    []PoolHost    `json:"pool"`
	Tasks   []TaskSummary `json:"tasks"`
}

// PoolHost 描述一台主机的池内连接状态。
type PoolHost struct {
	Host       string    `json:"host"`
	Connected  bool      `json:"connected"`
	Channels   int       `json:"channels"`  // 当前占用的 channel 数
	DialedAt   time.Time `json:"dialed_at"` // 本连接的建立时间
	Reconnects int       `json:"reconnects"`
}

// TaskSummary 描述一个活动任务(batch / distribute 等)。
type TaskSummary struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
}

// ---- exec ----

// ExecParams 是 exec 命令的参数。
type ExecParams struct {
	Host    string        `json:"host"`
	Command string        `json:"command"`
	Timeout time.Duration `json:"timeout,omitempty"` // 0 = 用 daemon 默认
	// Shell 覆盖主机配置里的 shell 设定(空 = 用主机配置,通常为 auto)。
	Shell string `json:"shell,omitempty"`
}

// ExecResult 是单机执行结果。
type ExecResult struct {
	Host     string `json:"host"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	Duration string `json:"duration"`
	Err      string `json:"err,omitempty"` // 连接/通道层错误时非空(区别于命令自身的非零退出码)
}

// ---- batch ----

// BatchParams 是 batch 命令的参数。
type BatchParams struct {
	Sel         HostSel       `json:"sel"`
	Command     string        `json:"command"`
	Concurrency int           `json:"concurrency,omitempty"` // 0 = 默认 5
	Timeout     time.Duration `json:"timeout,omitempty"`     // 单机超时
	// Shell 覆盖各主机的 shell 设定(空 = 各用自己主机配置里的值)。
	Shell string `json:"shell,omitempty"`
}

// BatchResult 是多机执行结果:逐机结果数组 + 汇总。
type BatchResult struct {
	Results []ExecResult `json:"results"`
	Total   int          `json:"total"`
	OK      int          `json:"ok"`
	Failed  int          `json:"failed"`
	Elapsed string       `json:"elapsed"`
}

// ---- distribute ----

// DistStartParams 是 dist_start 命令的参数。
type DistStartParams struct {
	Sel         HostSel `json:"sel"`
	LocalPath   string  `json:"local_path"`
	RemotePath  string  `json:"remote_path"`
	Concurrency int     `json:"concurrency,omitempty"`
	Resume      bool    `json:"resume,omitempty"`
}

// DistStartResult 返回分发的任务 id。
type DistStartResult struct {
	TaskID string `json:"task_id"`
	Total  int    `json:"total"`
}

// DistStatusParams 是 dist_status / dist_cancel 的参数。
type DistStatusParams struct {
	TaskID string `json:"task_id"`
}

// DistStatusResult 是逐机进度。
type DistStatusResult struct {
	TaskID string          `json:"task_id"`
	State  string          `json:"state"` // running / done / canceled
	Hosts  []DistHostState `json:"hosts"`
	Done   int             `json:"done"`
	Failed int             `json:"failed"`
}

// DistHostState 是单机的分发状态。offset / total 支持断点续传。
type DistHostState struct {
	Host   string `json:"host"`
	State  string `json:"state"` // pending / running / done / failed
	Offset int64  `json:"offset"`
	Total  int64  `json:"total"`
	Err    string `json:"err,omitempty"`
}

// ---- sftp ----

// SFTPParams 是 sftp_put / sftp_get 的参数。
type SFTPParams struct {
	Host   string `json:"host"`
	Local  string `json:"local"`
	Remote string `json:"remote"`
}

// SFTPResult 是传输结果。
type SFTPResult struct {
	Host     string `json:"host"`
	Bytes    int64  `json:"bytes"`
	Duration string `json:"duration"`
	Err      string `json:"err,omitempty"`
}

// SFTPProgress 是 sftp_put / sftp_get 的进度事件负载(EventProgress)。
type SFTPProgress struct {
	Host  string `json:"host"`
	Bytes int64  `json:"bytes"` // 已传字节
	Total int64  `json:"total"` // 总字节(<=0 表示未知)
}

// ---- hosts test ----

// HostsTestParams 是 hosts_test 的参数:要检查的主机集合。
type HostsTestParams struct {
	Sel HostSel `json:"sel"`
}

// HostsTestResult 是逐机连通性检查结果。
type HostsTestResult struct {
	Hosts []HostTestState `json:"hosts"`
}

// HostTestState 是单台主机的连通性结果。
type HostTestState struct {
	Host    string `json:"host"`
	OK      bool   `json:"ok"`
	Latency string `json:"latency,omitempty"` // 建连(含认证)耗时
	Err     string `json:"err,omitempty"`
}

// ---- session ----

// SessionOpenParams 是 session_open 的参数。
type SessionOpenParams struct {
	Host string `json:"host"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

// SessionOpenResult 返回新会话 id。
type SessionOpenResult struct {
	SessionID string `json:"session_id"`
}

// SessionSendParams 是 session_send 的参数。
type SessionSendParams struct {
	SessionID string `json:"session_id"`
	Input     string `json:"input"`
}

// SessionOutput 是会话输出的推送事件负载(EventOutput)。
// 会话输出可能很长,故用事件流式推送而非塞进响应(README §5.2)。
type SessionOutput struct {
	SessionID string `json:"session_id"`
	Data      string `json:"data"`
}

// SessionCloseParams 是 session_close 的参数。
type SessionCloseParams struct {
	SessionID string `json:"session_id"`
}

// SessionListResult 是 session_list 的结果。
type SessionListResult struct {
	Sessions []SessionInfo `json:"sessions"`
}

// SessionInfo 描述一个活动会话。
type SessionInfo struct {
	SessionID string    `json:"session_id"`
	Host      string    `json:"host"`
	OpenedAt  time.Time `json:"opened_at"`
	Idle      string    `json:"idle"`
}

// ---- tail ----

// TailStartParams 是 tail_start 的参数。
type TailStartParams struct {
	Host string `json:"host"`
	Path string `json:"path"`
	// TaskID 非空时重连到已有 tail 任务(而不是新建)。配合 Since 回放缓冲行。
	TaskID string `json:"task_id,omitempty"`
	// Since 只回放 seq > Since 的缓冲行,用于客户端断线重连不丢已推事件
	// (README §9 M4 验收)。0 表示从头回放缓冲区内的所有行。
	Since int64 `json:"since,omitempty"`
}

// TailStartResult 返回 tail 任务 id。
type TailStartResult struct {
	TaskID string `json:"task_id"`
}

// TailLine 是 tail 行推送事件负载(EventTailLine)。
type TailLine struct {
	TaskID string `json:"task_id"`
	Seq    int64  `json:"seq"`
	Line   string `json:"line"`
}

// TailStopParams 是 tail_stop 的参数。
type TailStopParams struct {
	TaskID string `json:"task_id"`
}

// ---- tunnel ----

// 隧道方向取值(TunnelStartParams.Direction)。
const (
	DirectionForward = "forward"
	DirectionReverse = "reverse"
)

// 正向隧道的选路策略(TunnelStartParams.Strategy)。
const (
	// TunnelStrategyRoundRobin 每个本地端口的连接在主机间轮询(默认)。
	TunnelStrategyRoundRobin = "round_robin"
	// TunnelStrategyPerPort 每个本地端口固定到一台主机(按主机列表顺序分配)。
	TunnelStrategyPerPort = "per_port"
)

// PortRange 是闭区间端口段 [From, To]。To 为 0 时等同 From(单端口)。
type PortRange struct {
	From int `json:"from"`
	To   int `json:"to,omitempty"`
}

// TunnelStartParams 是 tunnel_start 的参数。
//
// 两种方向共用一套字段:
//   - forward: Listen 在本机监听,经选中的 SSH 主机连往 TargetHost:TargetPort。
//     多台主机时每个新连接按 round-robin 选主机;范围按偏移一一对应。
//   - reverse: 在每台选中主机的 BindHost 上监听,连往本机 TargetHost:TargetPort。
type TunnelStartParams struct {
	Direction   string    `json:"direction"`          // forward / reverse
	Strategy    string    `json:"strategy,omitempty"` // forward: round_robin / per_port(缺省 round_robin)
	Sel         HostSel   `json:"sel"`
	BindHost    string    `json:"bind_host,omitempty"` // 缺省 127.0.0.1
	ListenPorts PortRange `json:"listen_ports"`
	TargetHost  string    `json:"target_host,omitempty"` // 缺省 127.0.0.1
	TargetPorts PortRange `json:"target_ports"`          // 缺省同 listen_ports
}

// TunnelStartResult 是 tunnel_start 的结果。部分监听失败时仍会启动成功
// (State=degraded),失败原因在逐个 Listener 的 Err 中。
type TunnelStartResult struct {
	TunnelID  string           `json:"tunnel_id"`
	State     string           `json:"state"` // running / degraded
	Listeners []TunnelListener `json:"listeners"`
}

// TunnelListener 是一个监听端的状态。
type TunnelListener struct {
	Host   string `json:"host,omitempty"` // 反向监听所在主机;正向监听为 ""
	Listen string `json:"listen"`         // 监听地址
	Target string `json:"target"`         // 目标地址(正向为 SSH 主机侧地址,反向为本机地址)
	State  string `json:"state"`          // running / retrying / failed
	Err    string `json:"err,omitempty"`
	Active int    `json:"active"` // 当前活动连接数
	Total  int64  `json:"total"`  // 累计转发连接数
}

// TunnelInfo 是 tunnel_list 中的一条隧道。
type TunnelInfo struct {
	TunnelID    string           `json:"tunnel_id"`
	Direction   string           `json:"direction"`
	Strategy    string           `json:"strategy,omitempty"`
	State       string           `json:"state"` // running / degraded / failed
	Hosts       []string         `json:"hosts"`
	BindHost    string           `json:"bind_host"`
	ListenPorts PortRange        `json:"listen_ports"`
	TargetHost  string           `json:"target_host"`
	TargetPorts PortRange        `json:"target_ports"`
	StartedAt   time.Time        `json:"started_at"`
	Elapsed     string           `json:"elapsed"`
	Active      int              `json:"active"`
	Total       int64            `json:"total"`
	Listeners   []TunnelListener `json:"listeners"`
}

// TunnelListResult 是 tunnel_list 的结果。
type TunnelListResult struct {
	Tunnels []TunnelInfo `json:"tunnels"`
}

// TunnelStopParams 是 tunnel_stop 的参数:指定 TunnelID,或 All 停止全部。
type TunnelStopParams struct {
	TunnelID string `json:"tunnel_id,omitempty"`
	All      bool   `json:"all,omitempty"`
}

// TunnelStopResult 返回被停止的隧道 id。
type TunnelStopResult struct {
	Stopped []string `json:"stopped"`
}

// TunnelEvent 是隧道事件负载(EventTunnel)。
type TunnelEvent struct {
	TunnelID string `json:"tunnel_id"`
	Kind     string `json:"kind"` // open / close / listener / error
	Host     string `json:"host,omitempty"`
	Listen   string `json:"listen,omitempty"`
	Target   string `json:"target,omitempty"`
	State    string `json:"state,omitempty"` // listener 事件:监听端状态
	Err      string `json:"err,omitempty"`
}
