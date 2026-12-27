package storage

import (
	"sync"
	"testing"
)

// drain reads a cursor to the end.
func drain(c *Cursor) []int64 {
	var out []int64
	for v, ok := c.Next(); ok; v, ok = c.Next() {
		out = append(out, v.Vals[0].AsInt())
	}
	return out
}

// TestCursorAgreesWithScan requires a cursor to produce exactly what Scan
// returns, for a heap holding every kind of version a snapshot has to judge
// and enough of them to span several batches.
func TestCursorAgreesWithScan(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)

	committed := m.Begin()
	var live []*Version
	for i := range int64(5 * cursorBatch) {
		live = append(live, h.Insert(committed, row(i)))
	}
	m.Commit(committed)

	aborted := m.Begin()
	h.Insert(aborted, row(-1))
	m.Abort(aborted)

	// A long run of invisible versions, so that whole batches come up empty.
	running := m.Begin()
	for range 3 * cursorBatch {
		h.Insert(running, row(-2))
	}

	deleter := m.Begin()
	for i := 0; i < len(live); i += 3 {
		if err := h.Delete(deleter, live[i]); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	m.Commit(deleter)

	self := m.Begin()
	h.Insert(self, row(1000))
	if err := h.Delete(self, live[1]); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	for _, reader := range []TxID{self, m.Begin()} {
		snap := m.Take()
		got, want := drain(h.Cursor(snap, reader)), vals(h.Scan(snap, reader))
		if !equal(got, want) {
			t.Errorf("reader %d: the cursor produced %d rows and Scan %d", reader, len(got), len(want))
		}
	}
}

// TestCursorSeesTheHeapAsItWas covers what happens to a heap while a cursor
// is part-way through it. None of it may reach the cursor.
func TestCursorSeesTheHeapAsItWas(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)

	setup := m.Begin()
	var first []*Version
	for i := range int64(2 * cursorBatch) {
		first = append(first, h.Insert(setup, row(i)))
	}
	m.Commit(setup)

	reader := m.Begin()
	c := h.Cursor(m.Take(), reader)
	if v, ok := c.Next(); !ok || v.Vals[0].AsInt() != 0 {
		t.Fatalf("first row = %v, %v", v, ok)
	}

	// The reader inserts: a statement reading the table it writes to must not
	// be handed its own new rows, or INSERT ... SELECT would never finish.
	h.Insert(reader, row(500))

	// Another transaction deletes rows the cursor has not reached and commits.
	// The reader's snapshot predates that, so it still sees them.
	other := m.Begin()
	for _, v := range first[cursorBatch:] {
		if err := h.Delete(other, v); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	h.Insert(other, row(600))
	m.Commit(other)

	// A vacuum with the horizon past everything, which is harsher than a real
	// one could be while the reader is active. The versions it discards are
	// gone from the heap and must not move under the cursor.
	if n := h.Vacuum(m.Begin()); n == 0 {
		t.Fatal("Vacuum removed nothing, so it tested nothing")
	}

	got := drain(c)
	if len(got) != 2*cursorBatch-1 {
		t.Fatalf("the cursor produced %d more rows, want %d", len(got), 2*cursorBatch-1)
	}
	for i, n := range got {
		if n != int64(i+1) {
			t.Fatalf("row %d = %d, want %d", i, n, i+1)
		}
	}
}

// TestCursorDuringWrites reads through cursors while other goroutines insert,
// delete and vacuum. Under the race detector it is what shows a cursor may
// read its slice without the lock.
func TestCursorDuringWrites(t *testing.T) {
	m := NewTxManager()
	h := NewHeap(m)

	setup := m.Begin()
	for i := range int64(4 * cursorBatch) {
		h.Insert(setup, row(i))
	}
	m.Commit(setup)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				tx := m.Begin()
				v := h.Insert(tx, row(int64(1000+i)))
				m.Commit(tx)

				tx = m.Begin()
				_ = h.Delete(tx, v)
				m.Commit(tx)
				h.Vacuum(m.Horizon())
			}
		})
		wg.Go(func() {
			for range 100 {
				tx := m.Begin()
				// The original rows are never touched, so every reader finds
				// at least those whatever else is going on.
				if got := drain(h.Cursor(m.Take(), tx)); len(got) < 4*cursorBatch {
					t.Errorf("a cursor produced %d rows, want at least %d", len(got), 4*cursorBatch)
				}
				m.Commit(tx)
			}
		})
	}
	wg.Wait()
}
