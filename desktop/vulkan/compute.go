package vulkan

import (
	"errors"
	"fmt"
	"github.com/gogpu/gputypes"
	"github.com/gogpu/wgpu"
)

type pipeline struct {
	code       *wgpu.ComputePipeline
	groups     []*wgpu.BindGroupLayout
	layout     *wgpu.PipelineLayout
	shader     *wgpu.ShaderModule
	reflection reflected
}

func (p *pipeline) close() {
	if p.code != nil {
		p.code.Release()
	}
	if p.layout != nil {
		p.layout.Release()
	}
	for _, g := range p.groups {
		if g != nil {
			g.Release()
		}
	}
	if p.shader != nil {
		p.shader.Release()
	}
}

func (s *session) compile(m request) (err error) {
	spv := s.shaders[m.Stage.Module]
	layout, ok := s.layouts[m.Layout]
	if spv == nil || !ok {
		return errors.New("shader module or layout missing")
	}
	if len(m.Stage.SpecializationInfo) > 0 {
		return errors.New("SPIR-V specialization unavailable")
	}
	limits := s.dev.Limits()
	opts := fmt.Sprintf("stage=compute\nentry=%s\npushGroup=%d\nlimits=%d,%d,%d,%d\nsubgroupSize=1\n", m.Stage.Name, len(layout), limits.MaxComputeWorkgroupSizeX, limits.MaxComputeWorkgroupSizeY, limits.MaxComputeWorkgroupSizeZ, limits.MaxComputeInvocationsPerWorkgroup)
	arrays, e := s.arrayOptions(layout)
	if e != nil {
		return e
	}
	r, e := s.translator.translate(s.ctx, spv, opts+arrays)
	if e != nil {
		return e
	}
	ngroups := len(layout)
	if r.PushConstantSize > 0 {
		if r.PushConstantSize > 256 {
			return errors.New("push constants exceed 256 bytes")
		}
		ngroups++
	}
	p := &pipeline{reflection: r, groups: make([]*wgpu.BindGroupLayout, ngroups)}
	defer func() {
		if err != nil {
			p.close()
		}
	}()
	entries := make([][]gputypes.BindGroupLayoutEntry, ngroups)
	for _, b := range r.Bindings {
		var t gputypes.BufferBindingType
		switch b.Kind {
		case "uniform":
			t = gputypes.BufferBindingTypeUniform
		case "storage":
			t = gputypes.BufferBindingTypeStorage
		case "read-only-storage":
			t = gputypes.BufferBindingTypeReadOnlyStorage
		default:
			return fmt.Errorf("unsupported GPU binding %s", b.Kind)
		}
		if int(b.Group) >= len(entries) {
			return errors.New("shader uses undeclared descriptor set")
		}
		entries[b.Group] = append(entries[b.Group], gputypes.BindGroupLayoutEntry{Binding: b.WGSLBinding, Visibility: wgpu.ShaderStageCompute, Buffer: &gputypes.BufferBindingLayout{Type: t}})
	}
	if r.PushConstantSize > 0 {
		entries[len(layout)] = []gputypes.BindGroupLayoutEntry{{Binding: 0, Visibility: wgpu.ShaderStageCompute, Buffer: &gputypes.BufferBindingLayout{Type: gputypes.BufferBindingTypeUniform}}}
	}
	for i := range entries {
		p.groups[i], err = s.dev.CreateBindGroupLayout(&wgpu.BindGroupLayoutDescriptor{Entries: entries[i]})
		if err != nil {
			return err
		}
	}
	if p.layout, err = s.dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{BindGroupLayouts: p.groups}); err != nil {
		return err
	}
	if p.shader, err = s.dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{WGSL: r.WGSL}); err != nil {
		return err
	}
	if p.code, err = s.dev.CreateComputePipeline(&wgpu.ComputePipelineDescriptor{Layout: p.layout, Module: p.shader, EntryPoint: r.EntryPoint}); err != nil {
		return err
	}
	s.pipes[m.ID] = p
	return nil
}

func (s *session) submit(cmds []command) error {
	enc, e := s.dev.CreateCommandEncoder(nil)
	if e != nil {
		return e
	}
	var tmp []object
	var push [256]byte
	defer func() {
		for _, g := range tmp {
			g.Release()
		}
	}()
	var rp *wgpu.RenderPassEncoder
	var gp rasterPipe
	type vertexRange struct {
		buffer *wgpu.Buffer
		offset uint64
	}
	vertices := make(map[uint32]vertexRange)
	var index vertexRange
	var indexFormat gputypes.IndexFormat
	var p *pipeline
	sets := map[uint32]boundSet{}
	for _, c := range cmds {
		switch c.C {
		case "vkCmdBindPipeline":
			if c.PipelineBindPoint == 0 {
				gp = s.graphics.pipes[c.Pipeline]
				if gp.pipe == nil {
					return errors.New("unknown graphics pipeline")
				}
				continue
			}
			p = s.pipes[c.Pipeline]
			if p == nil {
				return errors.New("unknown compute pipeline")
			}
		case "vkCmdBindDescriptorSets":
			offs := c.DynamicOffsets
			for i, id := range c.DescriptorSets {
				d := s.sets[id]
				if d == nil {
					return errors.New("missing descriptor set")
				}
				bs := boundSet{set: d, offsets: map[descriptorKey]uint32{}}
				for _, key := range d.layout.dynamic {
					if len(offs) == 0 {
						return errors.New("missing dynamic offset")
					}
					bs.offsets[key] = offs[0]
					offs = offs[1:]
				}
				sets[c.FirstSet+uint32(i)] = bs
			}
			if len(offs) != 0 {
				return errors.New("too many dynamic offsets")
			}
		case "vkCmdPushConstants":
			if c.Offset > 256 || uint64(len(c.Values)) > 256-c.Offset {
				return errors.New("push constant range exceeds limit")
			}
			copy(push[c.Offset:], c.Values)
		case "vkCmdDispatch":
			if p == nil {
				return errors.New("dispatch without compute pipeline")
			}
			entries := make([][]wgpu.BindGroupEntry, len(p.groups))
			for _, b := range p.reflection.Bindings {
				bound := sets[b.Set]
				key := descriptorKey{b.Binding, b.ArrayIndex}
				rangeInfo, e := bound.set.rangeAt(key.binding, key.index, 1)
				if e != nil {
					return e
				}
				v := rangeInfo[0]
				v.Offset += uint64(bound.offsets[key])
				if v.Buffer == 0 || s.buffers[v.Buffer] == nil || v.Offset > s.sizes[v.Buffer] {
					return errors.New("missing compute buffer binding")
				}
				size := s.sizes[v.Buffer] - v.Offset
				if v.Range >= 0 {
					if uint64(v.Range) > size {
						return errors.New("descriptor range exceeds buffer")
					}
					size = uint64(v.Range)
				}
				entries[b.Group] = append(entries[b.Group], wgpu.BindGroupEntry{Binding: b.WGSLBinding, Buffer: s.buffers[v.Buffer], Offset: v.Offset, Size: size})
			}
			if p.reflection.PushConstantSize > 0 {
				buf, e := s.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: 256, Usage: wgpu.BufferUsageUniform | wgpu.BufferUsageCopyDst})
				if e != nil {
					return e
				}
				tmp = append(tmp, buf)
				if e = s.dev.Queue().WriteBuffer(buf, 0, push[:]); e != nil {
					return e
				}
				entries[len(entries)-1] = []wgpu.BindGroupEntry{{Binding: 0, Buffer: buf, Size: 256}}
			}
			groups := make([]*wgpu.BindGroup, len(p.groups))
			for i, g := range p.groups {
				groups[i], e = s.dev.CreateBindGroup(&wgpu.BindGroupDescriptor{Layout: g, Entries: entries[i]})
				if e != nil {
					return e
				}
				tmp = append(tmp, groups[i])
			}
			pass, e := enc.BeginComputePass(nil)
			if e != nil {
				return e
			}
			pass.SetPipeline(p.code)
			for i, g := range groups {
				pass.SetBindGroup(uint32(i), g, nil)
			}
			scale := p.reflection.DispatchScale
			pass.Dispatch(c.GroupCountX*max(1, scale[0]), c.GroupCountY*max(1, scale[1]), c.GroupCountZ*max(1, scale[2]))
			if e = pass.End(); e != nil {
				return e
			}
		case "vkCmdBeginRenderPass":
			if rp != nil {
				return errors.New("nested render pass")
			}
			rp, e = s.beginRender(enc, c)
			if e != nil {
				return e
			}
		case "vkCmdBindVertexBuffers":
			if len(c.Buffers) != len(c.Offsets) {
				return errors.New("mismatched vertex bindings")
			}
			for i, id := range c.Buffers {
				if s.buffers[id] == nil || c.Offsets[i] > s.sizes[id] {
					return errors.New("invalid vertex buffer range")
				}
				vertices[c.FirstBinding+uint32(i)] = vertexRange{s.buffers[id], c.Offsets[i]}
			}
		case "vkCmdBindIndexBuffer":
			if s.buffers[c.Buffer] == nil || c.Offset > s.sizes[c.Buffer] || c.IndexType > 1 {
				return errors.New("invalid index buffer")
			}
			index = vertexRange{s.buffers[c.Buffer], c.Offset}
			indexFormat = gputypes.IndexFormatUint16
			if c.IndexType == 1 {
				indexFormat = gputypes.IndexFormatUint32
			}
		case "vkCmdDraw", "vkCmdDrawIndexed":
			if rp == nil || gp.pipe == nil {
				return errors.New("missing active render pipeline")
			}
			rp.SetPipeline(gp.pipe)
			if v := gp.viewport; v != nil {
				rp.SetViewport(gputypes.Viewport{X: v.X, Y: v.Y, Width: v.Width, Height: v.Height, MinDepth: v.MinDepth, MaxDepth: v.MaxDepth})
			}
			if r := gp.scissor; r != nil {
				rp.SetScissorRect(gputypes.ScissorRect{X: r.Offset.X, Y: r.Offset.Y, Width: r.Extent.Width, Height: r.Extent.Height})
			}
			for slot, id := range gp.vertexBindings {
				b := vertices[id]
				if b.buffer == nil {
					return fmt.Errorf("missing vertex binding %d", id)
				}
				rp.SetVertexBuffer(uint32(slot), b.buffer, b.offset)
			}
			if c.C == "vkCmdDrawIndexed" {
				if index.buffer == nil {
					return errors.New("missing index buffer")
				}
				rp.SetIndexBuffer(index.buffer, indexFormat, index.offset)
				rp.DrawIndexed(gputypes.DrawIndexedArgs{IndexCount: c.IndexCount, InstanceCount: c.InstanceCount, FirstIndex: c.FirstIndex, BaseVertex: c.VertexOffset, FirstInstance: c.FirstInstance})
			} else {
				rp.Draw(gputypes.DrawArgs{VertexCount: c.VertexCount, InstanceCount: c.InstanceCount, FirstVertex: c.FirstVertex, FirstInstance: c.FirstInstance})
			}
		case "vkCmdEndRenderPass":
			if rp == nil {
				return errors.New("render pass missing")
			}
			if e = rp.End(); e != nil {
				return e
			}
			rp = nil
		case "vkCmdClearColorImage":
			if e = s.clearImage(enc, c); e != nil {
				return e
			}
		case "vkCmdCopyImageToBuffer":
			if e = s.copyImage(enc, c); e != nil {
				return e
			}
		case "vkCmdCopyBuffer":
			src, dst := s.buffers[c.SrcBuffer], s.buffers[c.DstBuffer]
			if src == nil || dst == nil {
				return errors.New("copy references missing buffer")
			}
			for _, r := range c.Regions {
				enc.CopyBufferToBuffer(src, r.SrcOffset, dst, r.DstOffset, r.Size)
			}
		case "vkCmdPipelineBarrier":
		// Buffer copies and separate WebGPU compute passes have implicit ordering.
		default:
			return fmt.Errorf("unsupported compute command %s", c.C)
		}
	}
	cb, e := enc.Finish()
	if e != nil {
		return e
	}
	defer cb.Release()
	if _, e = s.dev.Queue().Submit(cb); e != nil {
		return e
	}
	s.dev.Poll(wgpu.PollWait)
	return nil
}
func (s *session) read(m request) ([]byte, error) {
	src := s.buffers[m.Buffer]
	size := s.sizes[m.Buffer]
	if src == nil || m.Offset > size {
		return nil, errors.New("invalid readback")
	}
	n := size - m.Offset
	if m.Size >= 0 {
		n = min(n, uint64(m.Size))
	}
	if n == 0 {
		return []byte{}, nil
	}
	start := m.Offset &^ 3
	length := ((m.Offset + n + 3) &^ 3) - start
	b, e := s.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: length, Usage: wgpu.BufferUsageMapRead | wgpu.BufferUsageCopyDst})
	if e != nil {
		return nil, e
	}
	defer b.Release()
	enc, e := s.dev.CreateCommandEncoder(nil)
	if e != nil {
		return nil, e
	}
	enc.CopyBufferToBuffer(src, start, b, 0, length)
	cb, e := enc.Finish()
	if e != nil {
		return nil, e
	}
	defer cb.Release()
	if _, e = s.dev.Queue().Submit(cb); e != nil {
		return nil, e
	}
	if e = b.Map(s.ctx, wgpu.MapModeRead, 0, length); e != nil {
		return nil, e
	}
	defer b.Unmap()
	r, e := b.MappedRange(0, length)
	if e != nil {
		return nil, e
	}
	off := m.Offset - start
	return append([]byte(nil), r.Bytes()[off:off+n]...), nil
}
