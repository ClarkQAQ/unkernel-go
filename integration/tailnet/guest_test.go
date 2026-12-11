package tailtest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"
	"testing"
	"time"

	"unkernel"
	"unkernel/internal/testassets"
	"unkernel/network"
	"unkernel/network/tailnet"
)

func TestAlpine(t *testing.T) {
	bundle := testassets.Bundle(t)
	t.Setenv("TS_NO_LOGS_NO_SUPPORT", "true")
	netns.SetEnabled(false)
	defer netns.SetEnabled(true)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cp := &testcontrol.Server{DERPMap: integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"), DNSConfig: &tailcfg.DNSConfig{Proxied: true}, MagicDNSDomain: "tail.test"}
	cp.HTTPTestServer = httptest.NewServer(cp)
	defer cp.HTTPTestServer.Close()
	url := cp.HTTPTestServer.URL
	peer := &tsnet.Server{Hostname: "peer", Dir: t.TempDir(), Ephemeral: true, ControlURL: url, UserLogf: logger.Discard}
	defer peer.Close()
	ps, e := peer.Up(ctx)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("peer %s: %v", ps.Self.DNSName, ps.TailscaleIPs)
	l, e := peer.Listen("tcp", ":8080")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	h := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello-from-tailnet") })}
	go h.Serve(l)
	defer h.Close()
	tun, e := tailnet.Open(ctx, tailnet.Config{Hostname: "guest", Dir: t.TempDir(), ControlURL: url, Ephemeral: true, Logf: logger.Discard})
	if e != nil {
		t.Fatal(e)
	}
	defer tun.Close()
	t.Logf("tun %s routes %v", tun.Address(), tun.Routes())
	vm, e := unkernel.Open(ctx, unkernel.Config{Assets: bundle, MemoryMiB: 128, Network: &network.Config{Tunnel: tun}, KernelErrors: os.Stderr})
	if e != nil {
		t.Fatal(e)
	}
	defer vm.Close()
	r, e := vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "ip link; ip route; ip a; wget -T 6 -qO- http://peer.tail.test:8080/"}}, nil)
	if e != nil || r.ExitCode != 0 || !strings.Contains(string(r.Stdout), "hello-from-tailnet") {
		t.Fatalf("GET %d %s %s %v", r.ExitCode, r.Stdout, r.Stderr, e)
	}
	r, e = vm.Exec(ctx, unkernel.Command{Path: "/bin/sh", Args: []string{"-c", "(printf 'HTTP/1.0 200 OK\\r\\nContent-Length: 11\\r\\n\\r\\nfrom-alpine'; sleep 1) | nc -lp 8066 >/tmp/peer-req 2>/tmp/nc-err &"}}, nil)
	if e != nil || r.ExitCode != 0 {
		t.Fatalf("listen %+v %v", r, e)
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, proto, dst string) (net.Conn, error) { return peer.Dial(ctx, proto, dst) }}
	defer tr.CloseIdleConnections()
	client := http.Client{Transport: tr, Timeout: 8 * time.Second}
	resp, e := client.Get("http://" + tun.Address().String() + ":8066/")
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(resp.Body)
	if e != nil || !strings.Contains(string(b), "from-alpine") {
		t.Fatalf("ingress %#v %s %v", resp.Status, b, e)
	}
}
