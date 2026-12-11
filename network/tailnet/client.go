// Package tailnet connects an unkernel guest NIC to Tailscale's userspace engine.
package tailnet

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"golang.org/x/net/dns/dnsmessage"
	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

type Config struct {
	Hostname, Dir, AuthKey, ControlURL, ExitNode string
	Ephemeral, AcceptRoutes                      bool
	Logf                                         func(string, ...any)
}

type Client struct {
	server       *tsnet.Server
	local        *local.Client
	dev          *device
	acceptRoutes bool
	mu           sync.RWMutex
	ip           netip.Addr
	routes       []netip.Prefix
	names        map[string][]netip.Addr
	suffix       string
	exit         bool
	cancel       context.CancelFunc
}

// Open joins the configured tailnet and waits for its IPv4 address. Dir holds
// the persistent node identity. Logf receives the login URL for interactive auth.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	d := newDevice()
	s := &tsnet.Server{Hostname: cfg.Hostname, Dir: cfg.Dir, AuthKey: cfg.AuthKey, ControlURL: cfg.ControlURL, Ephemeral: cfg.Ephemeral, UserLogf: cfg.Logf, Tun: d}
	status, err := s.Up(ctx)
	if err != nil {
		s.Close()
		d.Close()
		return nil, err
	}
	lc, err := s.LocalClient()
	if err != nil {
		s.Close()
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	c := &Client{server: s, dev: d, local: lc, acceptRoutes: cfg.AcceptRoutes, cancel: cancel}
	if cfg.AcceptRoutes {
		_, err = lc.EditPrefs(ctx, &ipn.MaskedPrefs{RouteAllSet: true, Prefs: ipn.Prefs{RouteAll: true}})
		if err != nil {
			c.Close()
			return nil, err
		}
	}
	c.update(status)
	if !c.Address().Is4() {
		c.Close()
		return nil, errors.New("tailnet did not assign an IPv4 address")
	}
	if cfg.ExitNode != "" {
		if err = c.SetExitNode(ctx, cfg.ExitNode); err != nil {
			c.Close()
			return nil, err
		}
	}
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-life.Done():
				return
			case <-ticker.C:
				if st, e := lc.Status(life); e == nil {
					c.update(st)
				}
			}
		}
	}()
	return c, nil
}

func (c *Client) update(st *ipnstate.Status) {
	ip := netip.Addr{}
	for _, a := range st.TailscaleIPs {
		if a.Is4() {
			ip = a
			break
		}
	}
	routes := []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}
	names := make(map[string][]netip.Addr)
	peer := func(p *ipnstate.PeerStatus) {
		if p == nil {
			return
		}
		fq := strings.TrimSuffix(strings.ToLower(p.DNSName), ".")
		if fq != "" {
			short, _, _ := strings.Cut(fq, ".")
			for _, a := range p.TailscaleIPs {
				if a.Is4() {
					names[fq] = append(names[fq], a)
					if short != fq {
						names[short] = append(names[short], a)
					}
				}
			}
		}
	}
	peer(st.Self)
	for _, p := range st.Peer {
		peer(p)
		if c.acceptRoutes && p.PrimaryRoutes != nil {
			for _, r := range p.PrimaryRoutes.AsSlice() {
				if r.Addr().Is4() && r.Bits() > 0 {
					routes = append(routes, r)
				}
			}
		}
	}
	exit := st.ExitNodeStatus != nil
	if exit {
		routes = append(routes, netip.MustParsePrefix("0.0.0.0/0"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ip, c.routes, c.names, c.suffix, c.exit = ip, routes, names, strings.ToLower(strings.TrimSuffix(st.MagicDNSSuffix, ".")), exit
}
func (c *Client) Address() netip.Addr { c.mu.RLock(); defer c.mu.RUnlock(); return c.ip }
func (c *Client) Routes() []netip.Prefix {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.routes)
}
func (c *Client) SetReceiver(fn func([]byte)) {
	c.dev.mu.Lock()
	defer c.dev.mu.Unlock()
	c.dev.receive = fn
}
func (c *Client) SendIPv4(p []byte) {
	select {
	case c.dev.tx <- slices.Clone(p):
	case <-c.dev.closed:
	default:
	}
}
func (c *Client) LookupIPv4(ctx context.Context, name string) ([]netip.Addr, bool, error) {
	key := strings.ToLower(strings.TrimSuffix(name, "."))
	c.mu.RLock()
	ips, ok := c.names[key]
	suffix, exit := c.suffix, c.exit
	c.mu.RUnlock()
	if ok {
		return slices.Clone(ips), true, nil
	}
	if !exit && (suffix == "" || !strings.HasSuffix(key, "."+suffix)) {
		return nil, false, nil
	}
	b, _, err := c.local.QueryDNS(ctx, key+".", "A")
	if err != nil {
		return nil, true, err
	}
	var m dnsmessage.Message
	if err = m.Unpack(b); err != nil {
		return nil, true, err
	}
	for _, ans := range m.Answers {
		if a, ok := ans.Body.(*dnsmessage.AResource); ok {
			ips = append(ips, netip.AddrFrom4(a.A))
		}
	}
	return ips, true, nil
}
func (c *Client) SetExitNode(ctx context.Context, name string) error {
	st, err := c.local.Status(ctx)
	if err != nil {
		return err
	}
	prefs := ipn.MaskedPrefs{ExitNodeIPSet: true, ExitNodeIDSet: true}
	if name != "" {
		if err := prefs.Prefs.SetExitNodeIP(name, st); err != nil {
			return err
		}
	}
	if _, err = c.local.EditPrefs(ctx, &prefs); err != nil {
		return err
	}
	st, err = c.local.Status(ctx)
	if err == nil {
		c.update(st)
	}
	return err
}
func (c *Client) Status(ctx context.Context) (*ipnstate.Status, error) { return c.local.Status(ctx) }
func (c *Client) Close() error                                         { c.cancel(); c.dev.Close(); return c.server.Close() }

type device struct {
	mu      sync.RWMutex
	receive func([]byte)
	tx      chan []byte
	events  chan tun.Event
	closed  chan struct{}
	once    sync.Once
}

func newDevice() *device {
	d := &device{tx: make(chan []byte, 256), events: make(chan tun.Event, 1), closed: make(chan struct{})}
	d.events <- tun.EventUp
	return d
}
func (d *device) Name() (string, error)    { return "unkernel", nil }
func (d *device) MTU() (int, error)        { return 1280, nil }
func (d *device) File() *os.File           { return nil }
func (d *device) BatchSize() int           { return 1 }
func (d *device) Events() <-chan tun.Event { return d.events }
func (d *device) Close() error             { d.once.Do(func() { close(d.closed); close(d.events) }); return nil }
func (d *device) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	if len(packets) == 0 {
		return 0, io.ErrShortBuffer
	}
	select {
	case <-d.closed:
		return 0, os.ErrClosed
	case p := <-d.tx:
		if len(slab) < len(p)+2*tun.ReadPacketSpacing {
			return 0, io.ErrShortBuffer
		}
		copy(slab[tun.ReadPacketSpacing:], p)
		packets[0] = tun.ReadPacket{Offset: tun.ReadPacketSpacing, Size: len(p)}
		return 1, nil
	}
}
func (d *device) Write(b [][]byte, off int) (int, error) {
	select {
	case <-d.closed:
		return 0, os.ErrClosed
	default:
	}
	d.mu.RLock()
	receive := d.receive
	d.mu.RUnlock()
	for i, p := range b {
		if off < 0 || off > len(p) {
			return i, io.ErrShortBuffer
		}
		p = p[off:]
		if receive != nil && len(p) >= 20 && p[0]>>4 == 4 {
			receive(p)
		}
	}
	return len(b), nil
}
