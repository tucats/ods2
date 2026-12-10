package volume

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// TestDirtyBlocksMarkBits: a run of bits marks every block it touches,
// and only those.
func TestDirtyBlocksMarkBits(t *testing.T) {
	var d dirtyBlocks

	if d.any() {
		t.Fatal("a new dirtyBlocks has dirty blocks")
	}

	d.markBits(5, 0) // nothing
	d.markBits(bitsPerBlock-1, 2)
	d.markBits(3*bitsPerBlock+7, 1)

	if got, want := d.sorted(), []uint32{0, 1, 3}; !slices.Equal(got, want) {
		t.Errorf("dirty blocks = %v, want %v", got, want)
	}

	d.clear()

	if d.any() {
		t.Error("dirty blocks remain after clear")
	}
}

// lbnRecorder counts the blocks written through it.
type lbnRecorder struct {
	diskimage.WritableContainer
	writes []uint32
}

func (c *lbnRecorder) WriteBlock(lbn uint32, data []byte) error {
	c.writes = append(c.writes, lbn)

	return c.WritableContainer.WriteBlock(lbn, data)
}

// newDirtyTestVolume makes and mounts a volume of 20000 one-block
// clusters, whose storage bitmap is five blocks long.
func newDirtyTestVolume(t *testing.T) *Volume {
	t.Helper()

	c, err := diskimage.Create(filepath.Join(t.TempDir(), "DIRTY.dsk"), 20000)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })

	if err := Initialize(c, InitializeOptions{Label: "DIRTY", ClusterSize: 1}); err != nil {
		t.Fatal(err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatal(err)
	}

	return vol
}

// TestBitmapFlushWritesOnlyChangedBlocks: Flush writes the one block a
// small allocation changed, not the whole bitmap.
func TestBitmapFlushWritesOnlyChangedBlocks(t *testing.T) {
	vol := newDirtyTestVolume(t)

	bm, err := OpenBitmap(vol.Devices[0])
	if err != nil {
		t.Fatal(err)
	}

	if blocks := len(bm.bits) / ondisk.BlockSize; blocks < 3 {
		t.Fatalf("bitmap has %d block(s); the test needs at least 3", blocks)
	}

	counter := &lbnRecorder{WritableContainer: bm.container}
	bm.container = counter

	// Cluster 10000 is the third bitmap block's (bits 8192-12287).
	e := ondisk.Extent{StartLBN: 10000, Count: 4}
	if err := bm.MarkAllocated(e); err != nil {
		t.Fatal(err)
	}

	if err := bm.Flush(); err != nil {
		t.Fatal(err)
	}

	lbn, err := resolveExtentLBN(bm.file.Extents, 2+2)
	if err != nil {
		t.Fatal(err)
	}

	if want := []uint32{lbn}; !slices.Equal(counter.writes, want) {
		t.Errorf("Flush wrote LBNs %v, want %v (bitmap VBN 4 only)", counter.writes, want)
	}

	// A second Flush has nothing to write.
	counter.writes = nil

	if err := bm.Flush(); err != nil {
		t.Fatal(err)
	}

	if len(counter.writes) != 0 {
		t.Errorf("a clean Flush wrote LBNs %v", counter.writes)
	}

	// And the block written holds the change.
	reread, err := loadBitmap(vol.Devices[0])
	if err != nil {
		t.Fatal(err)
	}

	for c := uint32(10000); c < 10004; c++ {
		if ondisk.BitmapTest(reread.bits, c) {
			t.Errorf("cluster %d reads back free after Flush", c)
		}
	}
}

// TestExtendRecordsAllocationAtOnce: a file open for write that grows
// past its allocation has its new blocks, and its header's slot, marked
// allocated on disk before it closes, with no flush of the caller's, so a
// crash while it is open can't leave them marked free.
func TestExtendRecordsAllocationAtOnce(t *testing.T) {
	vol := newDirtyTestVolume(t)
	dev := vol.Devices[0]

	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatal(err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatal(err)
	}

	mfd, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatal(err)
	}

	f, err := vol.CreateFile(mfd, "GROW.LOG", ondisk.RecAttr{}, bm, ib)
	if err != nil {
		t.Fatal(err)
	}

	block := bytes.Repeat([]byte{'x'}, ondisk.BlockSize)
	for vbn := uint32(1); vbn <= 10; vbn++ {
		if err := f.WriteBlock(vbn, block); err != nil {
			t.Fatalf("WriteBlock(%d): %v", vbn, err)
		}
	}

	// No Flush and no Close: what is on disk now is what a crash leaves.
	onDisk, err := loadBitmap(dev)
	if err != nil {
		t.Fatal(err)
	}

	// The header's slot is marked in use on disk too (CreateHeader).
	onDiskSlots, err := OpenIndexBitmap(dev)
	if err != nil {
		t.Fatal(err)
	}

	if !ondisk.BitmapTest(onDiskSlots.bits, f.Header.Fid.Number()-1) {
		t.Errorf("file %v's header slot is marked free on disk", f.Header.Fid)
	}

	if len(f.Extents) == 0 {
		t.Fatal("the file has no extents after writing 10 blocks")
	}

	for _, e := range f.Extents {
		for lbn := e.StartLBN; lbn < e.StartLBN+e.Count; lbn++ {
			if ondisk.BitmapTest(onDisk.bits, lbn) {
				t.Errorf("LBN %d, mapped by the open file, is marked free on disk", lbn)
			}
		}
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
