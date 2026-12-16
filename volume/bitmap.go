package volume

import (
	"fmt"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// Bitmap is an in-memory cache of one device's storage (free-space)
// bitmap, BITMAP.SYS — see docs/PHASE-02.md's "Two bitmaps, not one" for
// why this is one of exactly two bitmaps an ODS-2 volume has, and why this
// one (as opposed to the index-file header-slot bitmap) is the one that
// tracks free *data* space.
//
// Background for readers new to this on-disk format: VMS never allocates
// disk space one block at a time. Instead, every device has a fixed
// "cluster size" (HomeBlock.ClusterSize, in blocks), and space is always
// allocated in whole clusters — so BITMAP.SYS records free/allocated
// status per *cluster*, not per block. A cluster size of 1 makes clusters
// and blocks the same thing; larger cluster sizes (common on real
// hardware, to keep the bitmap itself small on large volumes) mean each
// bit covers several consecutive blocks at once.
//
// BITMAP.SYS itself is an ordinary file (reserved file number 2,
// ondisk.BitmapFileFid) like any other: its first block is a
// StorageControlBlock (see ondisk/scb.go) recording the volume's total
// size and cluster size, and the blocks after that hold the actual
// free/allocated bits, packed by ondisk.BitmapTest/BitmapSet/BitmapClear
// (one bit per cluster, cluster 0 first).
//
// OpenBitmap reads all of this into memory once. FindFree/MarkAllocated/
// MarkFree then operate purely in memory — nothing is written back to the
// device until Flush is called. When to call it is mostly the caller's
// choice (see docs/PHASE-02.md's "Caching strategy" section): this
// package's own operations (CreateFile, DeleteFile, ...) don't flush,
// and Volume.Dismount flushes every device's bitmaps as its first step.
// The exceptions are Extend, which flushes the space it allocates (and an
// extension header's slot) before writing the header that uses it, and
// CreateHeader, which flushes a new header's slot before writing it,
// since a file open for write may grow many times before it closes (see
// Extend). Flush writes only the blocks changed since the last one. The
// cmd/ods2 tool flushes after each command that allocates or frees, so
// nothing it does is left dirty in memory; a long-lived caller that
// leaves flushing to Dismount (an emulator keeping a volume mounted for a
// whole session, say) loses its allocations' record if the process ends
// without dismounting.
type Bitmap struct {
	dev       *Device
	file      *File
	container diskimage.WritableContainer

	scb         ondisk.StorageControlBlock
	clusterSize uint32

	// totalClusters is how many clusters the volume actually has
	// (ceil(scb.VolumeSize / clusterSize)) — FindFree/MarkAllocated/
	// MarkFree never consider a cluster at or beyond this, even though
	// bits (below) is sized to a whole number of 512-byte blocks and so
	// may have a few extra, meaningless trailing bits as padding.
	totalClusters uint32

	// bits holds every bitmap block read from BITMAP.SYS, concatenated in
	// virtual-block order (VBN 2 first, immediately after the SCB at VBN
	// 1). Mutated in place by MarkAllocated/MarkFree.
	bits []byte

	// dirty records which blocks of bits MarkAllocated/MarkFree have
	// changed since the last Flush, which writes only those blocks (see
	// dirtyBlocks for why: a large volume's bitmap has hundreds of
	// blocks, and one allocation changes one or two).
	dirty dirtyBlocks
}

// OpenBitmap reads dev's storage bitmap (BITMAP.SYS) into memory, ready
// for allocation. dev must already have been mounted (so dev.IndexFile is
// populated — see Mount/bootstrapIndexFile) and opened for write: dev's
// underlying container must implement diskimage.WritableContainer, or
// OpenBitmap fails immediately rather than letting a later Flush fail
// confusingly.
func OpenBitmap(dev *Device) (*Bitmap, error) {
	container, ok := dev.Container.(diskimage.WritableContainer)
	if !ok {
		return nil, fmt.Errorf("volume: opening storage bitmap: device is not open for write")
	}

	bm, err := loadBitmap(dev)
	if err != nil {
		return nil, err
	}

	bm.container = container

	return bm, nil
}

// loadBitmap reads dev's storage bitmap (BITMAP.SYS) into memory exactly
// as OpenBitmap does, but without requiring dev to be open for write --
// shared by OpenBitmap itself (which adds that requirement, since it's the
// only path that can ever Flush a mutation back) and ANALYZE/DISK's
// read-only diagnostic pass (analyze.go), which only ever needs to inspect
// BITMAP.SYS's on-disk bits, never mutate them, and so has no need to
// require write access just to run. The returned Bitmap's container field
// is left nil; calling Flush on it would panic, which is intentional --
// nothing that obtains a Bitmap this way is expected to ever call it.
func loadBitmap(dev *Device) (*Bitmap, error) {
	header, err := readFileHeaderViaIndex(dev, dev.IndexFile.Extents, ondisk.BitmapFileFid)
	if err != nil {
		return nil, fmt.Errorf("volume: opening storage bitmap: %w", err)
	}

	file, err := buildFile(dev, header)
	if err != nil {
		return nil, fmt.Errorf("volume: opening storage bitmap: %w", err)
	}

	scbBuf := make([]byte, ondisk.BlockSize)
	if err := file.ReadBlock(1, scbBuf); err != nil {
		return nil, fmt.Errorf("volume: reading storage control block: %w", err)
	}

	scb, err := ondisk.DecodeStorageControlBlock(scbBuf)
	if err != nil {
		return nil, fmt.Errorf("volume: decoding storage control block: %w", err)
	}

	clusterSize := uint32(dev.Home.ClusterSize)
	if clusterSize == 0 {
		return nil, fmt.Errorf("volume: home block cluster size is zero")
	}

	if uint32(scb.ClusterSize) != clusterSize {
		return nil, fmt.Errorf(
			"volume: storage control block cluster size (%d) does not match home block's (%d)",
			scb.ClusterSize, clusterSize)
	}

	// One bit per cluster, packed 8 to a byte (see ondisk.BitmapTest),
	// rounded up to whole 512-byte blocks -- BITMAP.SYS, like every ODS-2
	// file, is only ever allocated in whole blocks, so the bits for the
	// volume's last few clusters typically share a block with some
	// trailing, meaningless padding bits.
	//
	// The volume's size is the storage control block's, a longword on the
	// volume, which nothing else checks: a damaged or forged volume can
	// claim 4 billion blocks, a bitmap of 512 MB, on a container of a few
	// thousand. The bitmap is for the blocks the container holds, the
	// smaller of the two, as ANALYZE/DISK_STRUCTURE takes them. The sum is
	// taken in 64 bits, so a size near the top can't wrap.
	volumeSize := uint64(scb.VolumeSize)
	if dev.Container != nil {
		volumeSize = min(volumeSize, uint64(dev.Container.Blocks()))
	}

	totalClusters := uint32((volumeSize + uint64(clusterSize) - 1) / uint64(clusterSize))
	bitmapBytes := (totalClusters + 7) / 8
	bitmapBlocks := (bitmapBytes + ondisk.BlockSize - 1) / ondisk.BlockSize

	bits := make([]byte, bitmapBlocks*ondisk.BlockSize)
	buf := make([]byte, ondisk.BlockSize)

	for i := uint32(0); i < bitmapBlocks; i++ {
		vbn := 2 + i // VBN 1 is the SCB; the bitmap bits start at VBN 2.
		if err := file.ReadBlock(vbn, buf); err != nil {
			return nil, fmt.Errorf("volume: reading storage bitmap block (VBN %d): %w", vbn, err)
		}

		copy(bits[i*ondisk.BlockSize:], buf)
	}

	return &Bitmap{
		dev:           dev,
		file:          file,
		scb:           scb,
		clusterSize:   clusterSize,
		totalClusters: totalClusters,
		bits:          bits,
	}, nil
}

// FindFree returns one contiguous extent of exactly clusters free
// clusters, or an error if the volume has no free run that long.
//
// This is a single deterministic left-to-right scan of the whole bitmap
// (first-fit), not the reference implementation's hint-based "start near
// the caller's last allocation" search -- see docs/PHASE-02.md's "what
// we're deliberately not porting" table for why: the reference's approach
// doesn't wrap around, so it can spuriously miss free space that exists
// earlier on the volume, and with no concurrent writers here there's no
// locality benefit worth that risk. A caller needing more space than the
// largest available free run is expected to call FindFree again for a
// smaller amount and accept fragmentation (see the type doc comment);
// this method never tries to satisfy a request from more than one run.
func (bm *Bitmap) FindFree(clusters uint32) (ondisk.Extent, error) {
	if clusters == 0 {
		return ondisk.Extent{}, fmt.Errorf("volume: FindFree requires at least one cluster, got 0")
	}

	var run uint32

	for c := uint32(0); c < bm.totalClusters; c++ {
		if ondisk.BitmapTest(bm.bits, c) {
			run++
			if run == clusters {
				start := c + 1 - clusters

				return ondisk.Extent{
					Count:    clusters * bm.clusterSize,
					StartLBN: start * bm.clusterSize,
				}, nil
			}
		} else {
			run = 0
		}
	}

	return ondisk.Extent{}, fmt.Errorf("volume: no free run of %d cluster(s) found", clusters)
}

// FreeClusters counts the clusters bm shows free (in memory, including
// allocations not yet flushed).
func (bm *Bitmap) FreeClusters() uint32 {
	var free uint32

	for c := uint32(0); c < bm.totalClusters; c++ {
		if ondisk.BitmapTest(bm.bits, c) {
			free++
		}
	}

	return free
}

// LargestFreeRun reports the length, in clusters, of the longest run of
// consecutive free clusters in bm (0 if none are free): the largest
// request FindFree can satisfy.
func (bm *Bitmap) LargestFreeRun() uint32 {
	var run, longest uint32

	for c := uint32(0); c < bm.totalClusters; c++ {
		if ondisk.BitmapTest(bm.bits, c) {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}

	return longest
}

// clusterRange converts an extent expressed in blocks (as every other
// package in this project works with them) into the cluster range it
// covers, validating that it's genuinely cluster-aligned -- space is only
// ever allocated a whole cluster at a time, so an extent that isn't a
// whole, aligned run of clusters cannot have come from this bitmap's own
// FindFree, and almost certainly indicates a caller bug.
func (bm *Bitmap) clusterRange(e ondisk.Extent) (start, count uint32, err error) {
	if e.Count == 0 {
		return 0, 0, fmt.Errorf("extent has a zero block count")
	}

	if e.StartLBN%bm.clusterSize != 0 {
		return 0, 0, fmt.Errorf("extent start LBN %d is not aligned to the volume's cluster size (%d)", e.StartLBN, bm.clusterSize)
	}

	if e.Count%bm.clusterSize != 0 {
		return 0, 0, fmt.Errorf("extent block count %d is not a whole number of clusters (cluster size %d)", e.Count, bm.clusterSize)
	}

	start = e.StartLBN / bm.clusterSize
	count = e.Count / bm.clusterSize

	if start+count > bm.totalClusters {
		return 0, 0, fmt.Errorf("extent covers clusters %d-%d, beyond the volume's %d cluster(s)", start, start+count-1, bm.totalClusters)
	}

	return start, count, nil
}

// MarkAllocated marks every cluster e covers as allocated (in memory
// only -- see Flush) and marks the bitmap dirty.
func (bm *Bitmap) MarkAllocated(e ondisk.Extent) error {
	start, count, err := bm.clusterRange(e)
	if err != nil {
		return fmt.Errorf("volume: MarkAllocated: %w", err)
	}

	for c := start; c < start+count; c++ {
		ondisk.BitmapClear(bm.bits, c)
	}

	bm.dirty.markBits(start, count)

	return nil
}

// MarkFree marks every cluster e covers as free (in memory only -- see
// Flush) and marks the bitmap dirty.
func (bm *Bitmap) MarkFree(e ondisk.Extent) error {
	start, count, err := bm.clusterRange(e)
	if err != nil {
		return fmt.Errorf("volume: MarkFree: %w", err)
	}

	for c := start; c < start+count; c++ {
		ondisk.BitmapSet(bm.bits, c)
	}

	bm.dirty.markBits(start, count)

	return nil
}

// Flush writes back to BITMAP.SYS each in-memory bitmap block that has
// been mutated since the last Flush (or since OpenBitmap, if Flush has
// never been called), and only those, then forgets them. Calling Flush
// on a clean bitmap is a cheap no-op -- it does not re-write anything.
//
// The StorageControlBlock (VBN 1) is never rewritten here: this package's
// decoded ondisk.StorageControlBlock doesn't model a running free-cluster
// count (the reference implementation's update_freecount() derives one on
// demand rather than storing it persistently), so there is nothing in it
// that a bitmap mutation would ever need to update.
func (bm *Bitmap) Flush() error {
	if !bm.dirty.any() {
		return nil
	}

	buf := make([]byte, ondisk.BlockSize)

	for _, i := range bm.dirty.sorted() {
		vbn := 2 + i // VBN 1 is the SCB; the bitmap bits start at VBN 2.

		lbn, err := resolveExtentLBN(bm.file.Extents, vbn)
		if err != nil {
			return fmt.Errorf("volume: flushing storage bitmap: locating VBN %d: %w", vbn, err)
		}

		copy(buf, bm.bits[i*ondisk.BlockSize:(i+1)*ondisk.BlockSize])

		if err := bm.container.WriteBlock(lbn, buf); err != nil {
			return fmt.Errorf("volume: flushing storage bitmap: writing LBN %d: %w", lbn, err)
		}
	}

	bm.dirty.clear()

	return nil
}
