package bluetooth

import (
	"context"
	"errors"
	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
	ble "github.com/telesma-app/ble"
	"sync"
)

var sel = objc.RegisterName
var delegates sync.Map // Objective-C delegate -> scanner
var newDelegate = sync.OnceValues(func() (objc.Class, error) {
	if _, e := purego.Dlopen("/System/Library/Frameworks/CoreBluetooth.framework/CoreBluetooth", purego.RTLD_NOW|purego.RTLD_GLOBAL); e != nil {
		return 0, e
	}
	return objc.RegisterClass("UnkernelBLEScanDelegate", objc.GetClass("NSObject"), []*objc.Protocol{objc.GetProtocol("CBCentralManagerDelegate")}, nil, []objc.MethodDef{
		{Cmd: sel("centralManagerDidUpdateState:"), Fn: func(self objc.ID, _ objc.SEL, mgr objc.ID) {
			if v, ok := delegates.Load(self); ok {
				s := v.(*scanner)
				state := objc.Send[int](mgr, sel("state"))
				if state == 5 {
					mgr.Send(sel("scanForPeripheralsWithServices:options:"), objc.ID(0), objc.ID(0))
				} else if state >= 2 {
					select {
					case s.failed <- errors.New("CoreBluetooth adapter unavailable"):
					default:
					}
				}
			}
		}},
		{Cmd: sel("centralManager:didDiscoverPeripheral:advertisementData:RSSI:"), Fn: func(self objc.ID, _ objc.SEL, mgr, per, ad, level objc.ID) {
			v, ok := delegates.Load(self)
			if !ok {
				return
			}
			s := v.(*scanner)
			identifier := per.Send(sel("identifier")).Send(sel("UUIDString"))
			if identifier == 0 {
				return
			}
			id := objc.Send[string](identifier, sel("UTF8String"))
			var name string
			if n := per.Send(sel("name")); n != 0 {
				name = objc.Send[string](n, sel("UTF8String"))
			}
			item := peripheral{id, name, objc.Send[int](level, sel("integerValue")), func(ctx context.Context) (*gattConnection, error) { return connectDarwin(ctx, id) }}
			select {
			case s.found <- item:
			case <-s.ctx.Done():
			}
		}},
	})
})

type scanner struct {
	ctx    context.Context
	found  chan peripheral
	failed chan error
}

func nativeScan(ctx context.Context, emit func(peripheral)) error {
	class, e := newDelegate()
	if e != nil {
		return e
	}
	self := objc.ID(class).Send(sel("new"))
	s := &scanner{ctx, make(chan peripheral, 32), make(chan error, 1)}
	delegates.Store(self, s)
	defer func() { delegates.Delete(self); self.Send(sel("release")) }()
	var makeQueue func(string, uintptr) uintptr
	var release func(uintptr)
	sys, e := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW)
	if e != nil {
		return e
	}
	defer purego.Dlclose(sys)
	purego.RegisterLibFunc(&makeQueue, sys, "dispatch_queue_create")
	purego.RegisterLibFunc(&release, sys, "dispatch_release")
	q := makeQueue("unkernel.bluetooth.scan", 0)
	if q == 0 {
		return errors.New("could not create Bluetooth dispatch queue")
	}
	defer release(q)
	mgr := objc.ID(objc.GetClass("CBCentralManager")).Send(sel("alloc")).Send(sel("initWithDelegate:queue:options:"), self, q, objc.ID(0))
	if mgr == 0 {
		return errors.New("could not initialize CoreBluetooth central")
	}
	defer func() { mgr.Send(sel("stopScan")); mgr.Send(sel("setDelegate:"), objc.ID(0)); mgr.Send(sel("release")) }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-s.failed:
			return e
		case p := <-s.found:
			emit(p)
		}
	}
}
func connectDarwin(ctx context.Context, id string) (*gattConnection, error) {
	per, e := ble.Open(ctx, ble.Identifier(id))
	if e != nil {
		return nil, e
	}
	ok := false
	defer func() {
		if !ok {
			per.Close()
		}
	}()
	svcs, e := per.DiscoverServices(ctx)
	if e != nil {
		return nil, e
	}
	conn := &gattConnection{close: per.Close}
	for _, src := range svcs {
		s := service{uuid: src.UUID().String()}
		chars, e := src.DiscoverCharacteristics(ctx)
		if e != nil {
			return nil, e
		}
		for _, ch := range chars {
			// The CoreBluetooth wrapper exposes acknowledged writes only.
			props := byte(ch.Properties()) &^ 4
			s.chars = append(s.chars, characteristic{uuid: ch.UUID().String(), props: props, read: ch.Read, write: func(ctx context.Context, b []byte, _ bool) error { return ch.Write(ctx, b) }, subscribe: func(ctx context.Context, cb func([]byte)) (func(), error) {
				sub, e := ch.Subscribe(ctx)
				if e != nil {
					return nil, e
				}
				go func() {
					for {
						select {
						case <-ctx.Done():
							return
						case b, ok := <-sub.Listen():
							if !ok {
								return
							}
							cb(b)
						}
					}
				}()
				return func() { sub.Close() }, nil
			}})
		}
		conn.services = append(conn.services, s)
	}
	ok = true
	return conn, nil
}
