package network

import (
	"context"
	"net/netip"
	"slices"
	"testing"
)

type tunnelPeer struct {
	packet []byte
	rx     func([]byte)
}

func (t *tunnelPeer) Address() netip.Addr { return netip.MustParseAddr("100.64.0.2") }
func (t *tunnelPeer) Routes() []netip.Prefix {
	return []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}
}
func (t *tunnelPeer) LookupIPv4(context.Context, string) ([]netip.Addr, bool, error) {
	return nil, false, nil
}
func (t *tunnelPeer) SetReceiver(f func([]byte)) { t.rx = f }
func (t *tunnelPeer) SendIPv4(p []byte)          { t.packet = slices.Clone(p) }
func TestTunnelKeepsExplicitEthernetBind(t *testing.T) {
	tr := &tunnelPeer{}
	g, e := New(Config{Tunnel: tr}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	peer := [4]byte{100, 64, 0, 1}
	ip := tr.Address().As4()
	g.Send(ethernet(0x800, udpPacket(guestIP, peer, 9999, 53, []byte("q")), gatewayMAC))
	if len(tr.packet) < 20 || [4]byte(tr.packet[12:16]) != ip {
		t.Fatalf("tunnel source %#x", tr.packet)
	}
	for _, tc := range []struct {
		port uint16
		want [4]byte
	}{{9999, guestIP}, {9998, ip}} {
		p := udpPacket(peer, ip, 53, tc.port, []byte("r"))
		completeChecksums(p)
		tr.rx(p)
		out := make([]byte, g.RxLen())
		g.Receive(out)
		if len(out) < 42 || [4]byte(out[30:34]) != tc.want {
			t.Fatalf("destination: %x", out)
		}
		full := slices.Clone(out[14:])
		completeChecksums(full)
		if !slices.Equal(full, out[14:]) {
			t.Fatal("invalid checksum after translation")
		}
	}
}
