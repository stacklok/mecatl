package toolexec

import (
	"slices"
	"testing"
)

func TestPartitionWavesMixedAndBridge(t *testing.T) {
	t.Run("mixed read and serial waves", func(t *testing.T) {
		concurrencies := []Concurrency{
			ConcurrencyParallelRead, // 1
			ConcurrencyParallelRead, // 2
			ConcurrencySerial,       // 3
			ConcurrencyParallelRead, // 4
			ConcurrencyParallelRead, // 5
			ConcurrencySerial,       // 6
			ConcurrencyParallelRead, // 7
		}
		ordinals := []uint64{1, 2, 3, 4, 5, 6, 7}
		waves := partitionWaves(concurrencies, ordinals)
		want := []waveSpec{
			{start: 0, end: 2, prerequisites: nil},
			{start: 2, end: 3, prerequisites: []uint64{1, 2}},
			{start: 3, end: 5, prerequisites: []uint64{3}},
			{start: 5, end: 6, prerequisites: []uint64{4, 5}},
			{start: 6, end: 7, prerequisites: []uint64{6}},
		}
		if len(waves) != len(want) {
			t.Fatalf("len(waves) = %d, want %d (%+v)", len(waves), len(want), waves)
		}
		for i := range want {
			if waves[i].start != want[i].start || waves[i].end != want[i].end || !slices.Equal(waves[i].prerequisites, want[i].prerequisites) {
				t.Errorf("wave[%d] = %+v, want %+v", i, waves[i], want[i])
			}
		}
	})

	t.Run("read run exceeding maxPrerequisites uses 1-call bridge wave", func(t *testing.T) {
		const total = maxPrerequisites*2 + 17 // 8209 consecutive reads
		concurrencies := make([]Concurrency, total)
		ordinals := make([]uint64, total)
		for i := range total {
			concurrencies[i] = ConcurrencyParallelRead
			ordinals[i] = uint64(i + 1)
		}
		waves := partitionWaves(concurrencies, ordinals)
		// Expected waves:
		// 0: [0, 4096)        prereqs: nil
		// 1: [4096, 4097)     prereqs: [1..4096] (bridge)
		// 2: [4097, 8193)     prereqs: [4097]
		// 3: [8193, 8194)     prereqs: [4098..8193] (bridge)
		// 4: [8194, 8209)     prereqs: [8194]
		if len(waves) != 5 {
			t.Fatalf("len(waves) = %d, want 5", len(waves))
		}
		bounds := [][2]int{
			{0, maxPrerequisites},
			{maxPrerequisites, maxPrerequisites + 1},
			{maxPrerequisites + 1, 2*maxPrerequisites + 1},
			{2*maxPrerequisites + 1, 2*maxPrerequisites + 2},
			{2*maxPrerequisites + 2, total},
		}
		for i, w := range waves {
			if w.start != bounds[i][0] || w.end != bounds[i][1] {
				t.Fatalf("wave[%d] bounds = [%d,%d), want [%d,%d)", i, w.start, w.end, bounds[i][0], bounds[i][1])
			}
			if len(w.prerequisites) > maxPrerequisites {
				t.Fatalf("wave[%d] len(prerequisites) = %d > maxPrerequisites (%d)", i, len(w.prerequisites), maxPrerequisites)
			}
			if w.end-w.start > maxPrerequisites {
				t.Fatalf("wave[%d] size = %d > maxPrerequisites (%d)", i, w.end-w.start, maxPrerequisites)
			}
		}
		if len(waves[0].prerequisites) != 0 {
			t.Errorf("wave[0].prerequisites len = %d, want 0", len(waves[0].prerequisites))
		}
		if len(waves[1].prerequisites) != maxPrerequisites || waves[1].prerequisites[0] != 1 || waves[1].prerequisites[maxPrerequisites-1] != maxPrerequisites {
			t.Errorf("wave[1] bridge prerequisites malformed: len=%d", len(waves[1].prerequisites))
		}
		if !slices.Equal(waves[2].prerequisites, []uint64{maxPrerequisites + 1}) {
			t.Errorf("wave[2].prerequisites = %v, want [%d]", waves[2].prerequisites, maxPrerequisites+1)
		}
		if len(waves[3].prerequisites) != maxPrerequisites || waves[3].prerequisites[0] != maxPrerequisites+2 || waves[3].prerequisites[maxPrerequisites-1] != 2*maxPrerequisites+1 {
			t.Errorf("wave[3] bridge prerequisites malformed: len=%d", len(waves[3].prerequisites))
		}
		if !slices.Equal(waves[4].prerequisites, []uint64{2*maxPrerequisites + 2}) {
			t.Errorf("wave[4].prerequisites = %v, want [%d]", waves[4].prerequisites, 2*maxPrerequisites+2)
		}
	})

	t.Run("exact maxPrerequisites reads followed by serial barrier", func(t *testing.T) {
		const total = maxPrerequisites + 2
		concurrencies := make([]Concurrency, total)
		ordinals := make([]uint64, total)
		for i := range total {
			concurrencies[i] = ConcurrencyParallelRead
			ordinals[i] = uint64(i + 1)
		}
		concurrencies[maxPrerequisites] = ConcurrencySerial
		waves := partitionWaves(concurrencies, ordinals)
		if len(waves) != 3 {
			t.Fatalf("len(waves) = %d, want 3", len(waves))
		}
		if len(waves[1].prerequisites) != maxPrerequisites {
			t.Errorf("serial wave prerequisites len = %d, want %d", len(waves[1].prerequisites), maxPrerequisites)
		}
		if !slices.Equal(waves[2].prerequisites, []uint64{maxPrerequisites + 1}) {
			t.Errorf("post-serial wave prerequisites = %v, want [%d]", waves[2].prerequisites, maxPrerequisites+1)
		}
	})
}
