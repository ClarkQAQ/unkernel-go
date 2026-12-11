// Package network connects the guest Ethernet device to host sockets or a SOCKS5 proxy.
package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

type Mode string

const (
	Direct Mode = "direct"
	SOCKS5 Mode = "socks5"
)

type Transport interface {
	DialContext(context.Context, string, string) (net.Conn, error)
	LookupIPv4(context.Context, string) ([]netip.Addr, error)
}
type Config struct {
	Tunnel    Tunnel
	Transport Transport
	// RemoteDNS resolves each guest A query to a synthetic address. The
	// destination hostname is passed to Transport when a flow opens.
	RemoteDNS    bool
	Mode         Mode
	ProxyURL     string
	HostLoopback bool
}

var guestMAC = [6]byte{0x52, 0x54, 0, 0x12, 0x34, 0x56}
var gatewayMAC = [6]byte{0x52, 0x55, 0x0a, 0, 2, 2}
var guestIP = [4]byte{10, 0, 2, 15}
var gatewayIP = [4]byte{10, 0, 2, 2}
var dnsIP = [4]byte{10, 0, 2, 3}

type Gateway struct {
	translations translations
	cfg          Config
	proxy        *socksProxy
	notify       func()
	ctx          context.Context
	cancel       context.CancelFunc
	link         *channel.Endpoint
	stack        *stack.Stack
	mu           sync.Mutex
	closed       bool
	frames       [][]byte
	names        map[string][4]byte
	reverse      map[[4]byte]string
	wg           sync.WaitGroup
}

func New(cfg Config, notify func()) (*Gateway, error) {
	if cfg.Mode == "" {
		cfg.Mode = Direct
	}
	g := &Gateway{cfg: cfg, notify: notify, names: map[string][4]byte{}, reverse: map[[4]byte]string{}}
	if cfg.Transport != nil && cfg.Mode == SOCKS5 {
		return nil, errors.New("choose either a custom transport or SOCKS5")
	}
	switch cfg.Mode {
	case Direct:
		if cfg.ProxyURL != "" {
			return nil, errors.New("proxy URL requires SOCKS5 mode")
		}
	case SOCKS5:
		p, e := parseProxy(cfg.ProxyURL)
		if e != nil {
			return nil, e
		}
		g.proxy = p
	default:
		return nil, fmt.Errorf("unknown network mode %q", cfg.Mode)
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.link = channel.New(256, 1500, "")
	// kwnet advertises NETIF_F_HW_CSUM, so guest TCP and UDP checksums can be partial.
	g.link.LinkEPCapabilities |= stack.CapabilityRXChecksumOffload
	g.stack = stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4}})
	if e := g.stack.CreateNIC(1, g.link); e != nil {
		g.Close()
		return nil, errors.New(e.String())
	}
	if e := g.stack.SetSpoofing(1, true); e != nil {
		g.Close()
		return nil, errors.New(e.String())
	}
	if e := g.stack.SetPromiscuousMode(1, true); e != nil {
		g.Close()
		return nil, errors.New(e.String())
	}
	g.stack.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	for _, addr := range [][4]byte{gatewayIP, dnsIP} {
		a := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4(addr).WithPrefix()}
		if e := g.stack.AddProtocolAddress(1, a, stack.AddressProperties{}); e != nil {
			g.Close()
			return nil, errors.New(e.String())
		}
	}
	g.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(g.stack, 0, 1024, g.tcpForward).HandlePacket)
	g.stack.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(g.stack, g.udpForward).HandlePacket)
	g.run(func() {
		for {
			pkt := g.link.ReadContext(g.ctx)
			if pkt == nil {
				return
			}
			v := pkt.ToView()
			g.enqueue(ethernet(0x0800, v.AsSlice(), guestMAC))
			v.Release()
			pkt.DecRef()
		}
	})
	if cfg.Tunnel != nil {
		if !cfg.Tunnel.Address().Is4() {
			g.Close()
			return nil, errors.New("tunnel requires an IPv4 address")
		}
		cfg.Tunnel.SetReceiver(g.inboundTunnel)
	}
	return g, nil
}
func (g *Gateway) MAC() [6]byte { return guestMAC }
func (g *Gateway) run(fn func()) bool {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	g.wg.Add(1)
	g.mu.Unlock()
	go func() { defer g.wg.Done(); fn() }()
	return true
}
func (g *Gateway) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	g.frames = nil
	g.mu.Unlock()
	if g.cfg.Tunnel != nil {
		g.cfg.Tunnel.SetReceiver(nil)
	}
	g.cancel()
	g.stack.Close()
	g.link.Close()
	g.stack.Wait()
	g.wg.Wait()
	return nil
}
func (g *Gateway) enqueue(b []byte) {
	g.mu.Lock()
	if g.closed || len(g.frames) >= 1024 {
		g.mu.Unlock()
		return
	}
	g.frames = append(g.frames, b)
	g.mu.Unlock()
	if g.notify != nil {
		g.notify()
	}
}
func (g *Gateway) RxLen() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.frames) == 0 {
		return 0
	}
	return len(g.frames[0])
}
func (g *Gateway) Receive(dst []byte) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.frames) == 0 {
		return 0
	}
	b := g.frames[0]
	g.frames[0] = nil
	g.frames = g.frames[1:]
	return copy(dst, b)
}
func ethernet(kind uint16, data []byte, dst [6]byte) []byte {
	b := make([]byte, 14+len(data))
	copy(b, dst[:])
	copy(b[6:], gatewayMAC[:])
	binary.BigEndian.PutUint16(b[12:], kind)
	copy(b[14:], data)
	return b
}
func (g *Gateway) Send(frame []byte) {
	if len(frame) < 14 || g.ctx.Err() != nil {
		return
	}
	switch binary.BigEndian.Uint16(frame[12:]) {
	case 0x0806:
		g.arp(frame)
	case 0x0800:
		p := frame[14:]
		if len(p) < 20 || p[0]>>4 != 4 {
			return
		}
		h := int(p[0]&15) * 4
		n := int(binary.BigEndian.Uint16(p[2:]))
		if h < 20 || n < h || n > len(p) {
			return
		}
		p = p[:n]
		if p[9] == 17 && n >= h+8 && binary.BigEndian.Uint16(p[h:]) == 68 && binary.BigEndian.Uint16(p[h+2:]) == 67 {
			g.dhcp(p[h+8:])
			return
		}
		if g.tunnelPacket(p) {
			return
		}
		if p[9] == 1 && [4]byte(p[16:20]) != gatewayIP && [4]byte(p[16:20]) != dnsIP {
			return
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), p...))})
		g.link.InjectInbound(ipv4.ProtocolNumber, pkt)
		pkt.DecRef()
	}
}
func (g *Gateway) destination(addr tcpip.Address) (string, error) {
	ip := addr.As4()
	if ip == gatewayIP && g.cfg.HostLoopback {
		return "127.0.0.1", nil
	}
	if ip[0] == 10 && ip[1] == 0 && ip[2] == 2 {
		return "", errors.New("no host at virtual address")
	}
	if g.proxy != nil || g.cfg.RemoteDNS {
		g.mu.Lock()
		name := g.reverse[ip]
		g.mu.Unlock()
		if name != "" {
			return name, nil
		}
	}
	return netip.AddrFrom4(ip).String(), nil
}
func (g *Gateway) dial(network string, addr tcpip.Address, port uint16) (net.Conn, error) {
	host, e := g.destination(addr)
	if e != nil {
		return nil, e
	}
	if g.cfg.Transport != nil {
		return g.cfg.Transport.DialContext(g.ctx, network, net.JoinHostPort(host, strconv.Itoa(int(port))))
	}
	if g.proxy != nil {
		if network == "udp" {
			return g.proxy.dialUDP(g.ctx, host, port)
		}
		c, _, _, e := g.proxy.request(g.ctx, 1, host, port)
		return c, e
	}
	return (&net.Dialer{Timeout: 20 * time.Second}).DialContext(g.ctx, network, net.JoinHostPort(host, strconv.Itoa(int(port))))
}
func (g *Gateway) tcpForward(r *tcp.ForwarderRequest) {
	if !g.run(func() {
		id := r.ID()
		dns := id.LocalAddress.As4() == dnsIP && id.LocalPort == 53
		var out net.Conn
		if !dns {
			var e error
			out, e = g.dial("tcp", id.LocalAddress, id.LocalPort)
			if e != nil {
				r.Complete(true)
				return
			}
			defer out.Close()
		}
		var wq waiter.Queue
		ep, e := r.CreateEndpoint(&wq)
		r.Complete(e != nil)
		if e != nil {
			return
		}
		guest := gonet.NewTCPConn(&wq, ep)
		defer guest.Close()
		stop := context.AfterFunc(g.ctx, func() {
			guest.Close()
			if out != nil {
				out.Close()
			}
		})
		defer stop()
		if dns {
			g.tcpDNS(guest)
			return
		}
		done := make(chan struct{})
		go func() {
			io.Copy(out, guest)
			if h, ok := out.(interface{ CloseWrite() error }); ok {
				h.CloseWrite()
			}
			close(done)
		}()
		io.Copy(guest, out)
		guest.CloseWrite()
		<-done
	}) {
		r.Complete(true)
	}
}
func (g *Gateway) udpForward(r *udp.ForwarderRequest) bool {
	id := r.ID()
	var wq waiter.Queue
	ep, e := r.CreateEndpoint(&wq)
	if e != nil {
		return false
	}
	c := gonet.NewUDPConn(&wq, ep)
	if !g.run(func() {
		defer c.Close()
		if id.LocalAddress.As4() == dnsIP && id.LocalPort == 53 {
			g.udpDNS(c)
			return
		}
		out, e := g.dial("udp", id.LocalAddress, id.LocalPort)
		if e != nil {
			return
		}
		defer out.Close()
		stop := context.AfterFunc(g.ctx, func() { c.Close(); out.Close() })
		defer stop()
		done := make(chan struct{})
		touch := func() {
			deadline := time.Now().Add(2 * time.Minute)
			c.SetDeadline(deadline)
			out.SetDeadline(deadline)
		}
		touch()
		copyPackets := func(dst, src net.Conn) {
			buf := make([]byte, 65535)
			for {
				n, e := src.Read(buf)
				if e != nil {
					return
				}
				if _, e = dst.Write(buf[:n]); e != nil {
					return
				}
				touch()
			}
		}
		go func() { copyPackets(out, c); out.Close(); close(done) }()
		copyPackets(c, out)
		c.Close()
		<-done
	}) {
		c.Close()
	}
	return true
}
