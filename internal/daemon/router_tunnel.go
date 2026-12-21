package daemon

import (
	"context"
	"errors"

	"github.com/xelr233/sshfleet/internal/humanize"
	"github.com/xelr233/sshfleet/internal/protocol"
	"github.com/xelr233/sshfleet/internal/tunnel"
)

// tunnelStart 开启一条正向/反向隧道。隧道在 daemon 中常驻:发起请求的 CLI
// 退出后仍会运行(连接断开只取消事件订阅),需 tunnel_stop 显式停止。
func (r *Router) tunnelStart(ctx context.Context, req *protocol.Request, conn Conn) (*protocol.Response, error) {
	var p protocol.TunnelStartParams
	if err := req.Bind(&p); err != nil {
		return protocol.Fail(req.ID, protocol.CodeBadRequest, "%v", err), nil
	}
	hosts, err := r.resolve(p.Sel)
	if err != nil {
		return protocol.Fail(req.ID, protocol.CodeBadRequest, "%v", err), nil
	}

	spec := tunnel.Spec{
		Direction: p.Direction,
		Strategy:  p.Strategy,
		Hosts:     hosts,
		BindHost:  p.BindHost,
		ListenPorts: tunnel.PortRange{
			From: p.ListenPorts.From, To: p.ListenPorts.To,
		},
		TargetHost: p.TargetHost,
		TargetPorts: tunnel.PortRange{
			From: p.TargetPorts.From, To: p.TargetPorts.To,
		},
	}
	onEvent := func(ev tunnel.Event) {
		if conn != nil {
			_ = conn.Event(req.ID, protocol.EventTunnel, toProtocolTunnelEvent(ev))
		}
	}
	t, err := r.tunnels.Start(ctx, spec, onEvent)
	if err != nil {
		code := protocol.CodeUpstream
		if errors.Is(err, tunnel.ErrInvalidSpec) {
			code = protocol.CodeBadRequest
		}
		return protocol.Fail(req.ID, code, "%v", err), nil
	}

	// 连接断开时取消事件订阅,避免继续向死连接推送;隧道本身继续运行。
	if conn != nil {
		id := t.ID()
		conn.AddSub("tunnel:"+id, func() { t.SetOnEvent(nil) })
	}
	if r.onTaskStart != nil {
		r.onTaskStart()
	}
	return protocol.OK(req.ID, toTunnelStartResult(t.Info()))
}

// tunnelStop 停止一条或全部隧道。停止后对应活动任务计数减一。
func (r *Router) tunnelStop(req *protocol.Request, conn Conn) (*protocol.Response, error) {
	var p protocol.TunnelStopParams
	if err := req.Bind(&p); err != nil {
		return protocol.Fail(req.ID, protocol.CodeBadRequest, "%v", err), nil
	}

	if p.All {
		ids := r.tunnels.StopAll()
		for _, id := range ids {
			if conn != nil {
				conn.DelSub("tunnel:" + id)
			}
			if r.onTaskEnd != nil {
				r.onTaskEnd()
			}
		}
		return protocol.OK(req.ID, protocol.TunnelStopResult{Stopped: ids})
	}
	if p.TunnelID == "" {
		return protocol.Fail(req.ID, protocol.CodeBadRequest, "tunnel_stop 需要 tunnel_id,或 all=true 停止全部"), nil
	}
	if err := r.tunnels.Stop(p.TunnelID); err != nil {
		code := protocol.CodeInternal
		if errors.Is(err, tunnel.ErrNotFound) {
			code = protocol.CodeNotFound
		}
		return protocol.Fail(req.ID, code, "%v", err), nil
	}
	if conn != nil {
		conn.DelSub("tunnel:" + p.TunnelID)
	}
	if r.onTaskEnd != nil {
		r.onTaskEnd()
	}
	return protocol.OK(req.ID, protocol.TunnelStopResult{Stopped: []string{p.TunnelID}})
}

// tunnelList 返回活动隧道及逐监听端状态。
func (r *Router) tunnelList() *protocol.TunnelListResult {
	infos := r.tunnels.List()
	out := make([]protocol.TunnelInfo, 0, len(infos))
	for _, in := range infos {
		out = append(out, toProtocolTunnelInfo(in))
	}
	return &protocol.TunnelListResult{Tunnels: out}
}

func toProtocolPortRange(r tunnel.PortRange) protocol.PortRange {
	return protocol.PortRange{From: r.From, To: r.To}
}

func toProtocolTunnelListener(li tunnel.ListenerInfo) protocol.TunnelListener {
	return protocol.TunnelListener{
		Host: li.Host, Listen: li.Listen, Target: li.Target,
		State: li.State, Err: li.Err, Active: li.Active, Total: li.Total,
	}
}

func toProtocolTunnelInfo(in tunnel.Info) protocol.TunnelInfo {
	out := protocol.TunnelInfo{
		TunnelID:    in.ID,
		Direction:   in.Direction,
		Strategy:    in.Strategy,
		State:       in.State,
		Hosts:       append([]string(nil), in.Hosts...),
		BindHost:    in.BindHost,
		ListenPorts: toProtocolPortRange(in.ListenPorts),
		TargetHost:  in.TargetHost,
		TargetPorts: toProtocolPortRange(in.TargetPorts),
		StartedAt:   in.StartedAt,
		Elapsed:     humanize.Duration(in.Elapsed),
		Active:      in.Active,
		Total:       in.Total,
		Listeners:   make([]protocol.TunnelListener, 0, len(in.Listeners)),
	}
	for _, li := range in.Listeners {
		out.Listeners = append(out.Listeners, toProtocolTunnelListener(li))
	}
	return out
}

func toTunnelStartResult(in tunnel.Info) protocol.TunnelStartResult {
	info := toProtocolTunnelInfo(in)
	return protocol.TunnelStartResult{
		TunnelID:  info.TunnelID,
		State:     info.State,
		Listeners: info.Listeners,
	}
}

func toProtocolTunnelEvent(ev tunnel.Event) protocol.TunnelEvent {
	return protocol.TunnelEvent{
		TunnelID: ev.TunnelID, Kind: ev.Kind, Host: ev.Host,
		Listen: ev.Listen, Target: ev.Target, State: ev.State, Err: ev.Err,
	}
}
