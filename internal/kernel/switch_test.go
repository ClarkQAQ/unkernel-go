package kernel

import (
	"context"
	"testing"
)

// Two tasks hand the same vCPU back and forth until the second stack is dropped.
func switchPair(t testing.TB) (func(), func()) {
	t.Helper()
	ready := make(chan uint64, 1)
	cpu := &cpuState{parked: map[uint64]chan uint64{2: ready}}
	k := &VM{ctx: t.Context(), cores: []*cpuState{cpu}}
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		for id := <-ready; ; id = k.switchTo(cpu, []uint64{2, 1, 0, 0}) {
			if id != 1 {
				panic("wrong predecessor")
			}
		}
	}()
	return func() {
			if k.switchTo(cpu, []uint64{1, 2, 0, 0}) != 2 {
				t.Fatal("wrong predecessor")
			}
		}, func() {
			k.host(context.Background(), "wasm_stack_drop", []uint64{2})
			if v := <-done; v != stackDiscarded {
				t.Fatalf("unexpected stack exit %v", v)
			}
			if len(cpu.parked) != 0 {
				t.Fatal("task still parked")
			}
		}
}

func TestSwitchTo(t *testing.T) {
	step, stop := switchPair(t)
	defer stop()
	for range 1000 {
		step()
	}
}

func BenchmarkSwitchTo(b *testing.B) {
	step, stop := switchPair(b)
	defer stop()
	b.ReportAllocs()
	for b.Loop() {
		step()
	}
}
