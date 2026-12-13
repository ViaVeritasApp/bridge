// Package proxy lets ViaVeritas reach what this computer can reach while the
// proxy feature runs: an HTTP request ("http" streams) or a TCP connection
// ("tcp" streams), to any host and port, with no list kept here. Switching the
// feature off is what stops it.
package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"bridge/internal/config"
	"bridge/internal/control"
	"bridge/internal/streams"
	"bridge/internal/utils"
)

// Codes a proxy stream is closed with, beside the streams' own.
const (
	CodeUnreachable = "unreachable"
	CodeTLS         = "tls"
	CodeTimeout     = "timeout"
	CodeNotAllowed  = "not_allowed"
)

// A tcp stream ends after tcpIdle without a byte either way, and after tcpMaxTime in all.
var tcpIdle, tcpMaxTime = 30 * time.Minute, 4 * time.Hour

const (
	// MaxHTTP and MaxTCP open at once on this bridge.
	MaxHTTP = 4
	MaxTCP  = 4
	// DefaultTimeout and MaxTimeout of an HTTP request.
	DefaultTimeout = 30 * time.Second
	MaxTimeout     = 2 * time.Minute
	// MaxRequestBody is the largest body sent with a request.
	MaxRequestBody = 10 << 20

	resolveTimeout = 5 * time.Second
	dialTimeout    = 10 * time.Second
)

// Register offers HTTP requests and TCP connections on reg.
func Register(reg *streams.Registry) {
	reg.HandleChecked("http", config.FeatureProxy, MaxHTTP, checkHTTP, HTTP)
	reg.HandleChecked("tcp", config.FeatureProxy, MaxTCP, checkTCP, TCP)
}

// resolve finds the addresses host answers at on this computer's network.
func resolve(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	addrs, err := net.DefaultResolver.LookupIPAddr(rctx, host)
	cancel()
	if err != nil || len(addrs) == 0 {
		return nil, &streams.Refusal{Code: CodeUnreachable, Message: fmt.Sprintf("%s doesn't resolve on this computer's network", host)}
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

// dial connects to the first address that answers. The bridge's own
// listeners on this computer (its setup page, its control port) are never
// reached through it.
func dial(ctx context.Context, ips []net.IP, port int) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	var last error
	for _, ip := range ips {
		if ownListener(ip, port) {
			return nil, &streams.Refusal{Code: CodeNotAllowed, Message: "the bridge's own setup page and control port aren't reached through it"}
		}
	}
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, &streams.Refusal{Code: CodeUnreachable, Message: fmt.Sprintf("it couldn't be reached from this computer: %v", last)}
}

// ownListener: ip and port are where this computer's bridge answers its own
// tools: the setup page's ports, and the service's control port.
func ownListener(ip net.IP, port int) bool {
	if (port < setupPorts[0] || port > setupPorts[1]) && (control.Port() == 0 || port != control.Port()) {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// setupPorts are the ports the setup page picks from.
var setupPorts = [2]int{7700, 7799}

// refuse closes a stream with a refusal's code, or as an error.
func refuse(s *streams.Stream, err error) {
	if r, ok := err.(*streams.Refusal); ok {
		s.Close(r.Code, r.Message)
		return
	}
	s.Close(streams.CodeError, err.Error())
}

type tcpParams struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

func checkTCP(o streams.Open) error {
	var p tcpParams
	if err := json.Unmarshal(o.Params, &p); err != nil || strings.TrimSpace(p.Host) == "" || p.Port < 1 || p.Port > 65535 {
		return &streams.Refusal{Code: streams.CodeInvalid, Message: "a connection names a host and a port"}
	}
	if len(p.Host) > 255 || strings.ContainsRune(p.Host, '%') || strings.IndexFunc(p.Host, utils.IsControl) >= 0 {
		return &streams.Refusal{Code: streams.CodeInvalid, Message: "a connection's host is a name or an address, without a zone"}
	}
	return nil
}

// TCP connects to a host and port, and passes bytes both ways until
// either side ends: what ViaVeritas sends goes to the target, what it answers
// comes back.
func TCP(s *streams.Stream) error {
	idle, maxTime := tcpIdle, tcpMaxTime
	var p tcpParams
	_ = json.Unmarshal(s.Params, &p)
	addr := net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
	logInfo("connecting %s to %q (stream %s)", who(s.User), addr, s.ID)
	ctx, cancel := context.WithTimeout(s.Context(), resolveTimeout+dialTimeout)
	ips, err := resolve(ctx, p.Host)
	if err != nil {
		cancel()
		logInfo("couldn't connect %s to %q: %v", who(s.User), addr, err)
		refuse(s, err)
		return nil
	}
	conn, err := dial(ctx, ips, p.Port)
	cancel()
	if err != nil {
		logInfo("couldn't connect %s to %q: %v", who(s.User), addr, err)
		refuse(s, err)
		return nil
	}
	defer conn.Close()
	logInfo("connected %s to %q (%s)", who(s.User), addr, conn.RemoteAddr())
	s.Info(map[string]any{"address": conn.RemoteAddr().String()})

	var last atomic.Int64
	touch := func() { last.Store(time.Now().UnixNano()) }
	touch()
	go func() {
		<-s.Context().Done()
		_ = conn.Close()
	}()
	go func() {
		tick := time.NewTicker(min(time.Minute, idle/4))
		defer tick.Stop()
		longest := time.NewTimer(maxTime)
		defer longest.Stop()
		for {
			select {
			case <-s.Context().Done():
				return
			case <-longest.C:
				s.Close(streams.CodeTooLong, "it was open four hours, the longest a connection stays")
				return
			case <-tick.C:
				if time.Since(time.Unix(0, last.Load())) >= idle {
					s.Close(streams.CodeIdle, "nothing went through it for thirty minutes")
					return
				}
			}
		}
	}()
	go func() {
		buf := make([]byte, streams.ChunkSize)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				touch()
				if _, werr := conn.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
				return
			}
		}
	}()
	buf := make([]byte, streams.ChunkSize)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			touch()
			if _, werr := s.Write(buf[:n]); werr != nil {
				return nil
			}
		}
		if err != nil {
			return nil
		}
	}
}

func who(u streams.User) string {
	switch {
	case u.Name != "":
		return utils.Printable(u.Name, false)
	case u.Email != "":
		return utils.Printable(u.Email, false)
	}
	return "ViaVeritas"
}
