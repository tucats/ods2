package volume

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// Insert and Remove change only the block an entry belongs in, as VMS
// does, splitting a full block and dropping an empty one.

// countingContainer counts the blocks written through it.
type countingContainer struct {
	diskimage.WritableContainer
	writes int
}

func (c *countingContainer) WriteBlock(lbn uint32, buf []byte) error {
	c.writes++

	return c.WritableContainer.WriteBlock(lbn, buf)
}

// newSpliceTestDirectory is an empty directory on a fresh writable volume,
// with the volume's bitmaps.
func newSpliceTestDirectory(t *testing.T) (*Directory, *Bitmap, *IndexBitmap, *Device) {
	t.Helper()

	dev, container := newWritableHeaderTestVolume(t)
	setIndexBitmapBits(t, container, []uint32{1, 2, 3})
	installWideTestBitmap(t, container)

	ib, err := OpenIndexBitmap(dev)
	if err != nil {
		t.Fatal(err)
	}

	bm, err := OpenBitmap(dev)
	if err != nil {
		t.Fatal(err)
	}

	return newWritableTestDirectory(t, dev, ib, "SPLICE.DIR"), bm, ib, dev
}

// checkDirectory checks that d lists exactly want, in directory order, and
// that every block in use holds entries in order (none empty but a lone
// block).
func checkDirectory(t *testing.T, d *Directory, want []ondisk.DirEntry, step string) {
	t.Helper()

	sorted := append([]ondisk.DirEntry{}, want...)
	sort.Slice(sorted, func(i, j int) bool { return directoryEntryLess(sorted[i], sorted[j]) })

	got, err := d.List()
	if err != nil {
		t.Fatalf("%s: List: %v", step, err)
	}

	if len(got) != len(sorted) || (len(got) > 0 && !reflect.DeepEqual(got, sorted)) {
		t.Fatalf("%s: List has %d entries, want %d (or a different order)", step, len(got), len(sorted))
	}

	blocks, err := d.blockEntries()
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}

	for i, block := range blocks {
		if len(block) == 0 && len(blocks) > 1 {
			t.Fatalf("%s: block %d of %d is empty", step, i+1, len(blocks))
		}
	}
}

// TestDirectorySpliceRandom inserts entries in random order, several
// versions of some names, then removes them in random order, checking the
// directory after every change, and once more reopened.
func TestDirectorySpliceRandom(t *testing.T) {
	d, bm, ib, dev := newSpliceTestDirectory(t)
	rng := rand.New(rand.NewSource(146))

	var model []ondisk.DirEntry

	for i := range 300 {
		model = append(model, ondisk.DirEntry{
			Name: fmt.Sprintf("F%05d.DAT", rng.Intn(120)), Version: uint16(i + 1),
			Fid: ondisk.Fid{Num: uint16(1000 + i), Seq: 1}, VersionLimit: ondisk.NoVersionLimit,
		})
	}

	for i, e := range model {
		if err := d.Insert(e.Name, e.Version, e.Fid, bm, ib); err != nil {
			t.Fatalf("Insert %d %s;%d: %v", i, e.Name, e.Version, err)
		}

		checkDirectory(t, d, model[:i+1], fmt.Sprintf("after insert %d", i))
	}

	if used := d.UsedBlocks(); used < 3 {
		t.Fatalf("300 entries use %d blocks: the test needs splits", used)
	}

	rng.Shuffle(len(model), func(i, j int) { model[i], model[j] = model[j], model[i] })

	for len(model) > 0 {
		e := model[0]
		model = model[1:]

		if err := d.Remove(e.Name, e.Version, bm, ib); err != nil {
			t.Fatalf("Remove %s;%d: %v", e.Name, e.Version, err)
		}

		checkDirectory(t, d, model, fmt.Sprintf("after removing %s;%d", e.Name, e.Version))

		if len(model) == 150 {
			reopened, err := (&Volume{Devices: []*Device{dev}}).OpenDirectory(d.Header.Fid)
			if err != nil {
				t.Fatal(err)
			}

			checkDirectory(t, reopened, model, "reopened")
		}
	}

	if used := d.UsedBlocks(); used != 1 {
		t.Errorf("an emptied directory uses %d blocks, want 1", used)
	}
}

// TestDirectorySpliceWritesOneBlock checks that adding a file to a large
// directory writes the one block it goes in, not the whole directory, and
// that a removal does the same.
func TestDirectorySpliceWritesOneBlock(t *testing.T) {
	d, bm, ib, dev := newSpliceTestDirectory(t)

	for i := range 600 {
		if err := d.Insert(fmt.Sprintf("FILE%04d.TXT", 2*i), 1, ondisk.Fid{Num: uint16(100 + i), Seq: 1}, bm, ib); err != nil {
			t.Fatal(err)
		}
	}

	// Made in order, the blocks are full: as many as a packing of every
	// entry takes.
	all, err := d.List()
	if err != nil {
		t.Fatal(err)
	}

	packed, err := packDirectoryEntries(all)
	if err != nil {
		t.Fatal(err)
	}

	if used := d.UsedBlocks(); used < 10 || int(used) != len(packed) {
		t.Fatalf("600 entries made in order use %d blocks, want %d", used, len(packed))
	}

	counter := &countingContainer{WritableContainer: dev.Container.(diskimage.WritableContainer)}
	dev.Container = counter

	// The first insert into a full block splits it and moves the blocks
	// after it; the next inserts find room in a half.
	most := 0

	for i := range 6 {
		counter.writes = 0

		if err := d.Insert(fmt.Sprintf("FILE%04d.TXT", 2*i+1), 1, ondisk.Fid{Num: uint16(900 + i), Seq: 1}, bm, ib); err != nil {
			t.Fatal(err)
		}

		if i > 0 {
			most = max(most, counter.writes)
		}
	}

	if most != 1 {
		t.Errorf("an insert wrote up to %d blocks, want 1", most)
	}

	counter.writes = 0

	if err := d.Remove("FILE0400.TXT", 1, bm, ib); err != nil {
		t.Fatal(err)
	}

	if counter.writes != 1 {
		t.Errorf("a removal wrote %d blocks, want 1", counter.writes)
	}
}

// TestSplitDirectoryBlockHalves checks that a full block splits into two
// halves that both fit, and that one overfilled at its end keeps its
// first block full.
func TestSplitDirectoryBlockHalves(t *testing.T) {
	var entries []ondisk.DirEntry

	for i := 0; ; i++ {
		entries = append(entries, ondisk.DirEntry{Name: fmt.Sprintf("NAME%04d.TXT", i), Version: 1, Fid: ondisk.Fid{Num: uint16(i + 1), Seq: 1}})

		if _, err := ondisk.EncodeDirectoryBlock(entries); err != nil {
			break
		}
	}

	pieces, err := splitDirectoryBlock(entries, 0)
	if err != nil {
		t.Fatal(err)
	}

	if len(pieces) != 2 || len(pieces[0]) != len(entries)/2 || len(pieces[0])+len(pieces[1]) != len(entries) {
		t.Fatalf("%d entries split %d ways", len(entries), len(pieces))
	}

	pieces, err = splitDirectoryBlock(entries, len(entries)-1)
	if err != nil {
		t.Fatal(err)
	}

	if len(pieces) != 2 || len(pieces[1]) != 1 {
		t.Fatalf("an append split %d ways, the last of %d entries", len(pieces), len(pieces[len(pieces)-1]))
	}
}
