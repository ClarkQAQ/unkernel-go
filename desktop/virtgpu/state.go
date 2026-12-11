package virtgpu

import (
	"encoding/json"
	"errors"
	"strconv"
)

type transportState struct {
	Status   uint32   `json:"status"`
	Features string   `json:"features"`
	ISR      uint32   `json:"isr"`
	Queues   []*queue `json:"queues"`
}
type gpuState struct {
	Transport []transportState `json:"transport"`
}

func (v *Device) SaveState(dst map[string]json.RawMessage) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.probed {
		dst["gpu"] = json.RawMessage("null")
		return nil
	}
	for _, submitted := range v.contexts {
		if submitted {
			return errors.New("virtio-gpu context holds submitted objects")
		}
	}
	if len(v.resources) != 0 {
		return errors.New("virtio-gpu resources held by the guest")
	}
	s := transportState{Status: v.status, Features: strconv.FormatUint(v.accepted, 10), ISR: v.isr, Queues: v.queues[:]}
	var err error
	dst["gpu"], err = json.Marshal(gpuState{[]transportState{s}})
	return err
}
func (v *Device) RestoreState(src map[string]json.RawMessage) error {
	raw := src["gpu"]
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s gpuState
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if len(s.Transport) != 1 {
		return errors.New("expected one virtio-gpu transport")
	}
	t := s.Transport[0]
	f, err := strconv.ParseUint(t.Features, 10, 64)
	if err != nil || f&^v.offered() != 0 || t.Status > 255 || t.ISR > 3 || len(t.Queues) > 2 {
		return errors.New("invalid virtio-gpu snapshot")
	}
	for i, q := range t.Queues {
		if q != nil && (q.Num == 0 || q.Num > queueSizes[i] || q.Num&(q.Num-1) != 0 || q.Desc&15 != 0 || q.Avail&1 != 0 || q.Used&3 != 0) {
			return errors.New("invalid virtio-gpu queue")
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reset()
	v.status, v.isr, v.accepted, v.probed = t.Status, t.ISR, f, true
	copy(v.queues[:], t.Queues)
	if v.status&4 != 0 {
		v.events |= 1
		v.raise(2)
	}
	return nil
}
