//go:build linux || windows

package bluetooth

import (
	"context"
	"sync"
	bt "tinygo.org/x/bluetooth"
)

var adapterOnce sync.Mutex

func nativeScan(ctx context.Context, emit func(peripheral)) error {
	// BlueZ/WinRT admit one scan on this adapter. Serialize scan start/stop
	// so cancellation of the previous scan cannot stop its successor.
	adapterOnce.Lock()
	defer adapterOnce.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	a := bt.DefaultAdapter
	if e := a.Enable(); e != nil {
		return e
	}
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { a.StopScan(); close(finished) })
	e := a.Scan(func(_ *bt.Adapter, r bt.ScanResult) {
		if ctx.Err() != nil {
			return
		}
		id := r.Address.String()
		emit(peripheral{id, r.LocalName(), int(r.RSSI), func(ctx context.Context) (*gattConnection, error) { return connectDesktop(ctx, r.Address) }})
	})
	if !stop() {
		<-finished
	}
	return e
}
func connectDesktop(ctx context.Context, address bt.Address) (*gattConnection, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	dev, e := bt.DefaultAdapter.Connect(address, bt.ConnectionParams{})
	if e != nil {
		return nil, e
	}
	success := false
	defer func() {
		if !success {
			dev.Disconnect()
		}
	}()
	services, e := dev.DiscoverServices(nil)
	if e != nil {
		return nil, e
	}
	props, e := propertiesFor(ctx, address.String())
	if e != nil {
		return nil, e
	}
	conn := &gattConnection{close: dev.Disconnect}
	for _, sv := range services {
		s := service{uuid: sv.UUID().String()}
		chars, e := sv.DiscoverCharacteristics(nil)
		if e != nil {
			return nil, e
		}
		for i := range chars {
			ch := &chars[i]
			id := ch.UUID().String()
			p := props(ch, s.uuid, id)
			s.chars = append(s.chars, characteristic{uuid: id, props: p,
				read: func(ctx context.Context) ([]byte, error) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					var b [512]byte
					n, e := ch.Read(b[:])
					return b[:n], e
				},
				write: func(ctx context.Context, b []byte, ack bool) error {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if ack {
						_, e := ch.Write(b)
						return e
					}
					_, e := ch.WriteWithoutResponse(b)
					return e
				},
				subscribe: func(ctx context.Context, cb func([]byte)) (func(), error) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if e := ch.EnableNotifications(cb); e != nil {
						return nil, e
					}
					return func() { ch.EnableNotifications(nil) }, nil
				},
			})
		}
		conn.services = append(conn.services, s)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	success = true
	return conn, nil
}
