// Package state defines the durable gateway switching state and a single-writer
// store protected by a same-host advisory lock.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// Version is the on-disk state schema version.
	Version = 1

	// Phase values.
	PhaseUntakeover = "untakeover"
	PhasePrechecked = "prechecked"
	PhaseDryRunOK   = "dry_run_ok"
	PhaseTakenOver  = "taken_over"
	PhaseSwitching  = "switching"
	PhaseDraining   = "draining"
	PhaseSwitched   = "switched"
	PhaseRolledBack = "rolled_back"
	PhaseFailed     = "failed"

	StateFileName = "state.json"
	LockFileName  = "control.lock"

	maxRecentOperations = 32
)

// Slot identifies a blue/green kernel slot.
type Slot string

const (
	SlotBlue  Slot = "blue"
	SlotGreen Slot = "green"
)

// Valid reports whether s is a known slot name.
func (s Slot) Valid() bool { return s == SlotBlue || s == SlotGreen }

// Other returns the opposite slot.
func (s Slot) Other() Slot {
	if s == SlotBlue {
		return SlotGreen
	}
	return SlotBlue
}

// Sentinel errors returned by the store.
var (
	ErrBusy               = errors.New("gateway state lock is busy")
	ErrGenerationMismatch = errors.New("generation mismatch")
	ErrDuplicateOperation = errors.New("duplicate operation id")
	ErrInvalidState       = errors.New("invalid gateway state")
)

// OperationError carries a machine-readable code for control responses.
type OperationError struct {
	Code string
	Err  error
}

func (e *OperationError) Error() string { return e.Err.Error() }
func (e *OperationError) Unwrap() error { return e.Err }

// Health is the last observed candidate/active health evidence. It is evidence
// only; it never substitutes for a fresh precheck before a switch.
type Health struct {
	CheckedAt       time.Time `json:"checked_at,omitempty"`
	OK              bool      `json:"ok"`
	HealthzStatus   string    `json:"healthz_status,omitempty"`
	Livez           bool      `json:"livez"`
	Readyz          bool      `json:"readyz"`
	Version         string    `json:"version,omitempty"`
	WriteMode       string    `json:"write_mode,omitempty"`
	BackgroundTasks string    `json:"background_tasks,omitempty"`
	WriterRole      string    `json:"writer_role,omitempty"`
	WriterLeaseHeld bool      `json:"writer_lease_held,omitempty"`
	DataIdentity    string    `json:"data_identity,omitempty"`
	Error           string    `json:"error,omitempty"`
}

// SlotRecord is the durable state of one blue/green slot.
type SlotRecord struct {
	Name     Slot   `json:"name"`
	Upstream string `json:"upstream"`
	Role     string `json:"role,omitempty"` // active | candidate | standby
	Health   Health `json:"health"`
	Draining bool   `json:"draining,omitempty"`
}

// RollbackPoint records the last known good active slot and generation to
// which an explicit rollback can return.
type RollbackPoint struct {
	Generation  uint64    `json:"generation"`
	ActiveSlot  Slot      `json:"active_slot"`
	OperationID string    `json:"operation_id,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// DrainState records bounded drain progress for the retiring slot.
type DrainState struct {
	Slot            Slot      `json:"slot"`
	StartedAt       time.Time `json:"started_at"`
	Deadline        time.Time `json:"deadline"`
	Inflight        int64     `json:"inflight"`
	InflightAtStart int64     `json:"inflight_at_start,omitempty"`
	DurationMS      int64     `json:"duration_ms,omitempty"`
	Completed       bool      `json:"completed"`
	Error           string    `json:"error,omitempty"`
}

// SwitchCheck is one auditable switch validation item stored in state.
type SwitchCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// SwitchEvidence records a switch / takeover / rollback attempt.
type SwitchEvidence struct {
	Kind            string        `json:"kind,omitempty"` // switch | takeover | rollback
	OperationID     string        `json:"operation_id,omitempty"`
	FromSlot        Slot          `json:"from_slot,omitempty"`
	ToSlot          Slot          `json:"to_slot,omitempty"`
	ExpectedVersion string        `json:"expected_version,omitempty"`
	Version         string        `json:"version,omitempty"`
	DataIdentity    string        `json:"data_identity,omitempty"`
	StartedAt       time.Time     `json:"started_at,omitempty"`
	FinishedAt      time.Time     `json:"finished_at,omitempty"`
	DurationMS      int64         `json:"duration_ms,omitempty"`
	WriteDrainMS    int64         `json:"write_drain_ms,omitempty"`
	WriteHeldPeak   int           `json:"write_held_peak,omitempty"`
	DrainMS         int64         `json:"drain_ms,omitempty"`
	DrainInflight   int64         `json:"drain_inflight,omitempty"`
	OldStopped      bool          `json:"old_stopped,omitempty"`
	RolledBack      bool          `json:"rolled_back,omitempty"`
	Checks          []SwitchCheck `json:"checks,omitempty"`
	PostChecks      []SwitchCheck `json:"post_checks,omitempty"`
	Warnings        []string      `json:"warnings,omitempty"`
	Error           string        `json:"error,omitempty"`
}

// State is the complete durable switching state. It is versioned, validated on
// every load and only written atomically by Store.Mutate.
type State struct {
	Version          int                  `json:"version"`
	TakenOver        bool                 `json:"taken_over"`
	ActiveSlot       Slot                 `json:"active_slot,omitempty"`
	Generation       uint64               `json:"generation"`
	Phase            string               `json:"phase"`
	Slots            map[Slot]*SlotRecord `json:"slots"`
	Rollback         *RollbackPoint       `json:"rollback_point,omitempty"`
	Draining         *DrainState          `json:"draining,omitempty"`
	LastSwitch       *SwitchEvidence      `json:"last_switch,omitempty"`
	LastOperationID  string               `json:"last_operation_id,omitempty"`
	LastError        string               `json:"last_error,omitempty"`
	RecentOperations []string             `json:"recent_operations,omitempty"`
	UpdatedAt        time.Time            `json:"updated_at"`
}

// NewInitial returns a fresh explicit "not taken over" state. It does not
// route any traffic; the default direct-to-kernel deployment is unchanged.
func NewInitial(blueUpstream, greenUpstream string, now time.Time) *State {
	return &State{
		Version:    Version,
		TakenOver:  false,
		ActiveSlot: "",
		Generation: 0,
		Phase:      PhaseUntakeover,
		Slots: map[Slot]*SlotRecord{
			SlotBlue:  {Name: SlotBlue, Upstream: blueUpstream, Role: "standby"},
			SlotGreen: {Name: SlotGreen, Upstream: greenUpstream, Role: "standby"},
		},
		UpdatedAt: now.UTC(),
	}
}

// Clone returns a deep copy of the state.
func (s *State) Clone() *State {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Slots = make(map[Slot]*SlotRecord, len(s.Slots))
	for k, v := range s.Slots {
		if v == nil {
			continue
		}
		rec := *v
		cp.Slots[k] = &rec
	}
	if s.Rollback != nil {
		r := *s.Rollback
		cp.Rollback = &r
	}
	if s.Draining != nil {
		d := *s.Draining
		cp.Draining = &d
	}
	if s.LastSwitch != nil {
		e := *s.LastSwitch
		e.Checks = append([]SwitchCheck(nil), s.LastSwitch.Checks...)
		e.PostChecks = append([]SwitchCheck(nil), s.LastSwitch.PostChecks...)
		e.Warnings = append([]string(nil), s.LastSwitch.Warnings...)
		cp.LastSwitch = &e
	}
	if s.RecentOperations != nil {
		cp.RecentOperations = append([]string(nil), s.RecentOperations...)
	}
	return &cp
}

// Validate enforces state invariants before every persist/load.
func (s *State) Validate() error {
	if s == nil {
		return fmt.Errorf("%w: nil state", ErrInvalidState)
	}
	if s.Version != Version {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidState, s.Version)
	}
	if s.Slots == nil {
		return fmt.Errorf("%w: slots map missing", ErrInvalidState)
	}
	for _, name := range []Slot{SlotBlue, SlotGreen} {
		rec := s.Slots[name]
		if rec == nil {
			return fmt.Errorf("%w: slot %s missing", ErrInvalidState, name)
		}
		if rec.Name != name {
			return fmt.Errorf("%w: slot key %s has name %q", ErrInvalidState, name, rec.Name)
		}
		if rec.Upstream == "" {
			return fmt.Errorf("%w: slot %s upstream missing", ErrInvalidState, name)
		}
	}
	if s.TakenOver {
		if !s.ActiveSlot.Valid() {
			return fmt.Errorf("%w: taken_over requires active_slot blue|green", ErrInvalidState)
		}
	} else if s.ActiveSlot != "" {
		return fmt.Errorf("%w: active_slot must be empty while not taken over", ErrInvalidState)
	}
	if s.Phase == "" {
		return fmt.Errorf("%w: phase missing", ErrInvalidState)
	}
	if s.Rollback != nil && !s.Rollback.ActiveSlot.Valid() {
		return fmt.Errorf("%w: rollback point has invalid slot", ErrInvalidState)
	}
	if s.Draining != nil && !s.Draining.Slot.Valid() {
		return fmt.Errorf("%w: draining slot invalid", ErrInvalidState)
	}
	return nil
}

// Store is the single-writer durable state store. Mutations hold an exclusive
// same-host flock for the whole read-modify-write cycle and persist via
// fsync+rename so a crash never leaves a partially written state file.
type Store struct {
	dir       string
	statePath string
	lockPath  string
}

// NewStore creates (if needed) a 0700 state directory and returns its store.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("state dir is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	if info, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("stat state dir: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("state dir %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("restrict state dir permissions: %w", err)
	}
	return &Store{
		dir:       dir,
		statePath: filepath.Join(dir, StateFileName),
		lockPath:  filepath.Join(dir, LockFileName),
	}, nil
}

// Dir returns the store directory.
func (s *Store) Dir() string { return s.dir }

// StatePath returns the state.json path.
func (s *Store) StatePath() string { return s.statePath }

// EnsureInitial creates state.json with explicit untakeover defaults if it
// does not exist. If it exists, the current state is returned unchanged.
func (s *Store) EnsureInitial(blueUpstream, greenUpstream string) (*State, error) {
	lock, err := s.acquireLock()
	if err != nil {
		return nil, err
	}
	defer s.releaseLock(lock)
	if _, err := os.Stat(s.statePath); err == nil {
		return s.loadUnlocked()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat state: %w", err)
	}
	st := NewInitial(blueUpstream, greenUpstream, time.Now())
	if err := st.Validate(); err != nil {
		return nil, err
	}
	if err := s.saveUnlocked(st); err != nil {
		return nil, err
	}
	return st, nil
}

// Load reads the current state. Atomic rename makes unlocked reads safe.
func (s *Store) Load() (*State, error) {
	lock, err := s.acquireLock()
	if err != nil {
		return nil, err
	}
	defer s.releaseLock(lock)
	return s.loadUnlocked()
}

// Snapshot returns a copy of the current state without taking the write lock
// when possible (falls back to a locked read).
func (s *Store) Snapshot() (*State, error) {
	st, err := s.loadUnlocked()
	if err == nil {
		return st, nil
	}
	return s.Load()
}

// Mutate applies fn under the exclusive same-host lock and increments
// generation exactly once. expectedGen, when non-nil, must match the current
// state generation or ErrGenerationMismatch is returned. opID, when non-empty,
// must be unique (last maxRecentOperations are remembered).
func (s *Store) Mutate(expectedGen *uint64, opID string, fn func(*State) error) (*State, error) {
	lock, err := s.acquireLock()
	if err != nil {
		return nil, err
	}
	defer s.releaseLock(lock)

	st, err := s.loadUnlocked()
	if err != nil {
		return nil, err
	}
	if expectedGen != nil && *expectedGen != st.Generation {
		return nil, &OperationError{Code: "E_GENERATION_MISMATCH", Err: fmt.Errorf("%w: expected %d, current %d", ErrGenerationMismatch, *expectedGen, st.Generation)}
	}
	if opID != "" {
		for _, prev := range st.RecentOperations {
			if prev == opID {
				return nil, &OperationError{Code: "E_DUPLICATE_OPERATION", Err: fmt.Errorf("%w: %s", ErrDuplicateOperation, opID)}
			}
		}
	}
	next := st.Clone()
	if err := fn(next); err != nil {
		return nil, err
	}
	next.Generation = st.Generation + 1
	if opID != "" {
		next.LastOperationID = opID
		next.RecentOperations = append(next.RecentOperations, opID)
		if len(next.RecentOperations) > maxRecentOperations {
			next.RecentOperations = next.RecentOperations[len(next.RecentOperations)-maxRecentOperations:]
		}
	}
	next.UpdatedAt = time.Now().UTC()
	if err := next.Validate(); err != nil {
		return nil, err
	}
	if err := s.saveUnlocked(next); err != nil {
		return nil, err
	}
	return next.Clone(), nil
}

// SetSlotHealth records the latest precheck evidence for one slot.
func (s *Store) SetSlotHealth(slot Slot, h Health) (*State, error) {
	return s.Update(nil, "", func(st *State) error {
		rec, ok := st.Slots[slot]
		if !ok {
			return fmt.Errorf("unknown slot %q", slot)
		}
		rec.Health = h
		return nil
	})
}

// Update is Mutate with nil expectedGen/opID for internal callers.
func (s *Store) Update(expectedGen *uint64, opID string, fn func(*State) error) (*State, error) {
	return s.Mutate(expectedGen, opID, fn)
}

func (s *Store) acquireLock() (*os.File, error) {
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, &OperationError{Code: "E_BUSY", Err: ErrBusy}
		}
		return nil, fmt.Errorf("flock state lock: %w", err)
	}
	return f, nil
}

func (s *Store) releaseLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

func (s *Store) loadUnlocked() (*State, error) {
	b, err := os.ReadFile(s.statePath)
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var st State
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("%w: decode: %v", ErrInvalidState, err)
	}
	if err := st.Validate(); err != nil {
		return nil, err
	}
	return &st, nil
}

// saveUnlocked writes state.json via temp file + fsync + rename + dir fsync.
func (s *Store) saveUnlocked(st *State) error {
	if err := st.Validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(s.dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp state: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		cleanup()
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp state: %w", err)
	}
	if err := os.Rename(tmpName, s.statePath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename state: %w", err)
	}
	if d, err := os.Open(s.dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
