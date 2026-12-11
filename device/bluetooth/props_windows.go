package bluetooth

import (
	"context"
	bt "tinygo.org/x/bluetooth"
)

func propertiesFor(context.Context, string) (func(*bt.DeviceCharacteristic, string, string) byte, error) {
	return func(c *bt.DeviceCharacteristic, _, _ string) byte { return byte(c.Properties()) }, nil
}
