package main

import (
	"testing"

	"github.com/xelr233/sshfleet/internal/protocol"
)

func TestParseTunnelEndpoint(t *testing.T) {
	cases := []struct {
		raw     string
		host    string
		from    int
		to      int
		hasHost bool
	}{
		{"8080", "", 8080, 8080, false},
		{"8000-8009", "", 8000, 8009, false},
		{"127.0.0.1:8080", "127.0.0.1", 8080, 8080, true},
		{":8080", "", 8080, 8080, true},
		{"0.0.0.0:8000-8002", "0.0.0.0", 8000, 8002, true},
		{"[::1]:8080", "::1", 8080, 8080, true},
		{"localhost:80", "localhost", 80, 80, true},
	}
	for _, tc := range cases {
		host, ports, hasHost, err := parseTunnelEndpoint(tc.raw)
		if err != nil {
			t.Fatalf("parseTunnelEndpoint(%q): %v", tc.raw, err)
		}
		if host != tc.host || ports.From != tc.from || ports.To != tc.to || hasHost != tc.hasHost {
			t.Fatalf("parseTunnelEndpoint(%q) = (%q, %+v, %v), want (%q, {%d,%d}, %v)",
				tc.raw, host, ports, hasHost, tc.host, tc.from, tc.to, tc.hasHost)
		}
	}

	for _, raw := range []string{
		"", "abc", "0", "65536", "9000-8000", "8000-8001-8002",
		"127.0.0.1:abc", "127.0.0.1:70000", "[::1]8080", "a:b:c",
	} {
		if _, _, _, err := parseTunnelEndpoint(raw); err == nil {
			t.Fatalf("parseTunnelEndpoint(%q) 应报错", raw)
		}
	}
}

func TestTunnelFlagsParamsDefaults(t *testing.T) {
	// 仅写端口:监听地址默认 127.0.0.1,目标端口同监听端口、地址 127.0.0.1。
	f := &tunnelStartFlags{hosts: []string{"h1"}, listen: "8080"}
	p, err := f.params(protocol.DirectionForward)
	if err != nil {
		t.Fatalf("params: %v", err)
	}
	if p.Direction != "forward" || p.BindHost != "127.0.0.1" || p.TargetHost != "127.0.0.1" {
		t.Fatalf("缺省填补不符: %+v", p)
	}
	if p.Strategy != protocol.TunnelStrategyRoundRobin {
		t.Fatalf("Strategy 缺省应为 round_robin: %q", p.Strategy)
	}
	if p.ListenPorts.From != 8080 || p.ListenPorts.To != 8080 ||
		p.TargetPorts.From != 8080 || p.TargetPorts.To != 8080 {
		t.Fatalf("端口缺省不符: %+v", p)
	}
	if p.Sel.Group != "" || len(p.Sel.Hosts) != 1 || p.Sel.Hosts[0] != "h1" {
		t.Fatalf("主机选择不符: %+v", p.Sel)
	}

	// :8080 表示所有网卡。
	f = &tunnelStartFlags{group: "web", listen: ":8080"}
	p, err = f.params(protocol.DirectionReverse)
	if err != nil {
		t.Fatalf("params: %v", err)
	}
	if p.BindHost != "0.0.0.0" || p.Sel.Group != "web" {
		t.Fatalf(":8080 应映射到 0.0.0.0: %+v", p)
	}

	// 端口段 + 不同的目标端口段/主机。
	f = &tunnelStartFlags{hosts: []string{"h1"}, listen: "127.0.0.1:8000-8009", to: "localhost:9000-9009"}
	p, err = f.params(protocol.DirectionForward)
	if err != nil {
		t.Fatalf("params: %v", err)
	}
	if p.BindHost != "127.0.0.1" || p.TargetHost != "localhost" {
		t.Fatalf("地址解析不符: %+v", p)
	}
	if p.ListenPorts.From != 8000 || p.ListenPorts.To != 8009 ||
		p.TargetPorts.From != 9000 || p.TargetPorts.To != 9009 {
		t.Fatalf("端口段解析不符: %+v", p)
	}

	// per_port 策略透传;反向隧道只接受 round_robin。
	f = &tunnelStartFlags{hosts: []string{"h1"}, listen: "8000-8001", strategy: "per_port"}
	p, err = f.params(protocol.DirectionForward)
	if err != nil {
		t.Fatalf("params per_port: %v", err)
	}
	if p.Strategy != protocol.TunnelStrategyPerPort {
		t.Fatalf("per_port 未透传: %q", p.Strategy)
	}
	if _, err := f.params(protocol.DirectionReverse); err == nil {
		t.Fatal("反向隧道应拒绝 per_port 策略")
	}
}

func TestTunnelFlagsParamsErrors(t *testing.T) {
	cases := []*tunnelStartFlags{
		{listen: "8080"},        // 缺主机/分组
		{hosts: []string{"h1"}}, // 缺 --listen
		{hosts: []string{"h1"}, listen: "8000-8009", to: "80"},   // 端口数量不一致
		{hosts: []string{"h1"}, listen: "nonsense"},              // 非法端口
		{hosts: []string{"h1"}, listen: "8080", to: "127.0.0.1"}, // 非法 --to
	}
	for i, f := range cases {
		if _, err := f.params(protocol.DirectionForward); err == nil {
			t.Fatalf("case[%d] 应报错: %+v", i, f)
		}
	}
}
