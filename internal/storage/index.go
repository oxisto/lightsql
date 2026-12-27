package storage

import (
	"hash/maphash"
	"slices"

	"github.com/oxisto/lightsql/internal/types"
)

// index is a hash index over some columns of a heap: it finds the versions
// whose key columns hold given values without walking every version.
//
// It maps a key to versions, not to rows, and it knows nothing about
// visibility. A version written by a transaction that is still running, or by
// one that rolled back, is in here like any other, and so is one that has been
// deleted: a reader on an older snapshot still has to find it. Lookup judges
// each candidate against the snapshot exactly as Scan does, so the index only
// ever narrows which versions are looked at and never decides what is seen.
// That is what lets rollback stay one flag here too -- there is no index entry
// to take back out.
//
// It is a hash rather than a tree because equality is what the lookups that
// matter ask for: a primary key, a foreign key, a join key. A range scan needs
// an ordered structure, which this is not.
type index struct {
	// cols are the ordinals of the key columns, in the order a key is given.
	cols []int
	// missing holds, per key column, the value a version reads for it when it
	// was written before the column existed; see catalog.Column.Missing. The
	// heap stores such a row short, so the index has to know what its absent
	// columns mean or it would file the row under the wrong key.
	missing []types.Value
	// seed is per index rather than per process, so the hash is not shared
	// package-level state.
	seed maphash.Seed
	// buckets maps a key's hash to the versions carrying that hash. Two keys
	// can share a hash, so a bucket is a list of candidates and each is
	// compared before it is believed.
	buckets map[uint64][]*Version
}

func newIndex(cols []int, missing []types.Value) *index {
	return &index{
		cols:    slices.Clone(cols),
		missing: slices.Clone(missing),
		seed:    maphash.MakeSeed(),
		buckets: make(map[uint64][]*Version),
	}
}

// at returns the value a version holds for the i-th key column.
func (ix *index) at(v *Version, i int) types.Value {
	if ord := ix.cols[i]; ord < len(v.Vals) {
		return v.Vals[ord]
	}
	return ix.missing[i]
}

// hash returns the bucket a version belongs in, or ok false when one of its
// key columns is NULL.
//
// A NULL key is left out of the index altogether. No equality lookup can ever
// match it -- `a = NULL` is unknown, not true -- so filing it would only add
// entries nothing can find.
func (ix *index) hash(v *Version) (sum uint64, ok bool) {
	var h maphash.Hash
	h.SetSeed(ix.seed)
	for i := range ix.cols {
		val := ix.at(v, i)
		if val.IsNull() {
			return 0, false
		}
		val.Hash(&h)
	}
	return h.Sum64(), true
}

func (ix *index) add(v *Version) {
	if sum, ok := ix.hash(v); ok {
		ix.buckets[sum] = append(ix.buckets[sum], v)
	}
}

// rebuild refiles every version from scratch. Vacuum uses it: picking the dead
// versions out of their buckets one by one would cost a search per version,
// and Vacuum has already paid for a pass over the whole heap.
func (ix *index) rebuild(versions []*Version) {
	clear(ix.buckets)
	for _, v := range versions {
		ix.add(v)
	}
}

// matches reports whether a version's key columns equal key.
//
// The comparison is Compare, not a comparison of hashes or of raw payloads: it
// promotes across the numeric kinds, so a lookup of the integer 1 finds a
// stored 1.0. Value.Hash is built to agree with it, which is the invariant
// that makes looking in one bucket enough.
func (ix *index) matches(v *Version, key []types.Value) bool {
	for i := range ix.cols {
		if types.Compare(ix.at(v, i), key[i]) != 0 {
			return false
		}
	}
	return true
}

// find returns the index over exactly these columns, in this order.
func (h *Heap) find(cols []int) *index {
	for _, ix := range h.indexes {
		if slices.Equal(ix.cols, cols) {
			return ix
		}
	}
	return nil
}

// EnsureIndex builds a hash index over the given columns, unless there is one
// already.
//
// missing gives, per column, the value a row stored before that column existed
// reads for it. The index is filled from the versions already in the heap, so
// it can be added to a table that has rows, and from then on every write keeps
// it current.
func (h *Heap) EnsureIndex(cols []int, missing []types.Value) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if ix := h.find(cols); ix != nil {
		// The missing values can have changed since it was built: recovery
		// restores them from the log after replaying the ADD COLUMN that
		// first computed them.
		if !slices.EqualFunc(ix.missing, missing, types.Equal) {
			ix.missing = slices.Clone(missing)
			ix.rebuild(h.versions)
		}
		return
	}
	ix := newIndex(cols, missing)
	ix.rebuild(h.versions)
	h.indexes = append(h.indexes, ix)
}

// DropIndex discards the index over the given columns, if there is one.
func (h *Heap) DropIndex(cols []int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.indexes = slices.DeleteFunc(h.indexes, func(ix *index) bool {
		return slices.Equal(ix.cols, cols)
	})
}

// Lookup returns the versions visible to a transaction whose columns cols
// equal key, using the index over exactly those columns.
//
// ok is false when there is no such index, and the caller must then scan: an
// index can be dropped between a statement being planned and being run, so its
// absence is an ordinary answer rather than an error.
//
// A NULL anywhere in key matches nothing, because that is what SQL equality
// says. The result is freshly allocated, like Scan's.
func (h *Heap) Lookup(snap *Snapshot, self TxID, cols []int, key []types.Value) (out []*Version, ok bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	ix := h.find(cols)
	if ix == nil {
		return nil, false
	}

	var hash maphash.Hash
	hash.SetSeed(ix.seed)
	for _, val := range key {
		if val.IsNull() {
			return nil, true
		}
		val.Hash(&hash)
	}
	for _, v := range ix.buckets[hash.Sum64()] {
		if ix.matches(v, key) && v.Visible(snap, self) {
			out = append(out, v)
		}
	}
	return out, true
}

// Sees reports whether a version is visible to a transaction.
//
// It is Version.Visible under the heap's lock, for a caller that holds a
// version it got earlier and needs to know whether it still stands: another
// transaction may be stamping the version deleted at that very moment.
func (h *Heap) Sees(snap *Snapshot, self TxID, v *Version) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return v.Visible(snap, self)
}

// Unseen describes the versions carrying a key that a transaction cannot see
// and that may nonetheless be, or become, somebody's row.
type Unseen struct {
	// Committed are versions written by a transaction that committed after
	// this one's snapshot was taken, and not since deleted. They exist; this
	// transaction is merely too old to see them.
	Committed []*Version
	// Pending are versions written by another transaction that has not
	// finished. They will exist if it commits and never did if it rolls back.
	Pending []*Version
}

// LookupUnseen returns the versions carrying a key that a transaction cannot
// see but must still reckon with, using the index over exactly cols.
//
// This is the question a uniqueness check has to ask and a query must not. A
// snapshot hides a row inserted by a concurrent transaction, which is the
// point of a snapshot -- but two transactions that each insert the same key
// and each look only at what they can see would both pass, and the table
// would end up with the key twice. PostgreSQL closes that gap by checking
// uniqueness against every version there is, whatever the snapshot says, and
// this is the same check.
//
// A version whose creator rolled back is not reported, and neither is one
// whose deletion has committed: neither can ever be anyone's row again.
// ok is false when there is no index over cols.
func (h *Heap) LookupUnseen(snap *Snapshot, self TxID, cols []int, key []types.Value) (unseen Unseen, ok bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	ix := h.find(cols)
	if ix == nil {
		return Unseen{}, false
	}

	var hash maphash.Hash
	hash.SetSeed(ix.seed)
	for _, val := range key {
		if val.IsNull() {
			return Unseen{}, true
		}
		val.Hash(&hash)
	}
	for _, v := range ix.buckets[hash.Sum64()] {
		if !ix.matches(v, key) || v.Visible(snap, self) {
			continue
		}
		if v.XMax == self {
			// Invisible only because this transaction deleted it, which is
			// what an update does to the version it replaces. It has to be
			// passed over, or a row could never keep its own key.
			continue
		}
		if v.XMax != InvalidTxID && h.statusOf(v.XMax) == Committed {
			continue
		}
		switch h.statusOf(v.XMin) {
		case Committed:
			unseen.Committed = append(unseen.Committed, v)
		case InProgress:
			unseen.Pending = append(unseen.Pending, v)
		}
	}
	return unseen, true
}
