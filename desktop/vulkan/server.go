// Package vulkan executes the kwvk guest compute protocol on a native GPU.
package vulkan

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"unkernel"

	"github.com/gogpu/wgpu"
)

type Server struct {
	listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
}

// Listen accepts the guest Vulkan ICD's vsock connections on port 1018.
func Listen(ctx context.Context, vm *unkernel.VM) (*Server, error) {
	shaderModule, err := vm.Assets().Naga.Read()
	if err != nil {
		return nil, fmt.Errorf("load Vulkan shader translator: %w", err)
	}
	l, e := vm.ListenVsock(1018)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Server{l, cancel, make(chan struct{})}
	go func() {
		defer close(s.done)
		stop := context.AfterFunc(ctx, func() { l.Close() })
		defer stop()
		var wg sync.WaitGroup
		defer wg.Wait()
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			wg.Go(func() {
				defer c.Close()
				stop := context.AfterFunc(ctx, func() { c.Close() })
				defer stop()
				serve(ctx, c, shaderModule)
			})
		}
	}()
	return s, nil
}
func (s *Server) Close() error { s.cancel(); <-s.done; return nil }

type request struct {
	drawMessage
	Op                                    string
	R, ID, Version, Buffer, Layout, Usage uint32
	Offset                                uint64
	Size                                  int64
	IDs, SetLayouts                       []uint32
	Stage                                 struct {
		Module             uint32
		Name               string
		SpecializationInfo json.RawMessage
	}
	Sets             []struct{ ID, Layout uint32 }
	Bindings         []layoutBinding
	DescriptorWrites []struct {
		DstSet, DstBinding, DstArrayElement, DescriptorType uint32
		BufferInfo                                          []bufferInfo
	}
	DescriptorCopies []descriptorCopy
	Cmds             []command
}
type bufferInfo struct {
	Buffer uint32
	Offset uint64
	Range  int64
}
type command struct {
	Offset            uint64
	PipelineBindPoint uint32
	Values            []byte
	drawCommand
	C                                                                               string
	Pipeline, FirstSet, GroupCountX, GroupCountY, GroupCountZ, SrcBuffer, DstBuffer uint32
	DescriptorSets, DynamicOffsets                                                  []uint32
	Regions                                                                         []copyRegion
}

func serve(ctx context.Context, c net.Conn, shaderModule []byte) {
	s := newSession(ctx)
	s.translator.wasm = shaderModule
	defer s.close()
	var header [8]byte
	for {
		if _, e := io.ReadFull(c, header[:]); e != nil {
			return
		}
		total, j := binary.LittleEndian.Uint32(header[:4]), binary.LittleEndian.Uint32(header[4:])
		padded := (uint64(j) + 3) &^ 3
		if padded > uint64(total) || total > 256<<20 {
			return
		}
		data := make([]byte, total)
		if _, e := io.ReadFull(c, data); e != nil {
			return
		}
		var m request
		if json.Unmarshal(data[:j], &m) != nil {
			return
		}
		reply, bin, e := s.handle(m, data[padded:])
		if m.R == 0 && e == nil {
			continue
		}
		if reply == nil {
			reply = map[string]any{}
		}
		reply["r"] = m.R
		if e != nil {
			if m.R > 0 {
				reply["err"] = e.Error()
			} else {
				reply["lost"] = e.Error()
			}
		}
		b, _ := json.Marshal(reply)
		n := (len(b) + 3) &^ 3
		out := make([]byte, 8+n+len(bin))
		binary.LittleEndian.PutUint32(out, uint32(n+len(bin)))
		binary.LittleEndian.PutUint32(out[4:], uint32(len(b)))
		copy(out[8:], b)
		copy(out[8+n:], bin)
		if _, err := c.Write(out); err != nil {
			return
		}
		if e != nil && m.R == 0 {
			return
		}
	}
}

type object interface{ Release() }
type session struct {
	slots      map[uint32]*setLayout
	translator translator
	graphics   graphics
	ctx        context.Context
	inst       *wgpu.Instance
	adapter    *wgpu.Adapter
	dev        *wgpu.Device
	buffers    map[uint32]*wgpu.Buffer
	sizes      map[uint32]uint64
	shaders    map[uint32][]byte
	sets       map[uint32]*descriptorSet
	layouts    map[uint32][]uint32
	pipes      map[uint32]*pipeline
}

func newSession(ctx context.Context) *session {
	return &session{slots: map[uint32]*setLayout{}, graphics: newGraphics(), ctx: ctx, buffers: map[uint32]*wgpu.Buffer{}, sizes: map[uint32]uint64{}, shaders: map[uint32][]byte{}, sets: map[uint32]*descriptorSet{}, layouts: map[uint32][]uint32{}, pipes: map[uint32]*pipeline{}}
}
func (s *session) destroy(id uint32) {
	s.graphics.destroy(id)
	if b := s.buffers[id]; b != nil {
		b.Release()
		delete(s.buffers, id)
		delete(s.sizes, id)
	}
	if p := s.pipes[id]; p != nil {
		p.close()
		delete(s.pipes, id)
	}
	delete(s.shaders, id)
	delete(s.sets, id)
	delete(s.slots, id)
	delete(s.layouts, id)
}
func (s *session) close() {
	s.translator.close(context.Background())
	for id := range s.graphics.resources {
		s.graphics.destroy(id)
	}
	for id := range s.buffers {
		s.destroy(id)
	}
	for id := range s.pipes {
		s.destroy(id)
	}
	if s.dev != nil {
		s.dev.Release()
	}
	if s.adapter != nil {
		s.adapter.Release()
	}
	if s.inst != nil {
		s.inst.Release()
	}
}

func (s *session) handle(m request, b []byte) (reply map[string]any, bin []byte, err error) {
	if m.Op == "hello" {
		if s.inst != nil || m.Version != 1 {
			return nil, nil, errors.New("unsupported or repeated kwvk hello")
		}
		if s.inst, err = wgpu.CreateInstance(nil); err != nil {
			return
		}
		if s.adapter, err = s.inst.RequestAdapter(nil); err != nil {
			return
		}
		if s.dev, err = s.adapter.RequestDevice(nil); err != nil {
			return
		}
		l := s.dev.Limits()
		formats := map[uint32]uint32{37: 4, 44: 4}
		for id := range vertexFormats {
			formats[id] |= 64
		}
		return map[string]any{"version": 1, "adapter": map[string]any{"description": s.adapter.Info().Name}, "subgroupSize": 1, "features": []string{}, "formats": formats, "limits": map[string]any{"maxBufferSize": l.MaxBufferSize, "maxBindGroups": l.MaxBindGroups, "maxStorageBufferBindingSize": l.MaxStorageBufferBindingSize, "maxComputeWorkgroupSizeX": l.MaxComputeWorkgroupSizeX, "maxComputeWorkgroupSizeY": l.MaxComputeWorkgroupSizeY, "maxComputeWorkgroupSizeZ": l.MaxComputeWorkgroupSizeZ, "maxComputeInvocationsPerWorkgroup": l.MaxComputeInvocationsPerWorkgroup}}, nil, nil
	}
	if s.dev == nil {
		return nil, nil, errors.New("missing Vulkan hello")
	}
	switch m.Op {
	case "destroy":
		for _, id := range m.IDs {
			s.destroy(id)
		}
	case "vkCreateBuffer":
		if m.Size < 1 || uint64(m.Size) > s.dev.Limits().MaxBufferSize {
			return nil, nil, errors.New("invalid buffer size")
		}
		n := (uint64(m.Size) + 15) &^ 15
		usage := wgpu.BufferUsageStorage | wgpu.BufferUsageCopySrc | wgpu.BufferUsageCopyDst
		if m.Usage&16 != 0 {
			usage |= wgpu.BufferUsageUniform
		}
		if m.Usage&64 != 0 {
			usage |= wgpu.BufferUsageIndex
		}
		if m.Usage&128 != 0 {
			usage |= wgpu.BufferUsageVertex
		}
		s.buffers[m.ID], err = s.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: n, Usage: usage})
		s.sizes[m.ID] = uint64(m.Size)
	case "writeBuffer":
		buf := s.buffers[m.Buffer]
		if buf == nil || m.Offset > s.sizes[m.Buffer] || uint64(len(b)) > s.sizes[m.Buffer]-m.Offset {
			return nil, nil, errors.New("invalid buffer write")
		}
		if len(b)%4 != 0 {
			if m.Offset+uint64(len(b)) != s.sizes[m.Buffer] {
				return nil, nil, errors.New("unaligned buffer write")
			}
			b = append(b, make([]byte, -len(b)&3)...)
		}
		err = s.dev.Queue().WriteBuffer(buf, m.Offset, b)
	case "present":
		return s.present(m)
	case "readBuffer":
		bin, err = s.read(m)
	case "vkCreateShaderModule":
		s.shaders[m.ID] = b
	case "vkCreateDescriptorSetLayout":
		s.slots[m.ID], err = makeLayout(m.Bindings)
	case "vkCreatePipelineLayout":
		s.layouts[m.ID] = m.SetLayouts
	case "vkAllocateDescriptorSets":
		for _, v := range m.Sets {
			l := s.slots[v.Layout]
			if l == nil {
				return nil, nil, errors.New("missing set layout")
			}
			s.sets[v.ID] = &descriptorSet{layout: l, buffers: make([]bufferInfo, len(l.slots))}
		}
	case "vkUpdateDescriptorSets":
		err = s.writeSets(m)
	case "vkCreateComputePipelines":
		err = s.compile(m)
	case "vkQueueSubmit":
		err = s.submit(m.Cmds)
	case "sync":
		s.dev.Poll(wgpu.PollWait)
	default:
		err = s.graphicsOp(m)
	}
	return
}
