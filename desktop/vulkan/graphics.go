package vulkan

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gogpu/gputypes"
	"github.com/gogpu/wgpu"
)

type extent struct{ Width, Height, Depth uint32 }
type rect struct {
	Offset struct{ X, Y uint32 }
	Extent extent
}
type viewport struct{ X, Y, Width, Height, MinDepth, MaxDepth float32 }
type drawMessage struct {
	Readback                                                                             *int
	External                                                                             bool
	Image, RenderPass, Format, Samples, ArrayLayers, MipLevels, ImageType, Width, Height uint32
	Extent                                                                               extent
	Attachments                                                                          json.RawMessage
	Stages                                                                               []struct {
		Module, Stage uint32
		Name          string
	}
	Subpasses []struct {
		ColorAttachments       []struct{ Attachment uint32 }
		DepthStencilAttachment json.RawMessage
		InputAttachments       []json.RawMessage
		ResolveAttachments     []json.RawMessage
	}
	ViewportState struct {
		Viewports []viewport
		Scissors  []rect
	}
	InputAssemblyState struct{ Topology uint32 }
	VertexInputState   struct {
		VertexBindingDescriptions   []struct{ Binding, Stride, InputRate uint32 }
		VertexAttributeDescriptions []struct{ Binding, Location, Format, Offset uint32 }
	}
	RasterizationState struct{ FrontFace, CullMode, PolygonMode uint32 }
	ColorBlendState    struct {
		Attachments []struct{ ColorWriteMask, BlendEnable uint32 }
	}
}
type drawCommand struct {
	FirstBinding                                                                              uint32
	Buffers                                                                                   []uint32
	Offsets                                                                                   []uint64
	Buffer, IndexType, IndexCount, FirstIndex                                                 uint32
	VertexOffset                                                                              int32
	Image                                                                                     uint32
	Color                                                                                     struct{ Float32 [4]float64 }
	Ranges                                                                                    []subresource
	Framebuffer, RenderPass, VertexCount, InstanceCount, FirstVertex, FirstInstance, SrcImage uint32
	RenderArea                                                                                rect
	ClearValues                                                                               []struct{ Color struct{ Float32 [4]float64 } }
}
type subresource struct{ BaseMipLevel, LevelCount, BaseArrayLayer, LayerCount uint32 }
type copyRegion struct {
	SrcOffset, DstOffset, Size, BufferOffset uint64
	BufferRowLength, BufferImageHeight       uint32
	ImageOffset                              struct{ X, Y, Z uint32 }
	ImageExtent                              extent
	ImageSubresource                         struct{ MipLevel, BaseArrayLayer, LayerCount uint32 }
}
type attachment struct{ Format, LoadOp, StoreOp uint32 }
type colorPass struct {
	attachments []attachment
	colors      []int
}
type rasterPipe struct {
	vertexBindings []uint32
	pipe           *wgpu.RenderPipeline
	viewport       *viewport
	scissor        *rect
}
type graphics struct {
	sizes     map[uint32]extent
	resources map[uint32]object
	images    map[uint32]*wgpu.Texture
	views     map[uint32]*wgpu.TextureView
	passes    map[uint32]colorPass
	frames    map[uint32][]uint32
	pipes     map[uint32]rasterPipe
}

func newGraphics() graphics {
	return graphics{sizes: map[uint32]extent{}, resources: map[uint32]object{}, images: map[uint32]*wgpu.Texture{}, views: map[uint32]*wgpu.TextureView{}, passes: map[uint32]colorPass{}, frames: map[uint32][]uint32{}, pipes: map[uint32]rasterPipe{}}
}
func (g *graphics) destroy(id uint32) {
	if obj := g.resources[id]; obj != nil {
		obj.Release()
	}
	delete(g.resources, id)
	delete(g.images, id)
	delete(g.sizes, id)
	delete(g.views, id)
	delete(g.passes, id)
	delete(g.frames, id)
	delete(g.pipes, id)
}
func format(id uint32) (gputypes.TextureFormat, error) {
	switch id {
	case 37:
		return gputypes.TextureFormatRGBA8Unorm, nil
	case 44:
		return gputypes.TextureFormatBGRA8Unorm, nil
	}
	return 0, fmt.Errorf("unsupported Vulkan format %d", id)
}
func (s *session) graphicsOp(m request) error {
	g := &s.graphics
	switch m.Op {
	case "vkCreateImage":
		if m.ImageType != 1 || m.Samples != 1 || m.Extent.Depth != 1 {
			return errors.New("kwvk requires single-sampled 2D images")
		}
		f, e := format(m.Format)
		if e != nil {
			return e
		}
		usage := wgpu.TextureUsageCopySrc | wgpu.TextureUsageCopyDst
		if m.Usage&(16|2) != 0 {
			usage |= wgpu.TextureUsageRenderAttachment
		}
		t, e := s.dev.CreateTexture(&wgpu.TextureDescriptor{Size: wgpu.Extent3D{Width: m.Extent.Width, Height: m.Extent.Height, DepthOrArrayLayers: m.ArrayLayers}, Format: f, MipLevelCount: m.MipLevels, SampleCount: 1, Dimension: gputypes.TextureDimension2D, Usage: usage})
		if e != nil {
			return e
		}
		g.images[m.ID] = t
		g.sizes[m.ID] = m.Extent
		g.resources[m.ID] = t
	case "vkCreateImageView":
		img := g.images[m.Image]
		if img == nil {
			return errors.New("image missing")
		}
		v, e := s.dev.CreateTextureView(img, nil)
		if e != nil {
			return e
		}
		g.views[m.ID] = v
		g.resources[m.ID] = v
	case "vkCreateRenderPass", "vkCreateRenderPass2":
		if len(m.Subpasses) != 1 || len(m.Subpasses[0].InputAttachments) > 0 || len(m.Subpasses[0].ResolveAttachments) > 0 || len(m.Subpasses[0].DepthStencilAttachment) > 0 {
			return errors.New("unsupported render subpasses")
		}
		var p colorPass
		if e := json.Unmarshal(m.Attachments, &p.attachments); e != nil {
			return e
		}
		for _, a := range m.Subpasses[0].ColorAttachments {
			if uint64(a.Attachment) >= uint64(len(p.attachments)) {
				return errors.New("invalid color attachment")
			}
			p.colors = append(p.colors, int(a.Attachment))
		}
		g.passes[m.ID] = p
	case "vkCreateFramebuffer":
		var ids []uint32
		if e := json.Unmarshal(m.Attachments, &ids); e != nil {
			return e
		}
		for _, id := range ids {
			if g.views[id] == nil {
				return errors.New("framebuffer view missing")
			}
		}
		g.frames[m.ID] = ids
	case "vkCreateGraphicsPipelines":
		return s.raster(m)
	default:
		return fmt.Errorf("unsupported kwvk operation %s", m.Op)
	}
	return nil
}
func (s *session) raster(m request) error {
	p, ok := s.graphics.passes[m.RenderPass]
	if !ok || len(m.Stages) != 2 {
		return errors.New("missing graphics stages or render pass")
	}
	if len(s.layouts[m.Layout]) > 0 || m.RasterizationState.PolygonMode != 0 {
		return errors.New("unsupported graphics layout or polygon mode")
	}
	topo := []gputypes.PrimitiveTopology{gputypes.PrimitiveTopologyPointList, gputypes.PrimitiveTopologyLineList, gputypes.PrimitiveTopologyLineStrip, gputypes.PrimitiveTopologyTriangleList, gputypes.PrimitiveTopologyTriangleStrip}
	if int(m.InputAssemblyState.Topology) >= len(topo) {
		return errors.New("unknown primitive topology")
	}
	layout, e := s.dev.CreatePipelineLayout(&wgpu.PipelineLayoutDescriptor{})
	if e != nil {
		return e
	}
	defer layout.Release()
	desc := wgpu.RenderPipelineDescriptor{Layout: layout, Primitive: gputypes.PrimitiveState{Topology: topo[m.InputAssemblyState.Topology], CullMode: gputypes.CullMode(m.RasterizationState.CullMode), FrontFace: gputypes.FrontFace(m.RasterizationState.FrontFace)}}
	var result rasterPipe
	if len(m.ViewportState.Viewports) > 0 {
		result.viewport = &m.ViewportState.Viewports[0]
	}
	if len(m.ViewportState.Scissors) > 0 {
		result.scissor = &m.ViewportState.Scissors[0]
	}
	for _, st := range m.Stages {
		kind := "vertex"
		flip := 1
		if st.Stage == 16 {
			kind = "fragment"
			flip = 0
		} else if st.Stage != 1 {
			return errors.New("unsupported graphics shader stage")
		}
		r, e := s.translator.translate(s.ctx, s.shaders[st.Module], fmt.Sprintf("stage=%s\nentry=%s\nflipY=%d\n", kind, st.Name, flip))
		if e != nil {
			return e
		}
		if len(r.Bindings) > 0 || r.PushConstantSize != 0 {
			return errors.New("graphics shader bindings unavailable")
		}
		shader, e := s.dev.CreateShaderModule(&wgpu.ShaderModuleDescriptor{WGSL: r.WGSL})
		if e != nil {
			return e
		}
		defer shader.Release()
		if kind == "vertex" {
			desc.Vertex = wgpu.VertexState{Module: shader, EntryPoint: r.EntryPoint}
			slots := make(map[uint32]int)
			for _, b := range m.VertexInputState.VertexBindingDescriptions {
				mode := gputypes.VertexStepModeVertex
				if b.InputRate == 1 {
					mode = gputypes.VertexStepModeInstance
				}
				slots[b.Binding] = len(result.vertexBindings)
				result.vertexBindings = append(result.vertexBindings, b.Binding)
				desc.Vertex.Buffers = append(desc.Vertex.Buffers, gputypes.VertexBufferLayout{ArrayStride: uint64(b.Stride), StepMode: mode})
			}
			for _, a := range m.VertexInputState.VertexAttributeDescriptions {
				slot, ok := slots[a.Binding]
				if !ok {
					return fmt.Errorf("unknown vertex binding %d", a.Binding)
				}
				f, ok := vertexFormats[a.Format]
				if !ok {
					return fmt.Errorf("unsupported vertex format %d", a.Format)
				}
				b := &desc.Vertex.Buffers[slot]
				b.Attributes = append(b.Attributes, gputypes.VertexAttribute{Format: f, Offset: uint64(a.Offset), ShaderLocation: a.Location})
			}
			continue
		}
		fs := &wgpu.FragmentState{Module: shader, EntryPoint: r.EntryPoint}
		for i, a := range p.colors {
			f, e := format(p.attachments[a].Format)
			if e != nil {
				return e
			}
			if i >= len(m.ColorBlendState.Attachments) || m.ColorBlendState.Attachments[i].BlendEnable != 0 {
				return errors.New("unsupported color blend")
			}
			fs.Targets = append(fs.Targets, gputypes.ColorTargetState{Format: f, WriteMask: gputypes.ColorWriteMask(m.ColorBlendState.Attachments[i].ColorWriteMask)})
		}
		desc.Fragment = fs
	}
	result.pipe, e = s.dev.CreateRenderPipeline(&desc)
	if e != nil {
		return e
	}
	s.graphics.pipes[m.ID] = result
	s.graphics.resources[m.ID] = result.pipe
	return nil
}

var vertexFormats = map[uint32]gputypes.VertexFormat{
	37: gputypes.VertexFormatUnorm8x4, 38: gputypes.VertexFormatSnorm8x4,
	41: gputypes.VertexFormatUint8x4, 42: gputypes.VertexFormatSint8x4,
	83: gputypes.VertexFormatFloat16x2, 97: gputypes.VertexFormatFloat16x4,
	98: gputypes.VertexFormatUint32, 99: gputypes.VertexFormatSint32, 100: gputypes.VertexFormatFloat32,
	101: gputypes.VertexFormatUint32x2, 102: gputypes.VertexFormatSint32x2, 103: gputypes.VertexFormatFloat32x2,
	104: gputypes.VertexFormatUint32x3, 105: gputypes.VertexFormatSint32x3, 106: gputypes.VertexFormatFloat32x3,
	107: gputypes.VertexFormatUint32x4, 108: gputypes.VertexFormatSint32x4, 109: gputypes.VertexFormatFloat32x4,
}

func (s *session) beginRender(enc *wgpu.CommandEncoder, c command) (*wgpu.RenderPassEncoder, error) {
	p, ok := s.graphics.passes[c.RenderPass]
	if !ok {
		return nil, errors.New("unknown render pass")
	}
	ids := s.graphics.frames[c.Framebuffer]
	d := wgpu.RenderPassDescriptor{}
	for _, idx := range p.colors {
		if idx >= len(ids) || s.graphics.views[ids[idx]] == nil {
			return nil, errors.New("missing framebuffer attachment")
		}
		a := p.attachments[idx]
		out := wgpu.RenderPassColorAttachment{View: s.graphics.views[ids[idx]], LoadOp: gputypes.LoadOpLoad, StoreOp: gputypes.StoreOpStore}
		if a.LoadOp != 0 {
			out.LoadOp = gputypes.LoadOpClear
			if idx < len(c.ClearValues) {
				v := c.ClearValues[idx].Color.Float32
				out.ClearValue = gputypes.Color{R: v[0], G: v[1], B: v[2], A: v[3]}
			}
		}
		if a.StoreOp == 1 {
			out.StoreOp = gputypes.StoreOpDiscard
		}
		d.ColorAttachments = append(d.ColorAttachments, out)
	}
	return enc.BeginRenderPass(&d)
}
func (s *session) copyImage(enc *wgpu.CommandEncoder, c command) error {
	src, dst := s.graphics.images[c.SrcImage], s.buffers[c.DstBuffer]
	if src == nil || dst == nil {
		return errors.New("missing image or destination buffer")
	}
	for _, r := range c.Regions {
		height := r.BufferImageHeight
		if height == 0 {
			height = r.ImageExtent.Height
		}
		width := r.BufferRowLength
		if width == 0 {
			width = r.ImageExtent.Width
		}
		stride := uint64(width) * 4
		// WebGPU needs a 256-byte pitch between rows. A single row has no pitch restriction.
		for layer := uint32(0); layer < r.ImageSubresource.LayerCount; layer++ {
			for y := uint32(0); y < r.ImageExtent.Height; y++ {
				offset := r.BufferOffset + (uint64(layer)*uint64(height)+uint64(y))*stride
				if offset > s.sizes[c.DstBuffer] || uint64(r.ImageExtent.Width)*4 > s.sizes[c.DstBuffer]-offset {
					return errors.New("image copy exceeds buffer")
				}
				enc.CopyTextureToBuffer(src, dst, []wgpu.BufferTextureCopy{{BufferLayout: wgpu.ImageDataLayout{Offset: offset, BytesPerRow: uint32((stride + 255) &^ 255), RowsPerImage: 1}, TextureBase: wgpu.ImageCopyTexture{Texture: src, MipLevel: r.ImageSubresource.MipLevel, Origin: wgpu.Origin3D{X: r.ImageOffset.X, Y: r.ImageOffset.Y + y, Z: r.ImageSubresource.BaseArrayLayer + layer}}, Size: wgpu.Extent3D{Width: r.ImageExtent.Width, Height: 1, DepthOrArrayLayers: 1}}})
			}
		}
	}
	return nil
}

func (s *session) clearImage(enc *wgpu.CommandEncoder, c command) error {
	img := s.graphics.images[c.Image]
	if img == nil {
		return errors.New("unknown image to clear")
	}
	for _, r := range c.Ranges {
		if r.BaseMipLevel != 0 || r.BaseArrayLayer != 0 || r.LayerCount != 1 || r.LevelCount != 1 {
			return errors.New("unsupported image clear range")
		}
	}
	v, e := s.dev.CreateTextureView(img, nil)
	if e != nil {
		return e
	}
	defer v.Release()
	color := c.Color.Float32
	pass, e := enc.BeginRenderPass(&wgpu.RenderPassDescriptor{ColorAttachments: []wgpu.RenderPassColorAttachment{{View: v, LoadOp: gputypes.LoadOpClear, StoreOp: gputypes.StoreOpStore, ClearValue: gputypes.Color{R: color[0], G: color[1], B: color[2], A: color[3]}}}})
	if e != nil {
		return e
	}
	return pass.End()
}
func (s *session) present(m request) (map[string]any, []byte, error) {
	img := s.graphics.images[m.Image]
	if img == nil {
		return nil, nil, errors.New("missing swapchain image")
	}
	sz := s.graphics.sizes[m.Image]
	row := sz.Width * 4
	reply := map[string]any{"width": sz.Width, "height": sz.Height, "stride": row}
	if m.External {
		return nil, nil, errors.New("unregistered external image")
	}
	if m.Readback != nil && *m.Readback == 0 {
		return reply, nil, nil
	}
	pitch := (row + 255) &^ 255
	n := uint64(pitch) * uint64(sz.Height)
	stage, e := s.dev.CreateBuffer(&wgpu.BufferDescriptor{Size: n, Usage: wgpu.BufferUsageMapRead | wgpu.BufferUsageCopyDst})
	if e != nil {
		return nil, nil, e
	}
	defer stage.Release()
	enc, e := s.dev.CreateCommandEncoder(nil)
	if e != nil {
		return nil, nil, e
	}
	enc.CopyTextureToBuffer(img, stage, []wgpu.BufferTextureCopy{{BufferLayout: wgpu.ImageDataLayout{BytesPerRow: pitch, RowsPerImage: sz.Height}, TextureBase: wgpu.ImageCopyTexture{Texture: img}, Size: wgpu.Extent3D{Width: sz.Width, Height: sz.Height, DepthOrArrayLayers: 1}}})
	cb, e := enc.Finish()
	if e != nil {
		return nil, nil, e
	}
	defer cb.Release()
	if _, e = s.dev.Queue().Submit(cb); e != nil {
		return nil, nil, e
	}
	if e = stage.Map(s.ctx, wgpu.MapModeRead, 0, n); e != nil {
		return nil, nil, e
	}
	defer stage.Unmap()
	r, e := stage.MappedRange(0, n)
	if e != nil {
		return nil, nil, e
	}
	out := make([]byte, uint64(row)*uint64(sz.Height))
	src := r.Bytes()
	for y := uint32(0); y < sz.Height; y++ {
		copy(out[y*row:(y+1)*row], src[y*pitch:y*pitch+row])
	}
	return reply, out, nil
}
