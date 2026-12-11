package bluetooth

import (
	"context"
	"github.com/godbus/dbus/v5"
	"strings"
	bt "tinygo.org/x/bluetooth"
)

func propertiesFor(ctx context.Context, address string) (func(*bt.DeviceCharacteristic, string, string) byte, error) {
	bus, e := dbus.SystemBus()
	if e != nil {
		return nil, e
	}
	objects := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{}
	if e = bus.Object("org.bluez", "/").CallWithContext(ctx, "org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objects); e != nil {
		return nil, e
	}
	props := map[[2]string]byte{}
	match := "/dev_" + strings.ToUpper(strings.ReplaceAll(address, ":", "_")) + "/"
	mask := map[string]byte{"read": 2, "write-without-response": 4, "write": 8, "notify": 16, "indicate": 32}
	for path, obj := range objects {
		if !strings.Contains(string(path), match) {
			continue
		}
		c := obj["org.bluez.GattCharacteristic1"]
		if c == nil {
			continue
		}
		svc, _ := c["Service"].Value().(dbus.ObjectPath)
		sid, _ := objects[svc]["org.bluez.GattService1"]["UUID"].Value().(string)
		id, _ := c["UUID"].Value().(string)
		flags, _ := c["Flags"].Value().([]string)
		var p byte
		for _, f := range flags {
			p |= mask[f]
		}
		props[[2]string{strings.ToLower(sid), strings.ToLower(id)}] = p
	}
	return func(_ *bt.DeviceCharacteristic, svc, id string) byte {
		return props[[2]string{strings.ToLower(svc), strings.ToLower(id)}]
	}, nil
}
