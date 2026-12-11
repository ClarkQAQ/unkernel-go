package unkernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"

	"unkernel/internal/tty"
)

type Session = tty.Session
type terminal struct {
	saved   Session
	current *Process
}

func (vm *VM) track(p *Process, err error) (*Process, error) {
	if err != nil || p.SessionID == "" {
		return p, err
	}
	vm.sessionMu.Lock()
	vm.sessions[p.SessionID] = terminal{current: p}
	vm.sessionMu.Unlock()
	return p, nil
}

// Sessions lists detachable terminals advertised by the last restore or by live guest connections.
func (vm *VM) Sessions() []Session {
	vm.sessionMu.Lock()
	defer vm.sessionMu.Unlock()
	var out []Session
	for id, term := range vm.sessions {
		info := term.saved
		if term.current != nil {
			var live bool
			info, live = term.current.Session()
			if !live {
				delete(vm.sessions, id)
				continue
			}
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b Session) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
func (vm *VM) restoreTerminals(data json.RawMessage) error {
	if len(data) == 0 {
		return nil
	}
	var list []Session
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, s := range list {
		if s.ID != "" {
			vm.sessions[s.ID] = terminal{saved: s}
		}
	}
	return nil
}

// HTTPTransport connects requests to their port on guest loopback via vsock.
// It supports connection reuse and TLS through the standard HTTP client.
func (vm *VM) HTTPTransport() *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		_, p, e := net.SplitHostPort(address)
		if e != nil {
			return nil, e
		}
		port, e := strconv.ParseUint(p, 10, 16)
		if e != nil || port == 0 {
			return nil, errors.New("invalid guest HTTP port")
		}
		return vm.DialGuest(ctx, uint16(port))
	}}
}
