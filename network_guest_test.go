package unkernel_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"unkernel"
	"unkernel/internal/testassets"
	"unkernel/network"
)

func TestGuestHTTPTransport(t *testing.T) {
	vm := open(t, unkernel.Config{MemoryMiB: 128})
	res := shell(t, vm, `cat >/tmp/serve <<'EOF'
#!/bin/sh
cr=$(printf '\r')
while IFS= read -r line && [ "$line" != "$cr" ]; do :; done
printf 'HTTP/1.1 200 OK\r\nContent-Length: 12\r\nConnection: close\r\n\r\nfrom-alpine\n'
EOF
chmod +x /tmp/serve
nc -l -s 127.0.0.1 -p 8080 -e /tmp/serve </dev/null >/dev/null 2>&1 &
while ! grep -q ':1F90 ' /proc/net/tcp; do kill -0 $! || exit 1; sleep 0.01; done`)
	if res.ExitCode != 0 {
		t.Fatalf("guest listener: %s", res.Stderr)
	}
	transport := vm.HTTPTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("http://guest:8080/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(b) != "from-alpine\n" {
		t.Fatalf("guest HTTP status %d, body %q, error %v", resp.StatusCode, b, err)
	}
}

func TestGuestSOCKS5(t *testing.T) {
	testassets.Dir(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	proxy := make(chan error, 1)
	go func() {
		proxy <- func() error {
			c, e := l.Accept()
			if e != nil {
				return e
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(8 * time.Second))
			read := func(n int) ([]byte, error) { b := make([]byte, n); _, e := io.ReadFull(c, b); return b, e }
			h, e := read(2)
			if e != nil {
				return e
			}
			if h[0] != 5 {
				return fmt.Errorf("SOCKS version %d", h[0])
			}
			if _, e = read(int(h[1])); e != nil {
				return e
			}
			if _, e = c.Write([]byte{5, 0}); e != nil {
				return e
			}
			h, e = read(5)
			if e != nil {
				return e
			}
			if h[1] != 1 || h[3] != 3 {
				return fmt.Errorf("expected SOCKS domain CONNECT, got %v", h)
			}
			name, e := read(int(h[4]))
			if e != nil {
				return e
			}
			if string(name) != "guest-proxy.invalid" {
				return fmt.Errorf("unexpected DNS name %s", name)
			}
			p, e := read(2)
			if e != nil {
				return e
			}
			if p[0] != 0 || p[1] != 80 {
				return fmt.Errorf("port %v", p)
			}
			if _, e = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80}); e != nil {
				return e
			}
			r := bufio.NewReader(c)
			for {
				line, e := r.ReadString('\n')
				if e != nil {
					return e
				}
				if line == "\r\n" {
					break
				}
			}
			const body = "through-go-socks5"
			_, e = io.WriteString(c, "HTTP/1.0 200 OK\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
			return e
		}()
	}()
	v := open(t, unkernel.Config{MemoryMiB: 128, Network: &network.Config{Mode: network.SOCKS5, ProxyURL: "socks5://" + l.Addr().String()}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, err := v.Exec(ctx, unkernel.Command{Path: "/bin/busybox", Args: []string{"wget", "-T", "5", "-qO-", "http://guest-proxy.invalid/"}}, nil)
	if err != nil || r.ExitCode != 0 || string(r.Stdout) != "through-go-socks5" {
		t.Fatalf("wget %+v %v", r, err)
	}
	if err = <-proxy; err != nil {
		t.Fatal(err)
	}
}
