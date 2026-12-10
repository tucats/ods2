package volume

import (
	"slices"

	"github.com/tucats/ods2/ondisk"
)

// bitsPerBlock is how many bitmap bits one 512-byte disk block holds:
// both of a volume's bitmaps (BITMAP.SYS's cluster bits and INDEXF.SYS's
// header-slot bits) pack eight bits to a byte.
const bitsPerBlock = ondisk.BlockSize * 8

// dirtyBlocks records which blocks of an in-memory bitmap (Bitmap or
// IndexBitmap) have changed since it was last flushed, by their index
// within the bitmap (0 is the bitmap's first block, whatever VBN of its
// file that is). Flush writes only these blocks back, rather than the
// whole bitmap.
//
// That matters because a file growing a little at a time (a log file an
// open program keeps writing, extended a cluster or two at a time) should
// have each extension recorded on disk as it happens -- otherwise a crash
// leaves blocks the file uses marked free, where another file could be
// given them -- and on a large volume the storage bitmap runs to hundreds
// of blocks, while one allocation changes one or two of them.
type dirtyBlocks map[uint32]struct{}

// markBits records that bits first through first+count-1 changed, so
// every block holding one of them is written by the next flush. A count
// of zero marks nothing.
func (d *dirtyBlocks) markBits(first, count uint32) {
	if count == 0 {
		return
	}

	if *d == nil {
		*d = dirtyBlocks{}
	}

	for block := first / bitsPerBlock; block <= (first+count-1)/bitsPerBlock; block++ {
		(*d)[block] = struct{}{}
	}
}

// any reports whether some block is waiting to be written.
func (d dirtyBlocks) any() bool {
	return len(d) > 0
}

// sorted returns the dirty blocks' indexes in ascending order, so a flush
// writes them in the order they lie in the bitmap file.
func (d dirtyBlocks) sorted() []uint32 {
	blocks := make([]uint32, 0, len(d))
	for block := range d {
		blocks = append(blocks, block)
	}

	slices.Sort(blocks)

	return blocks
}

// clear forgets every dirty block, after a flush has written them.
func (d *dirtyBlocks) clear() {
	*d = nil
}
