package posture

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"syscall"

	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

// ports is every listening TCP socket and every bound, unconnected UDP socket,
// with the name of the process that holds it.
func ports(ctx context.Context) (*Ports, error) {
	conns, err := gnet.ConnectionsWithContext(ctx, "inet")
	if err != nil && len(conns) == 0 {
		return nil, err
	}
	names := map[int32]string{}
	name := func(pid int32) string {
		if pid <= 0 {
			return ""
		}
		if n, ok := names[pid]; ok {
			return n
		}
		n := ""
		if p, err := process.NewProcessWithContext(ctx, pid); err == nil {
			n, _ = p.NameWithContext(ctx)
		}
		names[pid] = n
		return n
	}
	list := listening(conns)
	for i := range list {
		list[i].Process = name(list[i].PID)
	}
	out := &Ports{Ports: list}
	if len(out.Ports) > MaxPorts {
		out.Ports, out.Truncated = out.Ports[:MaxPorts], true
	}
	return out, nil
}

// listening keeps the sockets that wait for others, once each, in port order.
func listening(conns []gnet.ConnectionStat) []Port {
	seen := map[string]bool{}
	out := []Port{}
	for _, c := range conns {
		var proto string
		switch {
		case c.Type == syscall.SOCK_STREAM && c.Status == "LISTEN":
			proto = "tcp"
		case c.Type == syscall.SOCK_DGRAM && c.Laddr.Port != 0 && c.Raddr.Port == 0:
			proto = "udp"
		default:
			continue
		}
		v6 := c.Family == syscall.AF_INET6
		if v6 {
			proto += "6"
		}
		addr := c.Laddr.IP
		if addr == "*" || addr == "" {
			addr = "0.0.0.0"
			if v6 {
				addr = "::"
			}
		}
		key := fmt.Sprintf("%s|%s|%d|%d", proto, addr, c.Laddr.Port, c.Pid)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Port{Proto: proto, Address: addr, Port: c.Laddr.Port, PID: c.Pid})
	}
	slices.SortFunc(out, func(a, b Port) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Proto, b.Proto), cmp.Compare(a.Address, b.Address), cmp.Compare(a.PID, b.PID))
	})
	return out
}
