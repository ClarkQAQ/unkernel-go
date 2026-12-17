module unkernel

go 1.27.3

require (
	github.com/ciranda-dev/kolo-audio v0.1.0
	github.com/ebitengine/purego v0.11.3
	github.com/godbus/dbus/v5 v5.1.0
	github.com/gogpu/gogpu v0.56.0
	github.com/gogpu/gpucontext v0.32.1
	github.com/gogpu/gputypes v0.9.2
	github.com/gogpu/wgpu v0.35.6
	github.com/shibukawa/hwcamera v0.1.0
	github.com/shibukawa/hwmediacodec v0.6.0
	github.com/telesma-app/ble v0.2.1
	github.com/tetratelabs/wazero v1.12.0
	github.com/tridentsx/go-usb v0.1.2
	go.bug.st/serial v1.8.0
	golang.org/x/net v0.64.0
	golang.org/x/sys v0.50.0
	golang.org/x/term v0.48.0
	gvisor.dev/gvisor v0.0.0-20261008000517-3b87f090dbda
	tinygo.org/x/bluetooth v0.17.0
)

require (
	github.com/go-ole/go-ole v1.2.6 // indirect
	github.com/go-webgpu/goffi v0.6.8 // indirect
	github.com/go-webgpu/webgpu v0.5.5 // indirect
	github.com/gogpu/naga v0.22.7 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/saltosystems/winrt-go v0.0.0-20261015065339-8ef619c103a3 // indirect
	github.com/shibukawa/hwmediacodec/mediaformat v0.1.0 // indirect
	github.com/sirupsen/logrus v1.9.3 // indirect
	github.com/soypat/cyw43439 v0.2.0 // indirect
	github.com/soypat/lneto v0.4.0 // indirect
	github.com/soypat/seqs v0.0.0-20260125140838-2c1c6b1bd69e // indirect
	github.com/tinygo-org/cbgo v0.1.0 // indirect
	github.com/tinygo-org/pio v0.3.0 // indirect
	golang.org/x/exp v0.0.0-20260727155853-b88d891fe743 // indirect
	golang.org/x/time v0.15.0 // indirect
	tinygo.org/x/espradio v0.5.0 // indirect
)

replace github.com/tetratelabs/wazero => ./pkg/wazero
