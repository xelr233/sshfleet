package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/xelr233/sshfleet/internal/daemon"
	"github.com/xelr233/sshfleet/internal/protocol"
)

func newTunnelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tunnel",
		Short: "SSH 端口转发隧道(正向/反向,支持多主机与端口段)",
		Long: "管理 daemon 中的 SSH 端口转发隧道。\n\n" +
			"正向(forward)等同于 ssh -L:本机监听,经选中的 SSH 主机连往目标。\n" +
			"反向(reverse)等同于 ssh -R:在选中的远端主机上监听,连往本机目标。\n\n" +
			"隧道常驻 daemon:默认前台显示连接事件,Ctrl-C 会停止隧道;--detach 启动后立即返回,\n" +
			"之后用 sshf tunnel stop <id> 停止。用 sshf tunnel list 查看当前状态。",
	}
	cmd.AddCommand(
		newTunnelForwardCmd(),
		newTunnelReverseCmd(),
		newTunnelListCmd(),
		newTunnelStopCmd(),
	)
	return cmd
}

// tunnelStartFlags 是 forward / reverse 共用的标志集合。
type tunnelStartFlags struct {
	hosts    []string
	group    string
	listen   string
	to       string
	strategy string
	detach   bool
}

func (f *tunnelStartFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringSliceVar(&f.hosts, "host", nil, "SSH 主机(可多次 / 逗号分隔);正向为隧道出口,反向为监听所在主机")
	cmd.Flags().StringVar(&f.group, "group", "", "目标分组(hosts.yaml 中的 group),与 --host 取并集")
	cmd.Flags().StringVar(&f.listen, "listen", "", "监听地址: [地址:]端口 或 [地址:]起始端口-结束端口")
	cmd.Flags().StringVar(&f.to, "to", "", "目标地址: [地址:]端口 或 [地址:]起始端口-结束端口")
	cmd.Flags().StringVar(&f.strategy, "strategy", protocol.TunnelStrategyRoundRobin, "正向选路: round_robin(每连接轮询主机) / per_port(每个本地端口固定一台主机)")
	cmd.Flags().BoolVarP(&f.detach, "detach", "d", false, "启动后立即返回,隧道留在 daemon 中运行")
}

func newTunnelForwardCmd() *cobra.Command {
	f := &tunnelStartFlags{}
	cmd := &cobra.Command{
		Use:   "forward [--host h]... [--group g] --listen <地址:端口段> [--to <地址:端口段>]",
		Short: "正向隧道(ssh -L):本机监听 → SSH 主机 → 目标",
		Long: "正向隧道:在本机 --listen 地址上监听,经选中的 SSH 主机连往 --to 目标。\n\n" +
			"示例:\n" +
			"  sshf tunnel forward --host h1 --listen 127.0.0.1:8080 --to 80\n" +
			"      # 本机 127.0.0.1:8080 → h1 的 127.0.0.1:80\n\n" +
			"  sshf tunnel forward --group web --listen 127.0.0.1:8080 --to 80\n" +
			"      # 一个本机端口 → 一批机器:每个新连接按 round-robin 选一台主机,失败时尝试下一台\n\n" +
			"  sshf tunnel forward --group web --listen 127.0.0.1:8000-8009 --to 8000-8009\n" +
			"      # 客户端一定范围的端口 对接一批机器的同端口:按起点偏移一一对应,每个连接再轮询主机\n\n" +
			"  sshf tunnel forward --group web --strategy per_port --listen 127.0.0.1:8000-8001 --to 8000-8001\n" +
			"      # 每个本地端口固定到一台主机(按主机列表顺序),适合一段本地端口对接一批机器\n\n" +
			"说明:\n" +
			"  - --listen 不写地址时默认 127.0.0.1;写成 :8080 或 0.0.0.0:8080 表示监听所有网卡。\n" +
			"  - --to 缺省时端口同 --listen、地址为 127.0.0.1(--to 的地址是从 SSH 主机视角解析的)。\n" +
			"  - 端口段的两端数量必须一致(8000-8009 对应 9000-9009 即偏移映射)。\n" +
			"  - --strategy round_robin(默认):每个本地端口的连接在各主机间轮询,单连接失败时尝试下一台。\n" +
			"  - --strategy per_port:每个本地端口固定到一台主机(按主机顺序分配,端口多于主机时循环)。\n" +
			"  - 默认前台运行,输出连接事件,Ctrl-C 停止隧道;加 --detach 则留在 daemon 中,\n" +
			"    之后用 sshf tunnel stop <id> 停止。",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := f.params(protocol.DirectionForward)
			if err != nil {
				return err
			}
			return runTunnelStart(cmd, params, f.detach)
		},
	}
	f.bind(cmd)
	return cmd
}

func newTunnelReverseCmd() *cobra.Command {
	f := &tunnelStartFlags{}
	cmd := &cobra.Command{
		Use:   "reverse [--host h]... [--group g] --listen <地址:端口段> [--to <地址:端口段>]",
		Short: "反向隧道(ssh -R):远端监听 → 本机目标",
		Long: "反向隧道:在每台选中主机的 --listen 地址上监听,连往本机 --to 目标。\n\n" +
			"示例:\n" +
			"  sshf tunnel reverse --host h1 --listen 8080 --to 127.0.0.1:80\n" +
			"      # h1 的 127.0.0.1:8080 → 本机 127.0.0.1:80\n\n" +
			"  sshf tunnel reverse --group web --listen 0.0.0.0:8080 --to 127.0.0.1:80\n" +
			"      # 一批机器的同端口都监听 0.0.0.0:8080,统一连到本机 127.0.0.1:80\n\n" +
			"  sshf tunnel reverse --host h1 --listen 8000-8009 --to 127.0.0.1:8000-8009\n" +
			"      # 远端端口段与本机目标端口段按起点偏移一一对应\n\n" +
			"说明:\n" +
			"  - --listen 不写地址时默认 127.0.0.1;写成 :8080 或 0.0.0.0:8080 表示远端监听所有网卡\n" +
			"    (远端 sshd 需允许 GatewayPorts,否则可能只允许回环地址绑定)。\n" +
			"  - --to 缺省时端口同 --listen、地址为 127.0.0.1;--to 的地址是本机视角。\n" +
			"  - 远端 sshd 需开启 AllowTcpForwarding。远端监听随 SSH 连接断开后会自动重连并重新注册。\n" +
			"  - --strategy 仅对 forward 有效;反向隧道在每台选中主机上都监听。\n" +
			"  - 默认前台运行,输出连接事件,Ctrl-C 停止隧道;加 --detach 则留在 daemon 中。",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			params, err := f.params(protocol.DirectionReverse)
			if err != nil {
				return err
			}
			return runTunnelStart(cmd, params, f.detach)
		},
	}
	f.bind(cmd)
	return cmd
}

// params 把命令行标志解析成协议参数。
func (f *tunnelStartFlags) params(direction string) (protocol.TunnelStartParams, error) {
	var out protocol.TunnelStartParams
	if len(f.hosts) == 0 && strings.TrimSpace(f.group) == "" {
		return out, fmt.Errorf("tunnel %s: 需要 --host 或 --group", direction)
	}
	if strings.TrimSpace(f.listen) == "" {
		return out, fmt.Errorf("tunnel %s: 需要 --listen", direction)
	}

	strategy := strings.ToLower(strings.TrimSpace(f.strategy))
	if strategy == "" {
		strategy = protocol.TunnelStrategyRoundRobin
	}
	if direction == protocol.DirectionReverse && strategy != protocol.TunnelStrategyRoundRobin {
		return out, fmt.Errorf("tunnel reverse: --strategy 仅支持 %s(--strategy per_port 仅用于 forward)", protocol.TunnelStrategyRoundRobin)
	}

	listenHost, listenPorts, hasHost, err := parseTunnelEndpoint(f.listen)
	if err != nil {
		return out, fmt.Errorf("解析 --listen: %w", err)
	}
	switch {
	case !hasHost:
		listenHost = "127.0.0.1"
	case strings.TrimSpace(listenHost) == "":
		// 显式写成 :8080 时按惯例表示所有网卡。
		listenHost = "0.0.0.0"
	}

	targetHost := "127.0.0.1"
	targetPorts := listenPorts
	if strings.TrimSpace(f.to) != "" {
		host, ports, _, err := parseTunnelEndpoint(f.to)
		if err != nil {
			return out, fmt.Errorf("解析 --to: %w", err)
		}
		if strings.TrimSpace(host) != "" {
			targetHost = host
		}
		targetPorts = ports
	}
	if tunnelRangeCount(listenPorts) != tunnelRangeCount(targetPorts) {
		return out, fmt.Errorf("--listen 端口数量(%d)与 --to 端口数量(%d)不一致,需按起点偏移一一对应",
			tunnelRangeCount(listenPorts), tunnelRangeCount(targetPorts))
	}

	out = protocol.TunnelStartParams{
		Direction:   direction,
		Strategy:    strategy,
		Sel:         protocol.HostSel{Hosts: f.hosts, Group: f.group},
		BindHost:    listenHost,
		ListenPorts: listenPorts,
		TargetHost:  targetHost,
		TargetPorts: targetPorts,
	}
	return out, nil
}

// parseTunnelEndpoint 解析 [地址:]端口[-端口]。hasHost 表示是否显式写了地址部分
// (包括 :8080 这种空地址)。"8080" 与 "8000-8009" 都不带地址。
func parseTunnelEndpoint(raw string) (host string, ports protocol.PortRange, hasHost bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ports, false, fmt.Errorf("地址不能为空")
	}
	portPart := s
	switch {
	case strings.HasPrefix(s, "["):
		h, p, splitErr := net.SplitHostPort(s)
		if splitErr != nil {
			return "", ports, false, fmt.Errorf("地址 %q 非法(IPv6 请写成 [::1]:8080)", raw)
		}
		host, portPart, hasHost = h, p, true
	case strings.Contains(s, ":"):
		h, p, splitErr := net.SplitHostPort(s)
		if splitErr != nil {
			return "", ports, false, fmt.Errorf("地址 %q 非法(IPv6 请写成 [::1]:8080)", raw)
		}
		host, portPart, hasHost = h, p, true
	}
	ports, err = parseTunnelPortRange(portPart)
	if err != nil {
		return host, protocol.PortRange{}, hasHost, fmt.Errorf("端口 %q: %w", portPart, err)
	}
	return host, ports, hasHost, nil
}

func parseTunnelPortRange(s string) (protocol.PortRange, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return protocol.PortRange{}, fmt.Errorf("端口不能为空")
	}
	parts := strings.Split(s, "-")
	if len(parts) > 2 {
		return protocol.PortRange{}, fmt.Errorf("格式应为 端口 或 起始端口-结束端口")
	}
	from, err := parseTunnelPort(parts[0])
	if err != nil {
		return protocol.PortRange{}, err
	}
	to := from
	if len(parts) == 2 {
		to, err = parseTunnelPort(parts[1])
		if err != nil {
			return protocol.PortRange{}, err
		}
		if to < from {
			return protocol.PortRange{}, fmt.Errorf("结束端口 %d 小于起始端口 %d", to, from)
		}
	}
	return protocol.PortRange{From: from, To: to}, nil
}

func parseTunnelPort(s string) (int, error) {
	s = strings.TrimSpace(s)
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("%q 不是合法端口号", s)
	}
	if n < 1 || n > 65535 {
		return 0, fmt.Errorf("端口 %d 越界(需在 1-65535)", n)
	}
	return n, nil
}

func tunnelRangeCount(r protocol.PortRange) int {
	to := r.To
	if to == 0 {
		to = r.From
	}
	if to < r.From {
		return 0
	}
	return to - r.From + 1
}

func portRangeText(r protocol.PortRange) string {
	if r.To == 0 || r.To == r.From {
		return strconv.Itoa(r.From)
	}
	return fmt.Sprintf("%d-%d", r.From, r.To)
}

func newTunnelListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出活动隧道及逐监听端状态",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := ensureDaemon(cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			resp, err := doReq(c, cmd, protocol.CmdTunnelList, nil)
			if err != nil {
				return err
			}
			var res protocol.TunnelListResult
			if err := resp.Bind(&res); err != nil {
				return err
			}
			printTunnelList(cmd, &res)
			return nil
		},
	}
}

func newTunnelStopCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "stop [tunnel_id]",
		Short: "停止隧道(--all 停止全部)",
		Args:  rangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !all {
				return fmt.Errorf("tunnel stop: 需要 <tunnel_id>,或用 --all 停止全部")
			}
			if len(args) > 0 && all {
				return fmt.Errorf("tunnel stop: --all 时不要指定 tunnel_id")
			}
			c, err := ensureDaemon(cmd)
			if err != nil {
				return err
			}
			defer c.Close()

			params := protocol.TunnelStopParams{All: all}
			if len(args) == 1 {
				params.TunnelID = args[0]
			}
			resp, err := doReq(c, cmd, protocol.CmdTunnelStop, params)
			if err != nil {
				return err
			}
			var res protocol.TunnelStopResult
			if err := resp.Bind(&res); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(res.Stopped) == 0 {
				fmt.Fprintln(out, "无活动隧道")
				return nil
			}
			fmt.Fprintf(out, "已停止隧道: %s\n", strings.Join(res.Stopped, ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "停止全部隧道")
	return cmd
}

// runTunnelStart 请求 daemon 开启隧道。默认用 Stream 持续接收事件,直到 Ctrl-C
// (停止隧道)或连接断开;detach 时只等启动结果。
func runTunnelStart(cmd *cobra.Command, params protocol.TunnelStartParams, detach bool) error {
	c, err := ensureDaemon(cmd)
	if err != nil {
		return err
	}
	defer c.Close()

	if detach {
		resp, err := c.Do(cmd.Context(), protocol.CmdTunnelStart, params)
		if err != nil {
			return err
		}
		if err := resp.Err(); err != nil {
			return err
		}
		var res protocol.TunnelStartResult
		if err := resp.Bind(&res); err != nil {
			return err
		}
		printTunnelStart(cmd, &res)
		return nil
	}

	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	var (
		startErr error
		startRes protocol.TunnelStartResult
		started  bool
	)
	streamErr := c.Stream(ctx, protocol.CmdTunnelStart, params,
		func(ev *protocol.Event) {
			if ev.Event != protocol.EventTunnel {
				return
			}
			var te protocol.TunnelEvent
			if err := ev.Bind(&te); err == nil {
				printTunnelEvent(cmd, &te)
			}
		},
		func(resp *protocol.Response) {
			if err := resp.Err(); err != nil {
				startErr = err
				cancel() // 启动失败,结束 Stream 等待
				return
			}
			if err := resp.Bind(&startRes); err != nil {
				startErr = err
				cancel()
				return
			}
			started = true
			printTunnelStart(cmd, &startRes)
		})

	if startErr != nil {
		return startErr
	}
	if !started {
		if cmd.Context().Err() != nil {
			return nil
		}
		if streamErr != nil {
			return streamErr
		}
		return fmt.Errorf("tunnel: 未收到启动结果")
	}

	// 已拿到隧道 id。Stream 结束只可能因为 Ctrl-C(ctx 取消)或事件连接断开。
	if cmd.Context().Err() != nil {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := stopTunnelByID(stopCtx, startRes.TunnelID); err != nil {
			return fmt.Errorf("停止隧道 %s: %w", startRes.TunnelID, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "隧道 %s 已停止\n", startRes.TunnelID)
		return nil
	}

	fmt.Fprintf(cmd.ErrOrStderr(),
		"事件连接已断开;隧道 %s 仍在 daemon 中运行,可用 sshf tunnel stop %s 停止\n",
		startRes.TunnelID, startRes.TunnelID)
	if streamErr != nil {
		return streamErr
	}
	return nil
}

// stopTunnelByID 用一条新连接停止隧道(原事件连接在 Ctrl-C 时已被关闭)。
func stopTunnelByID(ctx context.Context, id string) error {
	c, err := daemon.Dial()
	if err != nil {
		return err
	}
	defer c.Close()
	resp, err := c.Do(ctx, protocol.CmdTunnelStop, protocol.TunnelStopParams{TunnelID: id})
	if err != nil {
		return err
	}
	return resp.Err()
}

func printTunnelStart(cmd *cobra.Command, res *protocol.TunnelStartResult) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "隧道 %s 已启动,状态 %s\n", res.TunnelID, res.State)
	for _, l := range res.Listeners {
		fmt.Fprintf(out, "  %s -> %s  [%s]", tunnelEndpointLabel(l.Host, l.Listen), l.Target, l.State)
		if l.Err != "" {
			fmt.Fprintf(out, "  %s", l.Err)
		}
		fmt.Fprintln(out)
	}
}

func printTunnelList(cmd *cobra.Command, res *protocol.TunnelListResult) {
	out := cmd.OutOrStdout()
	if len(res.Tunnels) == 0 {
		fmt.Fprintln(out, "无活动隧道")
		return
	}
	for _, t := range res.Tunnels {
		route := ""
		if t.Direction == protocol.DirectionForward && t.Strategy != "" {
			route = "  选路 " + t.Strategy
		}
		fmt.Fprintf(out, "%s  [%s]  状态 %s%s  主机 %s  运行 %s  连接 %d(累计 %d)\n",
			t.TunnelID, t.Direction, t.State, route, strings.Join(t.Hosts, ","),
			t.Elapsed, t.Active, t.Total)
		fmt.Fprintf(out, "  监听端口 %s -> 目标 %s:%s\n",
			portRangeText(t.ListenPorts), t.TargetHost, portRangeText(t.TargetPorts))
		for _, l := range t.Listeners {
			fmt.Fprintf(out, "  - %s -> %s  [%s] 连接 %d(累计 %d)",
				tunnelEndpointLabel(l.Host, l.Listen), l.Target, l.State, l.Active, l.Total)
			if l.Err != "" {
				fmt.Fprintf(out, "  %s", l.Err)
			}
			fmt.Fprintln(out)
		}
	}
}

func printTunnelEvent(cmd *cobra.Command, ev *protocol.TunnelEvent) {
	out := cmd.OutOrStdout()
	switch ev.Kind {
	case "open":
		fmt.Fprintf(out, "  + 连接 %s -> %s\n", tunnelEndpointLabel(ev.Host, ev.Listen), ev.Target)
	case "close":
		fmt.Fprintf(out, "  - 关闭 %s -> %s\n", tunnelEndpointLabel(ev.Host, ev.Listen), ev.Target)
	case "listener":
		fmt.Fprintf(out, "  ! 监听 %s -> %s: %s", tunnelEndpointLabel(ev.Host, ev.Listen), ev.Target, ev.State)
		if ev.Err != "" {
			fmt.Fprintf(out, "(%s)", ev.Err)
		}
		fmt.Fprintln(out)
	case "error":
		fmt.Fprintf(cmd.ErrOrStderr(), "  ! 转发失败 %s -> %s: %s\n",
			tunnelEndpointLabel(ev.Host, ev.Listen), ev.Target, ev.Err)
	}
}

// tunnelEndpointLabel 把主机名(可选)与监听地址拼成一行。
func tunnelEndpointLabel(host, listen string) string {
	if host == "" {
		return listen
	}
	return host + " " + listen
}
