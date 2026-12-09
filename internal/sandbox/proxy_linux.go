//go:build linux

package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Egress tunnels originate at the guest's loopback HTTP CONNECT proxy. The
// host resolves and pins a public IP before dialing, excluding metadata,
// loopback, private networks and IPv6 mapped equivalents. No TAP or sudo.
var specialNetworks = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "2001:db8::/32", "2001::/32", "2001:2::/48"} {
		_, n, _ := net.ParseCIDR(cidr)
		out = append(out, n)
	}
	return out
}()

func publicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	for _, n := range specialNetworks {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

func (v *VM) proxy(ctx context.Context) {
	slots := make(chan struct{}, 16)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
		c, e := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", v.Dir+"/vsock.sock")
		if e != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			continue
		}
		c.SetDeadline(time.Now().Add(31 * time.Minute))
		r := bufio.NewReader(c)
		io.WriteString(c, "CONNECT 5001\n")
		line, e := r.ReadString('\n')
		if e != nil || !strings.HasPrefix(line, "OK ") {
			c.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); v.tunnel(ctx, c, r) }()
		case <-ctx.Done():
			c.Close()
			return
		}
	}
}
func (v *VM) tunnel(ctx context.Context, c net.Conn, r *bufio.Reader) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	lineBytes, e := r.ReadSlice('\n')
	line := string(lineBytes)
	if e != nil || len(line) > 1024 {
		return
	}
	var q struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	if json.Unmarshal([]byte(line), &q) != nil || (q.Port != 443 && q.Port != 80 && q.Port != 9418) {
		return
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ips, e := net.DefaultResolver.LookupIP(resolveCtx, "ip", q.Host)
	cancel()
	if e != nil || len(ips) == 0 {
		return
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return
		}
	}
	target, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(ips[0].String(), strconv.Itoa(q.Port)))
	if e != nil {
		return
	}
	defer target.Close()
	target.SetDeadline(time.Now().Add(30 * time.Minute))
	c.SetDeadline(time.Now().Add(30 * time.Minute))
	io.WriteString(c, "OK\n")
	done := make(chan struct{})
	go func() { io.Copy(target, r); target.(*net.TCPConn).CloseWrite(); close(done) }()
	io.Copy(c, target)
	c.Close()
	target.Close()
	<-done
}
