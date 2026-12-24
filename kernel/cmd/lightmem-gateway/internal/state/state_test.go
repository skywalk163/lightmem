package state

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := s.EnsureInitial("127.0.0.1:18501", "127.0.0.1:18502"); err != nil {
		t.Fatalf("EnsureInitial: %v", err)
	}
	return s
}

func TestEnsureInitialIsExplicitUntakeover(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.TakenOver || st.ActiveSlot != "" || st.Phase != PhaseUntakeover || st.Generation != 0 {
		t.Fatalf("unexpected initial state: %+v", st)
	}
	if st.Slots[SlotBlue].Upstream != "127.0.0.1:18501" || st.Slots[SlotGreen].Upstream != "127.0.0.1:18502" {
		t.Fatalf("slot upstreams not recorded: %+v", st.Slots)
	}
	// EnsureInitial must not overwrite existing state.
	st2, err := s.Update(nil, "op-a", func(st *State) error { st.Phase = PhasePrechecked; return nil })
	if err != nil {
		t.Fatal(err)
	}
	st3, err := s.EnsureInitial("127.0.0.1:1", "127.0.0.1:2")
	if err != nil {
		t.Fatal(err)
	}
	if st3.Generation != st2.Generation || st3.Slots[SlotBlue].Upstream != "127.0.0.1:18501" {
		t.Fatalf("EnsureInitial overwrote state: %+v", st3)
	}
}

func TestMutateGenerationAndDuplicateOperation(t *testing.T) {
	s := newTestStore(t)
	gen0 := uint64(0)
	st, err := s.Mutate(&gen0, "op-1", func(st *State) error { st.Phase = PhasePrechecked; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if st.Generation != 1 || st.LastOperationID != "op-1" {
		t.Fatalf("unexpected mutated state: %+v", st)
	}
	// Stale generation rejected without changing disk.
	if _, err := s.Mutate(&gen0, "op-2", func(st *State) error { st.Phase = PhaseFailed; return nil }); !errors.Is(err, ErrGenerationMismatch) {
		t.Fatalf("want ErrGenerationMismatch, got %v", err)
	}
	cur, _ := s.Load()
	if cur.Generation != 1 || cur.Phase != PhasePrechecked {
		t.Fatalf("state changed on rejected mutation: %+v", cur)
	}
	// Duplicate operation id rejected.
	gen1 := uint64(1)
	if _, err := s.Mutate(&gen1, "op-1", func(st *State) error { return nil }); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("want ErrDuplicateOperation, got %v", err)
	}
	// Failing callback does not persist or bump generation.
	if _, err := s.Mutate(&gen1, "op-3", func(st *State) error { return errors.New("boom") }); err == nil {
		t.Fatal("expected callback error")
	}
	cur, _ = s.Load()
	if cur.Generation != 1 {
		t.Fatalf("generation changed on failed callback: %d", cur.Generation)
	}
}

func TestConcurrentMutateOnlyOneWins(t *testing.T) {
	s := newTestStore(t)
	gen := uint64(0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := 0
	busy := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Mutate(&gen, "", func(st *State) error { st.Phase = PhasePrechecked; return nil })
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				success++
			case errors.Is(err, ErrGenerationMismatch), errors.Is(err, ErrBusy):
				busy++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if success != 1 {
		t.Fatalf("expected exactly 1 winner, got success=%d rejected=%d", success, busy)
	}
	cur, _ := s.Load()
	if cur.Generation != 1 {
		t.Fatalf("generation = %d, want 1", cur.Generation)
	}
}

func TestStateRejectsInvalidAndUnknownFields(t *testing.T) {
	s := newTestStore(t)
	bad := *NewInitial("127.0.0.1:1", "127.0.0.1:2", time.Now())
	bad.TakenOver = true // active_slot empty -> invalid
	if err := bad.Validate(); err == nil {
		t.Fatal("taken_over without active slot must be invalid")
	}
	if err := os.WriteFile(s.StatePath(), []byte(`{"version":1,"taken_over":false,"phase":"x","slots":{},"extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil {
		t.Fatal("unknown field must be rejected")
	}
}

func TestStateFilePermissionsAndPermissionsOfDir(t *testing.T) {
	s := newTestStore(t)
	info, err := os.Stat(s.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %04o, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(s.StatePath()))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("state dir mode = %04o, want no group/other", dirInfo.Mode().Perm())
	}
}

func TestCloneIsDeep(t *testing.T) {
	st := NewInitial("127.0.0.1:1", "127.0.0.1:2", time.Now())
	cp := st.Clone()
	cp.Slots[SlotBlue].Upstream = "changed"
	cp.Rollback = &RollbackPoint{ActiveSlot: SlotBlue}
	if st.Slots[SlotBlue].Upstream == "changed" || st.Rollback != nil {
		t.Fatal("Clone is not deep")
	}
}
