// Package mounts serves host directories to the guest's 9P2000.L client.
package mounts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strings"
	"sync"

	"unkernel/internal/tty"
	"unkernel/internal/vsock"
)

type export struct {
	root            *os.Root
	name, guestPath string
	readOnly        bool
}
type Server struct {
	h        *vsock.Host
	listener *vsock.Listener
	mu       sync.Mutex
	exports  map[string]*export
	guests   map[string]*export
	sessions map[*vsock.Conn]*session
	workers  sync.WaitGroup
	next     uint64
	closed   bool
}

func New(h *vsock.Host) (*Server, error) {
	l, err := h.Listen(564)
	if err != nil {
		return nil, err
	}
	s := &Server{h: h, listener: l, exports: make(map[string]*export), guests: make(map[string]*export), sessions: make(map[*vsock.Conn]*session)}
	go s.serve()
	return s, nil
}

func (s *Server) serve() {
	for {
		c, err := s.listener.AcceptConn()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return
		}
		ss := &session{findExport: s.lookup, fids: make(map[uint32]*fid), msize: maxSize}
		s.startSession(c, ss)
		s.mu.Unlock()
	}
}
func (s *Server) startSession(c *vsock.Conn, ss *session) {
	s.sessions[c] = ss
	s.workers.Go(func() {
		ss.run(c)
		c.Close()
		s.mu.Lock()
		delete(s.sessions, c)
		s.mu.Unlock()
	})
}
func (s *Server) lookup(name string) *export {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exports[name]
}

func (s *Server) Mount(ctx context.Context, hostPath, guestPath string, readOnly bool) error {
	if !path.IsAbs(guestPath) || strings.ContainsAny(guestPath, "\x00,") || path.Clean(guestPath) == "/" {
		return fmt.Errorf("invalid guest mount point %q", guestPath)
	}
	for v := range strings.SplitSeq(guestPath, "/") {
		if v == ".." {
			return fmt.Errorf("invalid guest mount point %q", guestPath)
		}
	}
	guestPath = path.Clean(guestPath)
	root, err := os.OpenRoot(hostPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed || s.guests[guestPath] != nil {
		s.mu.Unlock()
		root.Close()
		return fmt.Errorf("cannot mount %s: server closed or mount point in use", guestPath)
	}
	s.next++
	e := &export{root: root, name: fmt.Sprintf("fs%d", s.next), guestPath: guestPath, readOnly: readOnly}
	s.guests[guestPath], s.exports[e.name] = e, e
	s.mu.Unlock()
	args := []string{"9p", e.name, guestPath}
	if readOnly {
		args = append(args, "ro")
	}
	r, err := tty.Exec(ctx, s.h, tty.Options{Path: "/usr/bin/kwbox", Args: args, User: "root"}, nil)
	if err == nil && r.ExitCode != 0 {
		err = fmt.Errorf("mount %s: %s (exit %d)", guestPath, strings.TrimSpace(string(r.Stderr)), r.ExitCode)
	}
	if err != nil {
		s.remove(e)
	}
	return err
}

func (s *Server) Unmount(ctx context.Context, guestPath string) error {
	s.mu.Lock()
	e := s.guests[path.Clean(guestPath)]
	s.mu.Unlock()
	if e == nil {
		return errors.New("directory is not mounted")
	}
	r, err := tty.Exec(ctx, s.h, tty.Options{Path: "umount", Args: []string{e.guestPath}, User: "root"}, nil)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("unmount %s: %s (exit %d)", guestPath, strings.TrimSpace(string(r.Stderr)), r.ExitCode)
	}
	s.remove(e)
	return nil
}

func (s *Server) remove(e *export) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guests[e.guestPath] == e {
		delete(s.exports, e.name)
		delete(s.guests, e.guestPath)
		e.root.Close()
	}
}

func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.workers.Wait()
		return nil
	}
	s.closed = true
	for c := range s.sessions {
		c.Close()
	}
	for _, e := range s.exports {
		e.root.Close()
	}
	clear(s.exports)
	clear(s.guests)
	err := s.listener.Close()
	s.mu.Unlock()
	s.workers.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
