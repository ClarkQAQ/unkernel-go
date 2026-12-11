package vsock

import "errors"

type StreamState struct {
	LocalPort    uint32 `json:"localPort"`
	RemotePort   uint32 `json:"remotePort"`
	RxCnt        uint32 `json:"rxCnt"`
	FwdCnt       uint32 `json:"fwdCnt"`
	SentFwd      uint32 `json:"sentFwd"`
	PeerBufAlloc uint32 `json:"peerBufAlloc"`
	PeerFwdCnt   uint32 `json:"peerFwdCnt"`
	TxCnt        uint32 `json:"txCnt"`
}

func (c *Conn) State() (StreamState, error) {
	h := c.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if !c.established || c.err != nil || c.buf.Len() != 0 || c.writeClosed || c.peerEOF || c.peerReadClosed {
		return StreamState{}, errors.New("vsock stream busy or closed")
	}
	return StreamState{c.ports.local, c.ports.remote, c.fwd, c.fwd, c.lastFwd, c.peerWindow, c.peerFwd, c.tx}, nil
}
func (h *Host) Adopt(s StreamState) (*Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := ports{s.LocalPort, s.RemotePort}
	if h.closed || h.conns[p] != nil || s.RxCnt != s.FwdCnt {
		return nil, errors.New("cannot adopt vsock stream")
	}
	c := h.newConn(p)
	c.established = true
	c.adopted = true
	c.fwd = s.FwdCnt
	c.lastFwd = s.SentFwd
	c.peerWindow = s.PeerBufAlloc
	c.peerFwd = s.PeerFwdCnt
	c.tx = s.TxCnt
	return c, nil
}
