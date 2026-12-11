package host

import (
	"context"
	"sync"

	"github.com/tetratelabs/wazero/api"
	"unkernel/network"
)

type NIC struct {
	gateway *network.Gateway
	mu      sync.RWMutex
	irq     func(uint32)
}

func NewNIC(cfg network.Config) (*NIC, error) {
	n := &NIC{}
	g, err := network.New(cfg, func() {
		n.mu.RLock()
		raise := n.irq
		n.mu.RUnlock()
		if raise != nil {
			raise(2)
		}
	})
	if err != nil {
		return nil, err
	}
	n.gateway = g
	return n, nil
}

func (n *NIC) SetIRQ(irq func(uint32)) { n.mu.Lock(); n.irq = irq; n.mu.Unlock() }
func (n *NIC) Close() error            { return n.gateway.Close() }

func (n *NIC) Call(_ context.Context, name string, mem api.Memory, a []uint64) (uint64, bool) {
	switch name {
	case "wasm_driver_net_init":
		buf, ok := view(mem, a[0], 6)
		if !ok {
			return neg(14), true
		}
		mac := n.gateway.MAC()
		copy(buf, mac[:])
	case "wasm_driver_net_send":
		buf, ok := view(mem, a[0], a[1])
		if !ok {
			return neg(14), true
		}
		n.gateway.Send(buf)
		return uint64(len(buf)), true
	case "wasm_driver_net_rx_len":
		return uint64(n.gateway.RxLen()), true
	case "wasm_driver_net_recv":
		if a[0] == 0 {
			return uint64(n.gateway.Receive(nil)), true
		}
		buf, ok := view(mem, a[0], a[1])
		if !ok {
			return neg(14), true
		}
		return uint64(n.gateway.Receive(buf)), true
	default:
		return 0, false
	}
	return 0, true
}

func (n *NIC) MAC() [6]byte { return n.gateway.MAC() }
func (n *NIC) Queued() bool { return n.gateway.RxLen() != 0 }

func (n *NIC) ProxyNames() []string                   { return n.gateway.ProxyNames() }
func (n *NIC) RestoreProxyNames(names []string) error { return n.gateway.RestoreProxyNames(names) }
