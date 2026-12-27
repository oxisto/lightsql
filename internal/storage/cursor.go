package storage

// cursorBatch is how many versions a cursor judges each time it takes the
// heap's lock. One at a time would take the lock per row; all at once would be
// Scan, with the allocation a cursor exists to avoid.
const cursorBatch = 64

// Cursor reads the versions of a heap that are visible to a transaction, one
// at a time.
//
// It is Scan without the slice. Scan judges every version and returns them
// all, which is the right shape for a statement that goes on to modify what it
// found and the wrong one for a query: a LIMIT that wants ten rows, or a
// filter that keeps one in a thousand, pays for a list of everything visible
// before it sees the first row.
//
// A cursor sees the heap as it stood when the cursor was made. Versions linked
// in afterwards are not visited, whoever wrote them, so a statement reading a
// table it is also inserting into cannot chase its own rows.
type Cursor struct {
	h    *Heap
	snap *Snapshot
	self TxID
	// versions is the heap's slice as it was when the cursor was made. The
	// heap only ever appends past its end or, in Vacuum, replaces the slice
	// with a new one, so these elements are never written again and reading
	// them needs no lock. The versions they point to are another matter: a
	// deletion stamps XMax at any time, which is why visibility is judged
	// under the lock.
	versions []*Version
	next     int

	// buf holds the visible versions of the batch being handed out.
	buf []*Version
	i   int
}

// Cursor returns a cursor over the versions visible to a transaction under a
// snapshot.
func (h *Heap) Cursor(snap *Snapshot, self TxID) *Cursor {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return &Cursor{
		h: h, snap: snap, self: self,
		// The capacity is clipped so that nothing done with this slice could
		// ever reach the elements the heap appends later.
		versions: h.versions[:len(h.versions):len(h.versions)],
		buf:      make([]*Version, 0, cursorBatch),
	}
}

// Next returns the next visible version, or ok false when there are no more.
func (c *Cursor) Next() (v *Version, ok bool) {
	for c.i >= len(c.buf) {
		if c.next >= len(c.versions) {
			return nil, false
		}
		c.fill()
	}
	v = c.buf[c.i]
	c.i++
	return v, true
}

// fill judges the next batch of versions and keeps the visible ones. It can
// keep none, in which case Next calls it again.
func (c *Cursor) fill() {
	end := min(c.next+cursorBatch, len(c.versions))
	c.buf, c.i = c.buf[:0], 0

	c.h.mu.RLock()
	defer c.h.mu.RUnlock()
	for _, v := range c.versions[c.next:end] {
		if v.Visible(c.snap, c.self) {
			c.buf = append(c.buf, v)
		}
	}
	c.next = end
}
