package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func guestStack(t *testing.T, cfg Config) (*stack.Stack, *Gateway) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	notify := make(chan struct{}, 1)
	g, e := New(cfg, func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	})
	if e != nil {
		t.Fatal(e)
	}
	s := stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}})
	link := channel.New(128, 1500, "")
	if e := s.CreateNIC(1, link); e != nil {
		t.Fatal(e.String())
	}
	if e := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4(guestIP).WithPrefix()}, stack.AddressProperties{}); e != nil {
		t.Fatal(e.String())
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	sendDone := make(chan struct{})
	rxDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		for {
			p := link.ReadContext(ctx)
			if p == nil {
				return
			}
			v := p.ToView()
			g.Send(ethernet(0x0800, v.AsSlice(), gatewayMAC))
			v.Release()
			p.DecRef()
		}
	}()
	go func() {
		defer close(rxDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-notify:
				for {
					n := g.RxLen()
					if n == 0 {
						break
					}
					b := make([]byte, n)
					g.Receive(b)
					if binary.BigEndian.Uint16(b[12:]) == 0x0800 {
						p := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(b[14:])})
						link.InjectInbound(ipv4.ProtocolNumber, p)
						p.DecRef()
					}
				}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-sendDone
		<-rxDone
		s.Close()
		link.Close()
		s.Wait()
		g.Close()
	})
	return s, g
}
func guestDial(t *testing.T, s *stack.Stack, proto string, ip [4]byte, port uint16) net.Conn {
	t.Helper()
	a := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ip), Port: port}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var c net.Conn
	var e error
	if proto == "tcp" {
		c, e = gonet.DialContextTCP(ctx, s, a, ipv4.ProtocolNumber)
	} else {
		c, e = gonet.DialUDP(s, nil, &a, ipv4.ProtocolNumber)
	}
	if e != nil {
		t.Fatal(e)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	return c
}
func guestResolve(t *testing.T, s *stack.Stack, name string) [4]byte {
	t.Helper()
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 42, RecursionDesired: true}, Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	c := guestDial(t, s, "udp", dnsIP, 53)
	defer c.Close()
	b, e := q.Pack()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = c.Write(b); e != nil {
		t.Fatal(e)
	}
	buf := make([]byte, 512)
	n, e := c.Read(buf)
	if e != nil {
		t.Fatal(e)
	}
	var r dnsmessage.Message
	if e = r.Unpack(buf[:n]); e != nil || r.ID != 42 || len(r.Answers) == 0 {
		t.Fatalf("DNS %v: %v", r, e)
	}
	return r.Answers[0].Body.(*dnsmessage.AResource).A
}
func echo(t *testing.T, c net.Conn) {
	t.Helper()
	defer c.Close()
	if _, e := c.Write([]byte("hello")); e != nil {
		t.Fatal(e)
	}
	var b [5]byte
	if _, e := io.ReadFull(c, b[:]); e != nil || string(b[:]) != "hello" {
		t.Fatalf("echo %q: %v", b, e)
	}
}
func TestDirectEthernet(t *testing.T) {
	tcpSock, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer tcpSock.Close()
	go func() {
		c, e := tcpSock.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	udpSock, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer udpSock.Close()
	go func() {
		var b [2048]byte
		n, a, e := udpSock.ReadFrom(b[:])
		if e == nil {
			udpSock.WriteTo(b[:n], a)
		}
	}()
	s, _ := guestStack(t, Config{Mode: Direct, HostLoopback: true})
	if ip := guestResolve(t, s, "localhost."); ip[0] != 127 {
		t.Fatal("localhost resolved to", ip)
	}
	echo(t, guestDial(t, s, "tcp", gatewayIP, uint16(tcpSock.Addr().(*net.TCPAddr).Port)))
	echo(t, guestDial(t, s, "udp", gatewayIP, uint16(udpSock.LocalAddr().(*net.UDPAddr).Port)))
}
func TestSOCKS5Ethernet(t *testing.T) {
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	proxyUDP, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer proxyUDP.Close()
	seen := make(chan string, 2)
	go func() {
		for {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			go func() {
				defer c.Close()
				var h [3]byte
				if _, e := io.ReadFull(c, h[:]); e != nil || h != [3]byte{5, 1, 2} {
					return
				}
				c.Write([]byte{5, 2})
				auth := make([]byte, 5)
				if _, e := io.ReadFull(c, auth); e != nil || !bytes.Equal(auth, []byte{1, 1, 'a', 1, 'b'}) {
					return
				}
				c.Write([]byte{1, 0})
				if _, e := io.ReadFull(c, h[:]); e != nil {
					return
				}
				host, port, e := readAddr(c)
				if e != nil {
					return
				}
				switch h[1] {
				case 1:
					seen <- net.JoinHostPort(host, strconv.Itoa(int(port)))
					c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
					io.Copy(c, c)
				case 3:
					reply, _ := socksAddr("0.0.0.0", uint16(proxyUDP.LocalAddr().(*net.UDPAddr).Port))
					c.Write(append([]byte{5, 0, 0}, reply...))
					io.Copy(io.Discard, c)
				}
			}()
		}
	}()
	go func() {
		var b [2048]byte
		n, from, e := proxyUDP.ReadFrom(b[:])
		if e != nil {
			return
		}
		host, port, e := readAddr(bytes.NewReader(b[3:n]))
		if e != nil {
			return
		}
		seen <- net.JoinHostPort(host, strconv.Itoa(int(port)))
		proxyUDP.WriteTo(b[:n], from)
	}()
	s, _ := guestStack(t, Config{Mode: SOCKS5, ProxyURL: "socks5://a:b@" + listener.Addr().String()})
	ip := guestResolve(t, s, "only-at-proxy.invalid.")
	echo(t, guestDial(t, s, "tcp", ip, 443))
	echo(t, guestDial(t, s, "udp", ip, 9999))
	for _, want := range []string{"only-at-proxy.invalid:443", "only-at-proxy.invalid:9999"} {
		select {
		case at := <-seen:
			if at != want {
				t.Fatalf("proxy received %s, want %s", at, want)
			}
		case <-time.After(time.Second):
			t.Fatal("no proxy traffic")
		}
	}
}
func TestDHCPAndARP(t *testing.T) {
	g, e := New(Config{}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	d := make([]byte, 240)
	d[0] = 1
	d[1] = 1
	d[2] = 6
	copy(d[4:8], "test")
	copy(d[28:], guestMAC[:])
	binary.BigEndian.PutUint32(d[236:], 0x63825363)
	d = append(d, 53, 1, 1, 255)
	g.Send(ethernet(0x800, udpPacket([4]byte{}, [4]byte{255, 255, 255, 255}, 68, 67, d), gatewayMAC))
	buf := make([]byte, 1500)
	n := g.Receive(buf)
	p := buf[42:n]
	if [4]byte(p[16:20]) != guestIP || string(p[4:8]) != "test" || !bytes.Contains(p[240:], []byte{53, 1, 2}) {
		t.Fatalf("DHCP offer %x", p)
	}
	arp := make([]byte, 28)
	copy(arp, []byte{0, 1, 8, 0, 6, 4, 0, 1})
	copy(arp[8:], guestMAC[:])
	copy(arp[14:], guestIP[:])
	copy(arp[24:], gatewayIP[:])
	g.Send(ethernet(0x806, arp, gatewayMAC))
	n = g.Receive(buf)
	if n != 42 || buf[21] != 2 || [6]byte(buf[22:28]) != gatewayMAC {
		t.Fatal("invalid ARP response")
	}
}
