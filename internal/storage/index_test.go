package storage

import (
	"slices"
	"sync"
	"testing"

	"github.com/oxisto/lightsql/internal/types"
)

// lookup asks the single-column index for a key, failing the test if the heap
// claims to have no such index.
func lookup(t *testing.T, h *Heap, snap *Snapshot, self TxID, key types.Value) []int64 {
	t.Helper()
	got, ok := h.Lookup(snap, self, []int{0}, []types.Value{key})
	if !ok {
		t.Fatal("Lookup reported no index over column 0")
	}
	return vals(got)
}

// TestLookupFollowsVisibility is the property the index must not weaken: what
// a transaction finds through it is exactly what it would have found by
// scanning. Each case is one way an index that tracked rows rather than
// versions would get the answer wrong.
func TestLookupFollowsVisibility(t *testing.T) {
	tests := []struct {
		name string
		// run prepares the heap and returns the reader to look through.
		run  func(m *TxManager, h *Heap) (snap *Snapshot, self TxID)
		want []int64
	}{
		{
			name: "a committed row is found",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				h.Insert(w, row(7))
				m.Commit(w)
				return m.Take(), m.Begin()
			},
			want: []int64{7},
		},
		{
			name: "an uncommitted insert is invisible to another transaction",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				h.Insert(m.Begin(), row(7))
				return m.Take(), m.Begin()
			},
		},
		{
			name: "a transaction finds its own uncommitted insert",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				h.Insert(w, row(7))
				return m.Take(), w
			},
			want: []int64{7},
		},
		{
			name: "an aborted insert never shows",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				h.Insert(w, row(7))
				m.Abort(w)
				return m.Take(), m.Begin()
			},
		},
		{
			name: "a deleted row stays visible to an older snapshot",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				v := h.Insert(w, row(7))
				m.Commit(w)

				reader := m.Begin()
				old := m.Take()

				d := m.Begin()
				if err := h.Delete(d, v); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				m.Commit(d)
				return old, reader
			},
			want: []int64{7},
		},
		{
			name: "a deleted row is gone for a newer snapshot",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				v := h.Insert(w, row(7))
				m.Commit(w)

				d := m.Begin()
				if err := h.Delete(d, v); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				m.Commit(d)
				return m.Take(), m.Begin()
			},
		},
		{
			name: "a row loaded from the log is found",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				h.Load(w, 42, row(7))
				m.Commit(w)
				return m.Take(), m.Begin()
			},
			want: []int64{7},
		},
		{
			name: "vacuum removes a dead version from the index and keeps the live one",
			run: func(m *TxManager, h *Heap) (*Snapshot, TxID) {
				w := m.Begin()
				dead := h.Insert(w, row(7))
				m.Commit(w)

				// An update: the old version is deleted and a new one written
				// under the same key.
				u := m.Begin()
				if err := h.Delete(u, dead); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				h.Insert(u, row(7))
				m.Commit(u)

				if n := h.Vacuum(m.Horizon()); n != 1 {
					t.Fatalf("Vacuum removed %d versions, want 1", n)
				}
				for _, bucket := range h.indexes[0].buckets {
					for _, v := range bucket {
						if v == dead {
							t.Error("the vacuumed version is still in the index")
						}
					}
				}
				return m.Take(), m.Begin()
			},
			want: []int64{7},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewTxManager()
			h := NewHeap(m)
			h.EnsureIndex([]int{0}, []types.Value{types.Null()})

			// Rows under another key, so a lookup that returned everything
			// would not pass by accident.
			w := m.Begin()
			h.Insert(w, row(1))
			h.Insert(w, row(2))
			m.Commit(w)

			snap, self := tt.run(m, h)
			if got := lookup(t, h, snap, self, types.Int(7)); !equal(got, tt.want) {
				t.Errorf("Lookup(7) = %v, want %v", got, tt.want)
			}

			// The index must agree with a scan, whatever the case set up.
			var scanned []int64
			for _, v := range h.Scan(snap, self) {
				if v.Vals[0].AsInt() == 7 {
					scanned = append(scanned, 7)
				}
			}
			if !equal(scanned, tt.want) {
				t.Errorf("Scan found %v for the same key, want %v", scanned, tt.want)
			}
		})
	}
}

// TestLookupKeys covers what counts as the same key. Equality here has to be
// SQL's: it crosses the numeric kinds, and NULL equals nothing.
func TestLookupKeys(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)

	w := m.Begin()
	h.Insert(w, []types.Value{types.Int(1), types.Text("one")})
	h.Insert(w, []types.Value{types.Float(2.5), types.Text("two and a half")})
	h.Insert(w, []types.Value{types.Null(), types.Text("null")})
	h.Insert(w, []types.Value{types.Int(1), types.Text("one again")})
	m.Commit(w)

	// Built after the rows were written, so this also covers adding an index
	// to a table that already has data.
	h.EnsureIndex([]int{0}, []types.Value{types.Null()})
	snap, self := m.Take(), m.Begin()

	tests := []struct {
		name string
		key  types.Value
		want []string
	}{
		{name: "an integer finds every row with that key", key: types.Int(1), want: []string{"one", "one again"}},
		{name: "a float finds a stored integer of the same value", key: types.Float(1), want: []string{"one", "one again"}},
		{name: "an integer does not find a different float", key: types.Int(2)},
		{name: "a float finds a stored float", key: types.Float(2.5), want: []string{"two and a half"}},
		{name: "NULL finds nothing, not even a stored NULL", key: types.Null()},
		{name: "a value of another kind finds nothing", key: types.Text("1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found, ok := h.Lookup(snap, self, []int{0}, []types.Value{tt.key})
			if !ok {
				t.Fatal("Lookup reported no index")
			}
			var got []string
			for _, v := range found {
				got = append(got, v.Vals[1].AsString())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestLookupCompositeAndMissing covers the two ways a key is more than one
// stored value: an index over several columns, and a row written before one of
// those columns existed.
func TestLookupCompositeAndMissing(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)

	w := m.Begin()
	// A short row: the second column was added later and reads as 9.
	h.Insert(w, []types.Value{types.Int(1)})
	h.Insert(w, []types.Value{types.Int(1), types.Int(2)})
	h.Insert(w, []types.Value{types.Int(2), types.Int(9)})
	m.Commit(w)

	cols := []int{0, 1}
	h.EnsureIndex(cols, []types.Value{types.Null(), types.Int(9)})
	snap, self := m.Take(), m.Begin()

	count := func(a, b int64) int {
		t.Helper()
		found, ok := h.Lookup(snap, self, cols, []types.Value{types.Int(a), types.Int(b)})
		if !ok {
			t.Fatal("Lookup reported no index")
		}
		return len(found)
	}
	if got := count(1, 9); got != 1 {
		t.Errorf("the short row should be found under its missing value, got %d rows", got)
	}
	if got := count(1, 2); got != 1 {
		t.Errorf("Lookup(1, 2) found %d rows, want 1", got)
	}
	if got := count(2, 2); got != 0 {
		t.Errorf("a key matching one column only found %d rows, want 0", got)
	}

	// Recovery restores a missing value after the index exists, and the short
	// row has to move with it.
	h.EnsureIndex(cols, []types.Value{types.Null(), types.Int(5)})
	if got := count(1, 9); got != 0 {
		t.Errorf("the short row is still filed under the old missing value")
	}
	if got := count(1, 5); got != 1 {
		t.Errorf("the short row should be found under the new missing value, got %d rows", got)
	}

	// The column order is part of which index it is.
	if _, ok := h.Lookup(snap, self, []int{1, 0}, []types.Value{types.Int(2), types.Int(1)}); ok {
		t.Error("an index over (0, 1) answered for (1, 0)")
	}

	h.DropIndex(cols)
	if _, ok := h.Lookup(snap, self, cols, []types.Value{types.Int(1), types.Int(2)}); ok {
		t.Error("Lookup still answers after the index was dropped")
	}
}

// TestLookupDuringWrites runs lookups while other goroutines insert, which is
// the ordinary state of an engine behind a connection pool. It asserts little
// on its own; under the race detector it is what shows the index and the
// versions are guarded as one.
func TestLookupDuringWrites(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)
	h.EnsureIndex([]int{0}, []types.Value{types.Null()})

	const writers, perWriter = 4, 200
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				tx := m.Begin()
				h.Insert(tx, row(int64(w*perWriter+i)))
				m.Commit(tx)
			}
		})
		wg.Go(func() {
			for i := range perWriter {
				tx := m.Begin()
				// Found or not is a matter of timing; more than one never is.
				if got := lookup(t, h, m.Take(), tx, types.Int(int64(w*perWriter+i))); len(got) > 1 {
					t.Errorf("a key written once was found %d times", len(got))
				}
				m.Abort(tx)
			}
		})
	}
	wg.Wait()

	snap, self := m.Take(), m.Begin()
	for k := range int64(writers * perWriter) {
		if got := lookup(t, h, snap, self, types.Int(k)); !equal(got, []int64{k}) {
			t.Fatalf("Lookup(%d) = %v once every writer has finished", k, got)
		}
	}
}
