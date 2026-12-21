package tunnel

import (
	"errors"
	"strings"
	"testing"
)

func TestSpecNormalizeDefaults(t *testing.T) {
	got, err := (Spec{
		Direction:   " Forward ",
		Hosts:       []string{"b", "a", "b"},
		ListenPorts: PortRange{From: 8080},
	}).normalize()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if got.Direction != DirectionForward || got.BindHost != "127.0.0.1" || got.TargetHost != "127.0.0.1" {
		t.Fatalf("缺省值不符: %+v", got)
	}
	if got.Strategy != StrategyRoundRobin {
		t.Fatalf("Strategy 缺省应为 %s: %q", StrategyRoundRobin, got.Strategy)
	}
	if len(got.Hosts) != 2 || got.Hosts[0] != "b" || got.Hosts[1] != "a" {
		t.Fatalf("主机去重/保序不符: %+v", got.Hosts)
	}
	if got.TargetPorts != got.ListenPorts {
		t.Fatalf("TargetPorts 缺省应同 ListenPorts: %+v / %+v", got.TargetPorts, got.ListenPorts)
	}
	if got.ListenPorts.String() != "8080" || got.ListenPorts.Len() != 1 {
		t.Fatalf("PortRange 单端口展示不符: %v", got.ListenPorts)
	}

	rng, err := (Spec{
		Direction:   DirectionReverse,
		Hosts:       []string{"h1"},
		BindHost:    "0.0.0.0",
		ListenPorts: PortRange{From: 8000, To: 8002},
		TargetHost:  "localhost",
		TargetPorts: PortRange{From: 9000, To: 9002},
	}).normalize()
	if err != nil {
		t.Fatalf("normalize range: %v", err)
	}
	if rng.ListenPorts.String() != "8000-8002" || rng.ListenPorts.Len() != 3 {
		t.Fatalf("端口段展示不符: %v", rng.ListenPorts)
	}

	perPort, err := (Spec{
		Direction: DirectionForward, Strategy: " PER_PORT ", Hosts: []string{"h1", "h2"},
		ListenPorts: PortRange{From: 8000, To: 8001},
	}).normalize()
	if err != nil {
		t.Fatalf("normalize per_port: %v", err)
	}
	if perPort.Strategy != StrategyPerPort {
		t.Fatalf("per_port 策略未规范化: %q", perPort.Strategy)
	}
}

func TestSpecNormalizeErrors(t *testing.T) {
	cases := []Spec{
		{Direction: "sideways", Hosts: []string{"h1"}, ListenPorts: PortRange{From: 8080}},
		{Direction: DirectionForward, ListenPorts: PortRange{From: 8080}},
		{Direction: DirectionForward, Hosts: []string{"  "}, ListenPorts: PortRange{From: 8080}},
		{Direction: DirectionForward, Hosts: []string{"h1"}, ListenPorts: PortRange{From: 0}},
		{Direction: DirectionForward, Hosts: []string{"h1"}, ListenPorts: PortRange{From: 70000}},
		{Direction: DirectionForward, Hosts: []string{"h1"}, ListenPorts: PortRange{From: 9000, To: 8000}},
		{
			Direction: DirectionForward, Hosts: []string{"h1"},
			ListenPorts: PortRange{From: 8000, To: 8001}, TargetPorts: PortRange{From: 9000},
		},
		{
			Direction: DirectionReverse, Strategy: StrategyPerPort, Hosts: []string{"h1"},
			ListenPorts: PortRange{From: 8080},
		},
	}
	for i, s := range cases {
		if _, err := s.normalize(); err == nil {
			t.Fatalf("case[%d] 应报错: %+v", i, s)
		} else if strings.HasPrefix(s.Direction, "side") && !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("参数错误应包装 ErrInvalidSpec: %v", err)
		}
	}
}
