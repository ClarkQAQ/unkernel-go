package vulkan

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

type layoutBinding struct{ Binding, DescriptorType, DescriptorCount uint32 }
type descriptorKey struct{ binding, index uint32 }
type setLayout struct {
	bindings []layoutBinding
	slots    []descriptorKey
	indices  map[descriptorKey]int
	dynamic  []descriptorKey
}

func makeLayout(bindings []layoutBinding) (*setLayout, error) {
	l := &setLayout{bindings: slices.Clone(bindings), indices: map[descriptorKey]int{}}
	slices.SortFunc(l.bindings, func(a, b layoutBinding) int { return cmp.Compare(a.Binding, b.Binding) })
	for i, b := range l.bindings {
		if i > 0 && l.bindings[i-1].Binding == b.Binding {
			return nil, fmt.Errorf("duplicate binding %d", b.Binding)
		}
		if b.DescriptorCount > 4096 {
			return nil, fmt.Errorf("descriptor count %d exceeds renderer limits", b.DescriptorCount)
		}
		for j := uint32(0); j < b.DescriptorCount; j++ {
			k := descriptorKey{b.Binding, j}
			l.indices[k] = len(l.slots)
			l.slots = append(l.slots, k)
			if b.DescriptorType == 8 || b.DescriptorType == 9 {
				l.dynamic = append(l.dynamic, k)
			}
		}
	}
	return l, nil
}

type descriptorSet struct {
	layout  *setLayout
	buffers []bufferInfo
}

func (d *descriptorSet) rangeAt(binding, element uint32, n int) ([]bufferInfo, error) {
	if d != nil {
		if i, ok := d.layout.indices[descriptorKey{binding, element}]; ok && n >= 0 && n <= len(d.buffers)-i {
			return d.buffers[i : i+n], nil
		}
	}
	return nil, fmt.Errorf("descriptor range outside set: binding %d[%d], count %d", binding, element, n)
}

type descriptorCopy struct{ SrcSet, SrcBinding, SrcArrayElement, DstSet, DstBinding, DstArrayElement, DescriptorCount uint32 }

func (s *session) writeSets(m request) error {
	for _, w := range m.DescriptorWrites {
		if len(w.BufferInfo) == 0 {
			return fmt.Errorf("unsupported descriptor type %d", w.DescriptorType)
		}
		dst, e := s.sets[w.DstSet].rangeAt(w.DstBinding, w.DstArrayElement, len(w.BufferInfo))
		if e != nil {
			return e
		}
		copy(dst, w.BufferInfo)
	}
	for _, c := range m.DescriptorCopies {
		src, e := s.sets[c.SrcSet].rangeAt(c.SrcBinding, c.SrcArrayElement, int(c.DescriptorCount))
		if e != nil {
			return e
		}
		dst, e := s.sets[c.DstSet].rangeAt(c.DstBinding, c.DstArrayElement, len(src))
		if e != nil {
			return e
		}
		copy(dst, src)
	}
	return nil
}
func (s *session) arrayOptions(layout []uint32) (string, error) {
	var text strings.Builder
	for i, id := range layout {
		l := s.slots[id]
		if l == nil {
			return "", fmt.Errorf("missing descriptor layout %d", id)
		}
		if len(l.bindings) == 0 {
			continue
		}
		base := 2 * (l.bindings[len(l.bindings)-1].Binding + 1)
		for _, b := range l.bindings {
			if b.DescriptorCount > 1 {
				fmt.Fprintf(&text, "array.%d.%d=%d,%d\n", i, b.Binding, base, b.DescriptorCount)
				base += 2 * b.DescriptorCount
			}
		}
	}
	return text.String(), nil
}

type boundSet struct {
	set     *descriptorSet
	offsets map[descriptorKey]uint32
}
