package instruction_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/tools/instruction"
)

func TestRecordSeenConcurrentWritersPreserveAllSections(t *testing.T) {
	stateDir := t.TempDir()
	const writers = 16
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			id := instruction.SectionID(fmt.Sprintf("sec-%02d", i))
			if err := instruction.RecordSeen(stateDir, "win-concurrent", []instruction.SectionID{id}); err != nil {
				t.Errorf("RecordSeen(%s): %v", id, err)
			}
		})
	}
	wg.Wait()
	got := instruction.LoadSeen(stateDir, "win-concurrent")
	if len(got) != writers {
		t.Fatalf("LoadSeen len = %d (%v), want %d", len(got), got, writers)
	}
}
