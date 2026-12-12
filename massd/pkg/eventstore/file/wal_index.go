package file

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
)

const (
	walIDSize       = 36 // Validated event IDs retain their original spelling.
	indexLeafData   = walIDSize + sha256.Size
	indexBranchData = 2 + 8 + 8
	indexLeafSize   = indexLeafData + 4
	indexBranchSize = indexBranchData + 4
	indexRecordSize = indexLeafSize + indexBranchSize
	indexCacheSize  = 256
)

// walIndex is a disposable disk trie over the exact event ID bytes. Each
// insertion adds a leaf and, after the first insertion, one branch at the
// first differing bit. Branch bits increase along any path, so lookups can
// never visit more than walIDSize*8 branches, regardless of history length.
//
// A positive reference is a leaf at that WAL position. A negative reference
// points to the branch stored alongside the leaf at the negated position.
// Using WAL positions as file slots also gives reads a direct digest check.
type walIndex struct {
	file  *os.File
	root  int64
	cache [indexCacheSize]cachedBranch
}

var errDuplicateWALID = errors.New("duplicate event ID")

type indexBranch struct {
	bit   uint16
	child [2]int64
}

type cachedBranch struct {
	ref  int64
	node indexBranch
}

func newWALIndex() (*walIndex, error) {
	f, err := os.CreateTemp("", "mass-event-index-*")
	if err != nil {
		return nil, fmt.Errorf("create WAL index: %w", err)
	}
	// Unlink immediately. The file is private to the handle and the OS also
	// reclaims it after a process crash. It never needs a durability barrier.
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &walIndex{file: f}, nil
}

func indexOffset(position int64) int64 {
	return (position - 1) * indexRecordSize
}

// Check each on-disk lookup node before using it to decide a duplicate
// or a miss. WAL prefix validation still decides authority on rebuild.
func (x *walIndex) readChecked(raw []byte, offset int64) error {
	if _, err := x.file.ReadAt(raw, offset); err != nil {
		return err
	}
	data := raw[:len(raw)-4]
	if crc32.ChecksumIEEE(data) != binary.LittleEndian.Uint32(raw[len(data):]) {
		return errWALIndexMismatch
	}
	return nil
}

func setIndexChecksum(raw []byte) {
	data := raw[:len(raw)-4]
	binary.LittleEndian.PutUint32(raw[len(data):], crc32.ChecksumIEEE(data))
}

func (x *walIndex) refAt(position uint64) (walEntry, error) {
	var raw [indexLeafSize]byte
	if err := x.readChecked(raw[:], indexOffset(int64(position))); err != nil {
		return walEntry{}, fmt.Errorf("read WAL index leaf: %w", err)
	}
	return walEntry{string(raw[:walIDSize]), [sha256.Size]byte(raw[walIDSize:indexLeafData])}, nil
}

func (x *walIndex) branch(ref int64) (indexBranch, error) {
	cached := &x.cache[(-ref)%indexCacheSize]
	if cached.ref != ref {
		var raw [indexBranchSize]byte
		if err := x.readChecked(raw[:], indexOffset(-ref)+indexLeafSize); err != nil {
			return indexBranch{}, fmt.Errorf("read WAL index branch: %w", err)
		}
		*cached = cachedBranch{ref, indexBranch{
			bit:   binary.LittleEndian.Uint16(raw[:2]),
			child: [2]int64{int64(binary.LittleEndian.Uint64(raw[2:10])), int64(binary.LittleEndian.Uint64(raw[10:18]))},
		}}
	}
	return cached.node, nil
}

func (b indexBranch) encode(raw []byte) {
	binary.LittleEndian.PutUint16(raw[:2], b.bit)
	binary.LittleEndian.PutUint64(raw[2:10], uint64(b.child[0]))
	binary.LittleEndian.PutUint64(raw[10:18], uint64(b.child[1]))
	setIndexChecksum(raw)
}

func idBit(id string, bit uint16) byte {
	return (id[bit/8] >> (7 - bit%8)) & 1
}

func (x *walIndex) find(id string) (walRef, error) {
	if len(id) != walIDSize || x.root == 0 {
		return walRef{}, nil
	}
	ref := x.root
	for ref < 0 {
		node, err := x.branch(ref)
		if err != nil {
			return walRef{}, err
		}
		ref = node.child[idBit(id, node.bit)]
	}
	entry, err := x.refAt(uint64(ref))
	if err != nil || entry.id != id {
		return walRef{}, err
	}
	return walRef{uint64(ref), entry.digest}, nil
}

// insert checks uniqueness while rebuilding as well as during append. I/O
// failure invalidates the scratch index. The caller can rebuild it from WAL.
func (x *walIndex) insert(position uint64, entry walEntry) error {
	leaf := int64(position)
	var raw [indexRecordSize]byte
	copy(raw[:walIDSize], entry.id)
	copy(raw[walIDSize:indexLeafData], entry.digest[:])
	setIndexChecksum(raw[:indexLeafSize])
	if x.root == 0 {
		if _, err := x.file.WriteAt(raw[:], indexOffset(leaf)); err != nil {
			return fmt.Errorf("write WAL index leaf: %w", err)
		}
		x.root = leaf
		return nil
	}

	type branchStep struct {
		ref  int64
		node indexBranch
	}
	var path [walIDSize * 8]branchStep
	depth := 0
	ref := x.root
	for ref < 0 {
		node, err := x.branch(ref)
		if err != nil {
			return err
		}
		path[depth] = branchStep{ref, node}
		depth++
		ref = node.child[idBit(entry.id, node.bit)]
	}
	old, err := x.refAt(uint64(ref))
	if err != nil {
		return err
	}
	if old.id == entry.id {
		return fmt.Errorf("%w %s", errDuplicateWALID, entry.id)
	}
	var bit uint16
	for idBit(old.id, bit) == idBit(entry.id, bit) {
		bit++
	}
	// Graft the new branch above all discriminators that follow this bit.
	for depth > 0 && path[depth-1].node.bit > bit {
		ref = path[depth-1].ref
		depth--
	}
	direction := idBit(entry.id, bit)
	node := indexBranch{bit: bit}
	node.child[direction], node.child[direction^1] = leaf, ref
	node.encode(raw[indexLeafSize:])
	if _, err := x.file.WriteAt(raw[:], indexOffset(leaf)); err != nil {
		return fmt.Errorf("write WAL index record: %w", err)
	}
	x.cache[leaf%indexCacheSize] = cachedBranch{-leaf, node}
	if depth == 0 {
		x.root = -leaf
		return nil
	}
	parent := path[depth-1]
	parent.node.child[idBit(entry.id, parent.node.bit)] = -leaf
	parent.node.encode(raw[:indexBranchSize])
	if _, err := x.file.WriteAt(raw[:indexBranchSize], indexOffset(-parent.ref)+indexLeafSize); err != nil {
		return fmt.Errorf("write WAL index parent: %w", err)
	}
	x.cache[(-parent.ref)%indexCacheSize] = cachedBranch(parent)
	return nil
}
