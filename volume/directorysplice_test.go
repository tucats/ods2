package volume

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"strings"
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

	// Made in order, each block but the last is left three quarters
	// full (directoryLastBlockFill): 15 of these entries of 26 bytes.
	if used := d.UsedBlocks(); used != 600/15 {
		t.Fatalf("600 entries made in order use %d blocks, want %d", used, 600/15)
	}

	counter := &countingContainer{WritableContainer: dev.Container.(diskimage.WritableContainer)}
	dev.Container = counter

	// A block has room for four more of these entries. An insert writes
	// the one block it goes in until that block is full; the insert that
	// splits it moves the blocks after it, and the next finds room in a
	// half.
	splits := 0

	for i := range 6 {
		counter.writes = 0

		if err := d.Insert(fmt.Sprintf("FILE%04d.TXT", 2*i+1), 1, ondisk.Fid{Num: uint16(900 + i), Seq: 1}, bm, ib); err != nil {
			t.Fatal(err)
		}

		if counter.writes != 1 {
			splits++
		}
	}

	if splits != 1 {
		t.Errorf("%d of 6 inserts wrote more than one block, want 1, the one that split the block", splits)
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

// lastBlockName is a file name whose directory entry, with one version,
// takes size bytes: 14 and the name with its dot and type, which is made
// even. The name is a run of X's and n in three digits, and the type a
// run of T's, as govax's probe testdata/fil211c makes them.
func lastBlockName(size, n int) string {
	length := size - 14 // the name, the dot, and the type

	// A name has 39 characters at most, and so has a type: the longest
	// entry's name and type are 79 characters, made even.
	types := min(max(length-40, 0), 39)
	letters := min(length-4-types, 36)

	return strings.Repeat("X", letters) + fmt.Sprintf("%03d.", n) + strings.Repeat("T", types)
}

// blockCounts is how many entries each of d's blocks holds.
func blockCounts(t *testing.T, d *Directory) []int {
	t.Helper()

	blocks, err := d.blockEntries()
	if err != nil {
		t.Fatal(err)
	}

	counts := make([]int, len(blocks))
	for i, block := range blocks {
		counts[i] = len(block)
	}

	return counts
}

// TestDirectoryLastBlockInOrder holds a directory whose files are made in
// the order of their names to VMS 7.1's (govax's testdata/fil211b, D01,
// and testdata/fil211c, D11 to D17): the last block fills, and the file
// that doesn't fit splits it at three quarters.
func TestDirectoryLastBlockInOrder(t *testing.T) {
	for _, c := range []struct {
		size, files int
		second      int   // the file that makes the second block
		then        []int // the blocks just after it
		want        []int // the blocks at the end
	}{
		{18, 55, 29, []int{22, 7}, []int{22, 22, 11}},
		{24, 42, 22, []int{16, 6}, []int{16, 16, 10}},
		{26, 38, 20, []int{15, 5}, []int{15, 15, 8}},
		{38, 26, 14, []int{11, 3}, []int{11, 11, 4}},
		{52, 20, 10, []int{8, 2}, []int{8, 8, 4}},
		{60, 16, 9, []int{7, 2}, []int{7, 7, 2}},
		{70, 14, 8, []int{6, 2}, []int{6, 6, 2}},
		{94, 12, 6, []int{5, 1}, []int{5, 5, 2}},
	} {
		d, bm, ib, _ := newSpliceTestDirectory(t)

		for n := 1; n <= c.files; n++ {
			if err := d.Insert(lastBlockName(c.size, n), 1, ondisk.Fid{Num: uint16(100 + n), Seq: 1}, bm, ib); err != nil {
				t.Fatal(err)
			}

			got := blockCounts(t, d)

			switch {
			case n < c.second && len(got) != 1:
				t.Fatalf("entries of %d bytes made in order: blocks of %v after file %d, want one block until file %d", c.size, got, n, c.second)
			case n == c.second && !slices.Equal(got, c.then):
				t.Errorf("entries of %d bytes made in order: blocks of %v after file %d, want %v", c.size, got, n, c.then)
			}
		}

		if got := blockCounts(t, d); !slices.Equal(got, c.want) {
			t.Errorf("%d entries of %d bytes made in order: blocks of %v, want %v", c.files, c.size, got, c.want)
		}
	}
}

// TestDirectoryLastBlockSplit holds the split of a directory's last block
// to VMS 7.1's (testdata/fil211b, D02, and testdata/fil211c, D21 to D23):
// files made in the opposite order of their names each go before all the
// others, the first split is the last block's, at three quarters, and the
// next is the first block's, in half.
func TestDirectoryLastBlockSplit(t *testing.T) {
	for _, c := range []struct {
		size, files int
		first       []int // after the first split
		second      []int // after the second
		end         []int
	}{
		{24, 30, []int{16, 6}, []int{11, 11, 6}, []int{13, 11, 6}},
		{38, 20, []int{11, 3}, []int{7, 7, 3}, []int{10, 7, 3}},
		{52, 10, []int{8, 2}, nil, []int{8, 2}},
		{94, 9, []int{5, 1}, []int{3, 3, 1}, []int{5, 3, 1}},
	} {
		d, bm, ib, _ := newSpliceTestDirectory(t)

		var first, second []int

		for n := c.files; n >= 1; n-- {
			if err := d.Insert(lastBlockName(c.size, n), 1, ondisk.Fid{Num: uint16(100 + n), Seq: 1}, bm, ib); err != nil {
				t.Fatal(err)
			}

			switch counts := blockCounts(t, d); {
			case len(counts) == 2 && first == nil:
				first = counts
			case len(counts) == 3 && second == nil:
				second = counts
			}
		}

		if !slices.Equal(first, c.first) || !slices.Equal(second, c.second) {
			t.Errorf("entries of %d bytes made in the opposite order: splits of %v and %v, want %v and %v", c.size, first, second, c.first, c.second)
		}

		if got := blockCounts(t, d); !slices.Equal(got, c.end) {
			t.Errorf("entries of %d bytes made in the opposite order: blocks of %v at the end, want %v", c.size, got, c.end)
		}
	}
}

// TestDirectoryLastBlockVersions holds a name's versions in a
// directory's last block to VMS 7.1's (testdata/fil211c, D31 and D32):
// eight entries of 52 bytes, then twelve more versions of one of them,
// which grows in its block until the block is full. The split leaves the
// names' records that end below three quarters of the block.
func TestDirectoryLastBlockVersions(t *testing.T) {
	for _, c := range []struct {
		name int
		want []int // each block's names
	}{
		{8, []int{7, 1}},
		{1, []int{5, 3}},
	} {
		d, bm, ib, _ := newSpliceTestDirectory(t)

		for n := 1; n <= 8; n++ {
			if err := d.Insert(lastBlockName(52, n), 1, ondisk.Fid{Num: uint16(100 + n), Seq: 1}, bm, ib); err != nil {
				t.Fatal(err)
			}
		}

		for version := uint16(2); version <= 13; version++ {
			if got := blockCounts(t, d); len(got) != 1 {
				t.Fatalf("version %d of name %d: the block split before it was full, blocks of %v", version-1, c.name, got)
			}

			if err := d.Insert(lastBlockName(52, c.name), version, ondisk.Fid{Num: uint16(200 + version), Seq: 1}, bm, ib); err != nil {
				t.Fatal(err)
			}
		}

		blocks, err := d.blockEntries()
		if err != nil {
			t.Fatal(err)
		}

		var got []int

		for _, block := range blocks {
			names := map[string]bool{}
			for _, e := range block {
				names[e.Name] = true
			}

			got = append(got, len(names))
		}

		if !slices.Equal(got, c.want) {
			t.Errorf("thirteen versions of name %d: blocks of %v names, want %v", c.name, got, c.want)
		}
	}
}

// TestDirectoryLastBlockFront checks that an entry is put in the last
// block while it fits, though the block is three quarters full, as VMS
// 7.1 puts it (testdata/fil211c, D41): the mark is where a full block is
// split, not a limit.
func TestDirectoryLastBlockFront(t *testing.T) {
	d, bm, ib, _ := newSpliceTestDirectory(t)

	for n := 11; n <= 18; n++ {
		if err := d.Insert(lastBlockName(52, n), 1, ondisk.Fid{Num: uint16(100 + n), Seq: 1}, bm, ib); err != nil {
			t.Fatal(err)
		}
	}

	if err := d.Insert(lastBlockName(52, 5), 1, ondisk.Fid{Num: 200, Seq: 1}, bm, ib); err != nil {
		t.Fatal(err)
	}

	if got := blockCounts(t, d); !slices.Equal(got, []int{9}) {
		t.Errorf("blocks of %v, want one of 9", got)
	}
}
