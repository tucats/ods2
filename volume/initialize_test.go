package volume

import (
	"errors"
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// TestInitializeProducesMountableVolume is this subtask's primary
// acceptance test, matching docs/PHASE-02.md subtask 12's own test plan:
// Initialize a fresh container, Mount it, and confirm every reserved file
// is exactly where the master file directory says it is -- then create a
// file on the freshly initialized volume (subtask 10), dismount it
// (subtask 11), and confirm a completely independent re-mount reads it
// back correctly.
func TestInitializeProducesMountableVolume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.dsk")

	c, err := diskimage.Create(path, 400)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{Label: "TESTVOL"}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]
	if got, want := dev.Home.VolumeName, "TESTVOL"; got != want {
		t.Errorf("VolumeName = %q, want %q", got, want)
	}

	if got, want := dev.Home.ReservedFiles, uint16(ondisk.ReservedFileCount); got != want {
		t.Errorf("ReservedFiles = %d, want %d", got, want)
	}

	dir, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatalf("OpenDirectory(MasterFileDirectoryFid): %v", err)
	}

	entries, err := dir.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(entries) != len(reservedFiles) {
		t.Fatalf("master file directory has %d entries, want %d", len(entries), len(reservedFiles))
	}

	byName := make(map[string]ondisk.DirEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	for _, spec := range reservedFiles {
		e, ok := byName[spec.name]
		if !ok {
			t.Errorf("master file directory is missing %s", spec.name)

			continue
		}

		if e.Fid.Number() != spec.fid.Number() {
			t.Errorf("%s has file number %d, want %d", spec.name, e.Fid.Number(), spec.fid.Number())
		}

		f, err := vol.OpenFID(e.Fid)
		if err != nil {
			t.Errorf("OpenFID(%s): %v", spec.name, err)

			continue
		}

		if f.Header.Backlink.Number() != ondisk.MasterFileDirectoryFid.Number() {
			t.Errorf("%s Backlink = %v, want the master file directory", spec.name, f.Header.Backlink)
		}
	}

	// Create a file on the freshly initialized volume, using the same
	// write-path machinery (subtask 10) any other mounted-/WRITE volume
	// would.
	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatalf("Bitmap: %v", err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	f, err := vol.CreateFile(dir, "HELLO.TXT", ondisk.RecAttr{Format: ondisk.RecordFormatFixed}, bm, ib)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}

	content := bytes.Repeat([]byte{0x42}, ondisk.BlockSize)
	if err := f.WriteBlock(1, content); err != nil {
		t.Fatalf("WriteBlock: %v", err)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := vol.Dismount(); err != nil {
		t.Fatalf("Dismount: %v", err)
	}

	// Re-open completely independently -- a fresh container, a fresh
	// Mount -- so nothing here could be sharing in-memory state with the
	// Volume above; if HELLO.TXT reads back correctly now, it's because
	// Initialize+CreateFile+Dismount actually wrote a self-consistent
	// volume to disk.
	reopened, err := diskimage.Open(path)
	if err != nil {
		t.Fatalf("diskimage.Open (reopened): %v", err)
	}

	defer func() { _ = reopened.Close() }()

	vol2, err := Mount(reopened)
	if err != nil {
		t.Fatalf("Mount (reopened): %v", err)
	}

	dir2, err := vol2.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatalf("OpenDirectory (reopened): %v", err)
	}

	entry, err := dir2.Lookup("HELLO.TXT", 0)
	if err != nil {
		t.Fatalf("Lookup(HELLO.TXT) (reopened): %v", err)
	}

	f2, err := vol2.OpenFID(entry.Fid)
	if err != nil {
		t.Fatalf("OpenFID(HELLO.TXT) (reopened): %v", err)
	}

	buf := make([]byte, ondisk.BlockSize)
	if err := f2.ReadBlock(1, buf); err != nil {
		t.Fatalf("ReadBlock(1) (reopened): %v", err)
	}

	if !bytes.Equal(buf, content) {
		t.Error("HELLO.TXT's content doesn't round-trip through Initialize+CreateFile+Dismount+Mount")
	}
}

// TestInitializeAppliesDefaults confirms every InitializeOptions field's
// documented default applies when left at its zero value.
func TestInitializeAppliesDefaults(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "defaults.dsk"), 300)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	home := vol.Devices[0].Home

	if home.VolumeName != "NONAME" {
		t.Errorf("VolumeName = %q, want %q", home.VolumeName, "NONAME")
	}

	if home.VolumeOwner != (ondisk.Uic{Group: 1, Member: 4}) {
		t.Errorf("VolumeOwner = %v, want [1,4]", home.VolumeOwner)
	}

	if home.FileProtection != defaultFileProtection {
		t.Errorf("FileProtection = %#x, want %#x", home.FileProtection, uint16(defaultFileProtection))
	}

	if home.ClusterSize != 1 {
		t.Errorf("ClusterSize = %d, want 1", home.ClusterSize)
	}

	if home.VolumeCharacteristics != 0 || home.WindowSize != defaultWindowSize {
		t.Errorf("VolumeCharacteristics %#x, WindowSize %d; want 0 and %d", home.VolumeCharacteristics, home.WindowSize, defaultWindowSize)
	}

	// INIT's default: blocks / ((cluster+1) * 2).
	if home.MaxFiles != 300/4 {
		t.Errorf("MaxFiles = %d, want %d", home.MaxFiles, 300/4)
	}

	if home.ReservedFiles != ondisk.ReservedFileCount {
		t.Errorf("ReservedFiles = %d, want %d", home.ReservedFiles, ondisk.ReservedFileCount)
	}
}

// TestInitializeHonorsOptions confirms every InitializeOptions field, when
// given explicitly, actually reaches the resulting home block -- the
// mirror image of TestInitializeAppliesDefaults.
func TestInitializeHonorsOptions(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "options.dsk"), 400)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	opts := InitializeOptions{
		Label:          "MYVOL",
		Owner:          ondisk.Uic{Group: 0o10, Member: 4},
		FileProtection: 0xFF00,
		ClusterSize:    2,
		MaxFiles:       64,

		VolumeCharacteristics: ondisk.VchErase | ondisk.VchNoHighWater,
		WindowSize:            20,
	}

	if err := Initialize(c, opts); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	home := vol.Devices[0].Home

	if home.VolumeName != opts.Label {
		t.Errorf("VolumeName = %q, want %q", home.VolumeName, opts.Label)
	}

	if home.VolumeOwner != opts.Owner {
		t.Errorf("VolumeOwner = %v, want %v", home.VolumeOwner, opts.Owner)
	}

	if home.FileProtection != opts.FileProtection {
		t.Errorf("FileProtection = %#x, want %#x", home.FileProtection, opts.FileProtection)
	}

	if home.ClusterSize != opts.ClusterSize {
		t.Errorf("ClusterSize = %d, want %d", home.ClusterSize, opts.ClusterSize)
	}

	if home.MaxFiles != opts.MaxFiles {
		t.Errorf("MaxFiles = %d, want %d", home.MaxFiles, opts.MaxFiles)
	}

	if home.VolumeCharacteristics != opts.VolumeCharacteristics {
		t.Errorf("VolumeCharacteristics = %#x, want %#x", home.VolumeCharacteristics, opts.VolumeCharacteristics)
	}

	if home.WindowSize != opts.WindowSize {
		t.Errorf("WindowSize = %d, want %d", home.WindowSize, opts.WindowSize)
	}
}

// TestInitializeRejectsUndersizedVolume confirms Initialize fails clearly,
// rather than writing a truncated/inconsistent volume, when the container
// is too small for even the minimal reserved layout to fit.
func TestInitializeRejectsUndersizedVolume(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "tiny.dsk"), 5)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{}); err == nil {
		t.Error("Initialize on a 5-block volume: want an error, got nil")
	}
}

// TestInitializeRejectsMaxFilesBelowReservedCount confirms an explicit
// MaxFiles too small to even hold the 9 reserved files is rejected with a
// clear error rather than silently corrupting the reserved-file layout.
func TestInitializeRejectsMaxFilesBelowReservedCount(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "toofew.dsk"), 300)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{MaxFiles: 3}); err == nil {
		t.Error("Initialize with MaxFiles=3: want an error, got nil")
	}
}

// TestInitializeMarksReservedSpaceAllocated confirms the reserved system
// area (home block, INDEXF.SYS, BITMAP.SYS, 000000.DIR) is actually marked
// allocated in the storage bitmap, and every reserved header slot in the
// index-file bitmap -- docs/PHASE-02.md subtask 12 step 5 -- by checking
// the raw bits directly (this test is in-package specifically to reach
// them), the same way dismount_test.go's own bitmap-content checks do.
func TestInitializeMarksReservedSpaceAllocated(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "marks.dsk"), 300)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	opts := InitializeOptions{ClusterSize: 1, MaxFiles: 32}
	if err := Initialize(c, opts); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	p, err := resolveInitParams(c.Blocks(), opts)
	if err != nil {
		t.Fatalf("resolveInitParams: %v", err)
	}

	a, err := allocateStructures(p)
	if err != nil {
		t.Fatalf("allocateStructures: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]

	bm, err := OpenBitmap(dev)
	if err != nil {
		t.Fatalf("OpenBitmap: %v", err)
	}

	used := map[uint32]bool{}

	for e := range allocCount {
		if !a.placed[e] {
			continue
		}

		for cl := a.lbn[e] / p.cluster; cl < (a.lbn[e]+a.count[e])/p.cluster && cl < p.volumeSize/p.cluster; cl++ {
			used[cl] = true

			if ondisk.BitmapTest(bm.bits, cl) {
				t.Errorf("cluster %d (allocation table entry %d) reads as free, want allocated", cl, e)
			}
		}
	}

	// Everything else is free: on this small a volume, the space after
	// the fixed structures is what new files get.
	free := 0

	for cl := uint32(0); cl < p.volumeSize/p.cluster; cl++ {
		if !used[cl] {
			if !ondisk.BitmapTest(bm.bits, cl) {
				t.Errorf("cluster %d reads as allocated, but no fixed structure uses it", cl)
			}
			
			free++
		}
	}

	if free == 0 {
		t.Error("no free clusters on the volume")
	}

	ib, err := OpenIndexBitmap(dev)
	if err != nil {
		t.Fatalf("OpenIndexBitmap: %v", err)
	}

	for slot := uint32(0); slot < ondisk.ReservedFileCount; slot++ {
		if !ondisk.BitmapTest(ib.bits, slot) {
			t.Errorf("header slot %d (file number %d, reserved) reads as free, want in-use", slot, slot+1)
		}
	}

	if ondisk.BitmapTest(ib.bits, ondisk.ReservedFileCount) {
		t.Errorf("header slot %d (file number %d, the first non-reserved one) reads as in-use, want free",
			ondisk.ReservedFileCount, ondisk.ReservedFileCount+1)
	}
}

// TestIndexFileGrowsForNewHeaders initializes a volume with only a couple
// of header slots beyond the reserved files, as VMS's INITIALIZE does by
// default (/HEADERS=16), and creates far more files than that: INDEXF.SYS
// must grow to hold their headers (ensureHeaderSlot), and every file must
// still be there after an independent re-mount.
func TestIndexFileGrowsForNewHeaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grow.dsk")

	c, err := diskimage.Create(path, 2000)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	headers := uint32(ondisk.ReservedFileCount + 2)
	if err := Initialize(c, InitializeOptions{Label: "GROW", MaxFiles: 200, Headers: headers}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]
	before := mappedBlocks(dev.IndexFile)

	// Initialize doesn't create the backup copy of INDEXF.SYS's header a
	// VMS volume has; point AlternateIndexLBN at the volume's (unused)
	// last block so the test can check the copy is kept in step.
	const altIndexLBN = 1999
	dev.Home.AlternateIndexLBN = altIndexLBN

	dir, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatalf("OpenDirectory: %v", err)
	}

	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatalf("Bitmap: %v", err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	const files = 40

	for i := range files {
		name := fmt.Sprintf("F%02d.DAT", i)

		f, err := vol.CreateFile(dir, name, ondisk.RecAttr{Format: ondisk.RecordFormatFixed}, bm, ib)
		if err != nil {
			t.Fatalf("CreateFile(%s): %v", name, err)
		}

		if err := f.WriteBlock(1, bytes.Repeat([]byte{byte(i)}, ondisk.BlockSize)); err != nil {
			t.Fatalf("WriteBlock(%s): %v", name, err)
		}

		if err := f.Close(); err != nil {
			t.Fatalf("Close(%s): %v", name, err)
		}
	}

	after := mappedBlocks(dev.IndexFile)
	if after <= before {
		t.Errorf("INDEXF.SYS is still %d blocks after creating %d files", after, files)
	}

	if got := dev.IndexFile.Blocks(); got != after {
		t.Errorf("INDEXF.SYS records %d blocks, but maps %d", got, after)
	}

	if hw, eof := dev.IndexFile.Header.HighWaterMark, dev.IndexFile.Header.RecordAttributes.EndOfFileBlock; hw != after+1 || eof != hw {
		t.Errorf("INDEXF.SYS high-water mark %d and end of file %d, want both %d", hw, eof, after+1)
	}

	alt := make([]byte, ondisk.BlockSize)
	if err := c.ReadBlock(altIndexLBN, alt); err != nil {
		t.Fatalf("ReadBlock(alternate index header): %v", err)
	}

	if !bytes.Equal(alt, dev.IndexFile.Header.Raw()) {
		t.Error("the alternate index file header doesn't match INDEXF.SYS's primary header after the index file grew")
	}

	if err := vol.Dismount(); err != nil {
		t.Fatalf("Dismount: %v", err)
	}

	reopened, err := diskimage.Open(path)
	if err != nil {
		t.Fatalf("diskimage.Open: %v", err)
	}

	defer func() { _ = reopened.Close() }()

	vol2, err := Mount(reopened)
	if err != nil {
		t.Fatalf("Mount (reopened): %v", err)
	}

	dir2, err := vol2.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatalf("OpenDirectory (reopened): %v", err)
	}

	buf := make([]byte, ondisk.BlockSize)

	for i := range files {
		name := fmt.Sprintf("F%02d.DAT", i)

		e, err := dir2.Lookup(name, 0)
		if err != nil {
			t.Fatalf("Lookup(%s): %v", name, err)
		}

		f, err := vol2.OpenFID(e.Fid)
		if err != nil {
			t.Fatalf("OpenFID(%s): %v", name, err)
		}

		if err := f.ReadBlock(1, buf); err != nil || buf[0] != byte(i) || buf[ondisk.BlockSize-1] != byte(i) {
			t.Errorf("%s reads back %#x...%#x, %v; want %#x", name, buf[0], buf[ondisk.BlockSize-1], err, i)
		}
	}
}

// TestIndexFileHeaderFull creates files until INDEXF.SYS has grown more
// times than its own header has room for. VMS 7.1 gives the index file no
// extension header: the file whose slot needs the growth can't be made,
// SS$_HEADERFULL (govax's testdata/err113, round 2's HDRFULL). The index
// file grows in large pieces (indexFileGrowth), so the test first takes
// every other cluster of the volume: the longest free run is then one
// cluster, each growth is one block, and each is a retrieval pointer of its
// own. The failed growth must leave nothing allocated, and an independent
// re-mount must find every file made.
func TestIndexFileHeaderFull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extend.dsk")

	c, err := diskimage.Create(path, 16000)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	headers := uint32(ondisk.ReservedFileCount + 2)
	if err := Initialize(c, InitializeOptions{Label: "EXTEND", MaxFiles: 6000, Headers: headers}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]

	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatalf("Bitmap: %v", err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	// Take every other free cluster, leaving no run longer than one.
	for c := uint32(0); c < bm.totalClusters; c += 2 {
		if ondisk.BitmapTest(bm.bits, c) {
			e := ondisk.Extent{StartLBN: c * bm.clusterSize, Count: bm.clusterSize}
			if err := bm.MarkAllocated(e); err != nil {
				t.Fatalf("MarkAllocated(%v): %v", e, err)
			}
		}
	}

	block := func(i int) []byte {
		b := make([]byte, ondisk.BlockSize)
		b[0], b[1], b[ondisk.BlockSize-1] = byte(i), byte(i>>8), byte(i)

		return b
	}

	// The files have headers but no directory entries: a directory must be
	// contiguous, and the volume has no two free clusters together.
	var fids []ondisk.Fid

	for i := 0; ; i++ {
		name := fmt.Sprintf("F%04d.DAT", i)
		free := bm.FreeClusters()

		f, err := CreateHeader(dev, ib, NewFileHeader{Name: name, Version: 1,
			RecordAttributes: ondisk.RecAttr{Format: ondisk.RecordFormatFixed}})
		if err != nil {
			if !errors.Is(err, ErrHeaderFull) {
				t.Fatalf("CreateHeader(%s): %v, want ErrHeaderFull", name, err)
			}

			if bm.FreeClusters() != free {
				t.Fatalf("the failed growth left %d clusters free, want %d", bm.FreeClusters(), free)
			}

			break
		}

		if i > 1000 {
			t.Fatal("1,000 files made and the index file's header isn't full")
		}

		if err := Extend(f, bm, ib, 1); err != nil {
			t.Fatalf("Extend(%s): %v", name, err)
		}

		if err := c.WriteBlock(f.Extents[0].StartLBN, block(i)); err != nil {
			t.Fatalf("WriteBlock(%s): %v", name, err)
		}

		fids = append(fids, f.Header.Fid)
	}

	if err := bm.Flush(); err != nil {
		t.Fatalf("Bitmap.Flush: %v", err)
	}

	if err := ib.Flush(); err != nil {
		t.Fatalf("IndexBitmap.Flush: %v", err)
	}

	index := dev.IndexFile.Header
	if !index.ExtensionFid.IsZero() {
		t.Fatalf("INDEXF.SYS has an extension header, %v", index.ExtensionFid)
	}

	if index.FileCharacteristics&ondisk.FchContigB == 0 {
		t.Errorf("the grown INDEXF.SYS isn't marked contiguous-best-try: %08x", index.FileCharacteristics)
	}

	if mapped := mappedBlocks(dev.IndexFile); index.RecordAttributes.EndOfFileBlock != mapped+1 {
		t.Errorf("INDEXF.SYS's end of file is block %d, want %d", index.RecordAttributes.EndOfFileBlock, mapped+1)
	}

	if err := vol.Dismount(); err != nil {
		t.Fatalf("Dismount: %v", err)
	}

	reopened, err := diskimage.Open(path)
	if err != nil {
		t.Fatalf("diskimage.Open: %v", err)
	}

	defer func() { _ = reopened.Close() }()

	vol2, err := Mount(reopened)
	if err != nil {
		t.Fatalf("Mount (reopened): %v", err)
	}

	buf := make([]byte, ondisk.BlockSize)

	for i, fid := range fids {
		name := fmt.Sprintf("F%04d.DAT", i)

		f, err := vol2.OpenFID(fid)
		if err != nil {
			t.Fatalf("OpenFID(%s): %v", name, err)
		}

		// The block was written straight to the volume, so the file's
		// high-water mark is 0 and ReadBlock would give zeros: read the block
		// its map names.
		if len(f.Extents) != 1 {
			t.Fatalf("%s maps %v, want one block", name, f.Extents)
		}

		if err := reopened.ReadBlock(f.Extents[0].StartLBN, buf); err != nil || !bytes.Equal(buf, block(i)) {
			t.Fatalf("%s doesn't read back what was written: %v", name, err)
		}
	}
}

// TestIndexFileEndAtLastSlot checks that INDEXF.SYS's end of file moves to
// its whole size when a header goes in the last block it maps, and not
// before, as VMS 7.1's did (noteLastSlot): 22 blocks with 16 headers on an
// RD51, end of file block 17 until the 16th file's header, then 23.
func TestIndexFileEndAtLastSlot(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "rd51.dsk"), 21600)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{Label: "SCR113", Headers: 16}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	eof := func() uint32 { return dev.IndexFile.Header.RecordAttributes.EndOfFileBlock }

	for n := 1; ; n++ {
		f, err := CreateHeader(dev, ib, NewFileHeader{Name: fmt.Sprintf("F%d.DAT", n), Version: 1})
		if err != nil {
			t.Fatalf("CreateHeader: %v", err)
		}

		number := f.Header.Fid.Number()

		switch {
		case number < 16 && eof() != 17:
			t.Fatalf("with file %d made, INDEXF.SYS's end of file is block %d, want 17", number, eof())
		case number == 16:
			if eof() != 23 {
				t.Fatalf("with file 16 made, INDEXF.SYS's end of file is block %d, want 23", eof())
			}

			if mappedBlocks(dev.IndexFile) != 22 {
				t.Fatalf("INDEXF.SYS maps %d blocks, want 22", mappedBlocks(dev.IndexFile))
			}

			return
		}
	}
}

// TestIndexFileGrowsAsVMS makes 3,000 files of a block each on a volume
// like the RD51 VMS 7.1 grew its index file on (govax's testdata/err113,
// the INDEX section: 21,600 blocks, MaxFiles 5,400, /HEADERS=16), and
// checks that INDEXF.SYS grew as VMS's did: each growth one extent, 15% of
// the header slots then left (indexFileGrowth).
func TestIndexFileGrowsAsVMS(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 3,000 files")
	}

	path := filepath.Join(t.TempDir(), "rd51.dsk")

	c, err := diskimage.Create(path, 21600)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{Label: "SCR113", MaxFiles: 5400, Headers: 16}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]
	initial := len(dev.IndexFile.Extents)

	dir, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatalf("OpenDirectory: %v", err)
	}

	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatalf("Bitmap: %v", err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	for i := range 3000 {
		name := fmt.Sprintf("F%d.DAT", i+1)

		f, err := vol.CreateFile(dir, name, ondisk.RecAttr{Format: ondisk.RecordFormatFixed}, bm, ib)
		if err != nil {
			t.Fatalf("CreateFile(%s): %v", name, err)
		}

		if err := f.WriteBlock(1, make([]byte, ondisk.BlockSize)); err != nil {
			t.Fatalf("WriteBlock(%s): %v", name, err)
		}

		if err := f.Close(); err != nil {
			t.Fatalf("Close(%s): %v", name, err)
		}
	}

	var grew []uint32
	for _, e := range dev.IndexFile.Extents[initial:] {
		grew = append(grew, e.Count)
	}

	// VMS's run grew by one block first, on a full volume, and so had 17
	// slots where this volume has 16; the fractions dropped come out the same.
	want := []uint32{807, 686, 583, 496, 421, 358}
	if fmt.Sprint(grew) != fmt.Sprint(want) {
		t.Errorf("INDEXF.SYS grew by %v, want VMS's %v", grew, want)
	}
}

// TestIndexFileGrowthOnAFullVolume: with one free block left, a new file's
// header slot takes it, as VMS 7.1's index file grew by one block on a full
// volume (govax's testdata/err113, the FULL section), where 15% of the slots
// left would be hundreds.
func TestIndexFileGrowthOnAFullVolume(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "full.dsk"), 2000)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{Label: "FULL", MaxFiles: 500, Headers: 16}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	dev := vol.Devices[0]

	bm, err := dev.Bitmap()
	if err != nil {
		t.Fatalf("Bitmap: %v", err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatalf("IndexBitmap: %v", err)
	}

	// Make the index file's mapped slots all used, so the next header needs
	// a new one.
	have := mappedBlocks(dev.IndexFile)
	for n := uint32(1); fileHeaderVBN(dev.Home, n) <= have; n++ {
		_ = ib.MarkAllocated(n)
	}

	// Fill the volume but one block.
	for bm.FreeClusters() > 1 {
		e, err := bm.FindFree(1)
		if err != nil {
			t.Fatalf("FindFree: %v", err)
		}

		if err := bm.MarkAllocated(e); err != nil {
			t.Fatalf("MarkAllocated: %v", err)
		}
	}

	if _, err := CreateHeader(dev, ib, NewFileHeader{Name: "MORE.TXT", Version: 1}); err != nil {
		t.Fatalf("CreateHeader: %v", err)
	}

	if got := mappedBlocks(dev.IndexFile); got != have+1 {
		t.Errorf("INDEXF.SYS maps %d blocks, want %d: one more", got, have+1)
	}

	if free := bm.FreeClusters(); free != 0 {
		t.Errorf("%d clusters still free, want none", free)
	}
}

// TestIndexFileEndWithMoreHeaders: an index file given more than the
// default 16 initial headers ends at its allocation's end, as VMS 7.1's
// did on an RX33 initialized with a cluster of 2, 300 files at most, and
// /HEADERS=60 (govax's testdata/inc202: INDEXF.SYS 70/70).
func TestIndexFileEndWithMoreHeaders(t *testing.T) {
	c, err := diskimage.Create(filepath.Join(t.TempDir(), "rx33.dsk"), 2400)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	defer func() { _ = c.Close() }()

	if err := Initialize(c, InitializeOptions{Label: "INC202", ClusterSize: 2, MaxFiles: 300, Headers: 60}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	ra := vol.Devices[0].IndexFile.Header.RecordAttributes
	if ra.HighestBlock != 70 || ra.EndOfFileBlock != 71 {
		t.Errorf("INDEXF.SYS: highest block %d, end of file block %d; want 70 and 71", ra.HighestBlock, ra.EndOfFileBlock)
	}
}
