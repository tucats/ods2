package volume

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// quotaTestVolume is a freshly initialized, mounted volume of 2,000
// blocks with the cluster size given, its bitmaps, and its MFD.
type quotaTestVolume struct {
	t    *testing.T
	path string
	c    diskimage.WritableContainer
	vol  *Volume
	bm   *Bitmap
	ib   *IndexBitmap
	mfd  *Directory
}

func newQuotaTestVolume(t *testing.T, clusterSize uint16) *quotaTestVolume {
	t.Helper()

	path := filepath.Join(t.TempDir(), "quota.dsk")

	c, err := diskimage.Create(path, 2000)
	if err != nil {
		t.Fatal(err)
	}

	if err := Initialize(c, InitializeOptions{Label: "QUOTA", Owner: ondisk.Uic{Group: 1, Member: 1}, ClusterSize: clusterSize}); err != nil {
		t.Fatal(err)
	}

	tv := &quotaTestVolume{t: t, path: path, c: c}
	tv.mount()

	t.Cleanup(func() { _ = tv.c.Close() })

	return tv
}

// mount mounts the volume.
func (tv *quotaTestVolume) mount() {
	tv.t.Helper()

	vol, err := Mount(tv.c)
	if err != nil {
		tv.t.Fatal(err)
	}

	tv.vol = vol

	if tv.bm, err = vol.Devices[0].Bitmap(); err != nil {
		tv.t.Fatal(err)
	}

	if tv.ib, err = vol.Devices[0].IndexBitmap(); err != nil {
		tv.t.Fatal(err)
	}

	if tv.mfd, err = vol.OpenDirectory(ondisk.MasterFileDirectoryFid); err != nil {
		tv.t.Fatal(err)
	}
}

// remount dismounts the volume (which closes its container), opens it
// again, and mounts it.
func (tv *quotaTestVolume) remount() {
	tv.t.Helper()

	if err := tv.vol.Dismount(); err != nil {
		tv.t.Fatal(err)
	}

	c, err := diskimage.OpenWritable(tv.path)
	if err != nil {
		tv.t.Fatal(err)
	}

	tv.c = c
	tv.mount()
}

// file creates NAME in the MFD owned by owner, with blocks blocks.
func (tv *quotaTestVolume) file(name string, owner ondisk.Uic, blocks uint32) *File {
	tv.t.Helper()

	f, err := tv.vol.CreateFileVersionWith(tv.mfd, name, 0, ondisk.RecAttr{Format: ondisk.RecordFormatFixed, RecordSize: 512},
		&NewFileProfile{Owner: &owner}, tv.bm, tv.ib)
	if err != nil {
		tv.t.Fatal(err)
	}

	if blocks > 0 {
		if err := Extend(f, tv.bm, tv.ib, blocks); err != nil {
			tv.t.Fatal(err)
		}
	}

	if err := f.Close(); err != nil {
		tv.t.Fatal(err)
	}

	return f
}

// block reads virtual block vbn of the file fid from the disk.
func (tv *quotaTestVolume) block(fid ondisk.Fid, vbn uint32) []byte {
	tv.t.Helper()

	f, err := tv.vol.OpenFID(fid)
	if err != nil {
		tv.t.Fatal(err)
	}

	buf := make([]byte, ondisk.BlockSize)
	if err := f.ReadBlock(vbn, buf); err != nil {
		tv.t.Fatal(err)
	}

	return buf
}

var system = ondisk.Uic{Group: 1, Member: 4}

func uic(group, member uint16) ondisk.Uic {
	return ondisk.Uic{Group: group, Member: member}
}

// TestCreateQuotaFileAsVMS holds a new quota file to the one VMS 7.1's
// DISKQUOTA CREATE made (testdata/dq164's DIRECTORY/FULL and DUMP).
func TestCreateQuotaFileAsVMS(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	h := q.File().Header
	ra := h.RecordAttributes

	if ra.Format != ondisk.RecordFormatFixed || ra.RecordSize != 32 || ra.MaxRecordSize != 32 || ra.DefaultExtend != 0 {
		t.Errorf("record attributes = %+v, want fixed 32-byte records, extend 0", ra)
	}

	if ra.HighestBlock != 1 || ra.EndOfFileBlock != 2 || ra.FirstFreeByte != 0 {
		t.Errorf("allocation %d, end of file %d/%d; want 1, 2/0", ra.HighestBlock, ra.EndOfFileBlock, ra.FirstFreeByte)
	}

	if h.FileCharacteristics&ondisk.FchContig == 0 {
		t.Error("the quota file isn't contiguous")
	}

	if h.Owner != system || h.FileProtection != 0xFA00 {
		t.Errorf("owner %v protection %#x; want [1,4] and (S:RWED,O:RWED,G:RE,W:)", h.Owner, h.FileProtection)
	}

	if h.Backlink.Number() != ondisk.MasterFileDirectoryFid.Number() {
		t.Errorf("back link %v, want the MFD", h.Backlink)
	}

	want := make([]byte, ondisk.BlockSize)
	copy(want, []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xe8, 3, 0, 0, 100})

	if got := tv.block(q.Fid(), 1); !bytes.Equal(got, want) {
		t.Errorf("block 1 = % x..., want [0,0] at 1000/100 alone", got[:32])
	}

	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	// A second CREATE finds the file there.
	if _, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection); !errors.Is(err, ErrExists) {
		t.Errorf("second CreateQuotaFile: %v, want ErrExists", err)
	}

	tv.remount()

	q, err = OpenQuotaFile(tv.vol)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = q.Close() }()

	if entries := q.Entries(); len(entries) != 1 || entries[0].Owner != (ondisk.Uic{}) {
		t.Errorf("entries after a remount = %+v, want [0,0]'s", entries)
	}

	if perm, over := q.Defaults(); perm != 1000 || over != 100 {
		t.Errorf("Defaults = %d/%d, want 1000/100", perm, over)
	}
}

func TestOpenQuotaFileMissing(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	if _, err := OpenQuotaFile(tv.vol); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenQuotaFile on a volume without one: %v, want ErrNotFound", err)
	}
}

func TestOpenQuotaFileRefusesOtherFiles(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	f, err := tv.vol.CreateFileVersion(tv.mfd, QuotaFileName, 1, ondisk.RecAttr{Format: ondisk.RecordFormatVariable}, tv.bm, tv.ib)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenQuotaFile(tv.vol); !errors.Is(err, ErrBadQuotaFile) {
		t.Errorf("OpenQuotaFile of a variable-record file: %v, want ErrBadQuotaFile", err)
	}

	// The refused open left no access behind.
	if tv.vol.Accessed(f.Header.Fid) {
		t.Error("the refused file is still accessed")
	}
}

// TestQuotaFileHeldOpen: while open, no one else may write the quota
// file, though anyone may read it.
func TestQuotaFileHeldOpen(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := tv.vol.Access(q.Fid(), AccessMode{Write: true}); !errors.Is(err, ErrAccessConflict) {
		t.Errorf("write access to an open quota file: %v, want ErrAccessConflict", err)
	}

	reader, err := tv.vol.Access(q.Fid(), AccessMode{})
	if err != nil {
		t.Errorf("read access to an open quota file: %v", err)
	} else {
		_ = reader.Deaccess()
	}

	if _, err := OpenQuotaFileFid(tv.vol, q.Fid()); !errors.Is(err, ErrAccessConflict) {
		t.Errorf("opening the quota file twice: %v, want ErrAccessConflict", err)
	}

	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	if tv.vol.Accessed(q.Fid()) {
		t.Error("the quota file is still accessed after Close")
	}
}

// TestQuotaEntries adds, finds, changes, and removes entries, the way
// VMS's quota file did in the probe: a removed entry's record zeroed, and
// the next one added in its slot.
func TestQuotaEntries(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = q.Close() }()

	for _, owner := range []ondisk.Uic{uic(1, 4), uic(0o300, 1), uic(0o300, 2), uic(0o300, 3), ondisk.UicFromValue(0x80010005)} {
		if _, err := q.Add(owner, 200, 50, 0); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := q.Add(uic(0o300, 2), 1, 1, 0); !errors.Is(err, ErrDuplicateQuota) {
		t.Errorf("Add of an owner with an entry: %v, want ErrDuplicateQuota", err)
	}

	// [300,*], one at a time by the context.
	var (
		got     []ondisk.Uic
		context uint32
	)

	for {
		r, next, err := q.Find(QuotaSelector{Owner: uic(0o300, 0), AllMembers: true}, context)
		if errors.Is(err, ErrNoQuotaEntry) {
			// The walk's end leaves the record count, as VMS 7.1's did.
			if next != uint32(len(q.records)) {
				t.Errorf("the walk's end context %d, want %d", next, len(q.records))
			}

			break
		} else if err != nil {
			t.Fatal(err)
		}

		got = append(got, r.Owner)
		context = next
	}

	if len(got) != 3 || got[0] != uic(0o300, 1) || got[2] != uic(0o300, 3) {
		t.Errorf("[300,*] found %v, want [300,1] [300,2] [300,3]", got)
	}

	// [*,*] is every entry, the identifier's too.
	n := 0
	for context = 0; ; n++ {
		_, next, err := q.Find(QuotaSelector{AllMembers: true, AllGroups: true}, context)
		if err != nil {
			break
		}

		context = next
	}

	if n != 6 {
		t.Errorf("[*,*] found %d entries, want 6", n)
	}

	// Modify changes only what it's told.
	r, _, err := q.Modify(QuotaSelector{Owner: uic(0o300, 1)}, 0, QuotaChange{SetOverdraft: true, Overdraft: 7})
	if err != nil || r.PermQuota != 200 || r.Overdraft != 7 || r.Usage != 0 {
		t.Errorf("Modify overdraft: %+v, %v", r, err)
	}

	// Remove [300,2], and the next Add takes its slot (slot 3).
	removed, _, err := q.Remove(QuotaSelector{Owner: uic(0o300, 2)}, 0)
	if err != nil || removed.Owner != uic(0o300, 2) {
		t.Fatalf("Remove: %+v, %v", removed, err)
	}

	if _, ok := q.Lookup(uic(0o300, 2)); ok {
		t.Error("[300,2] still has an entry after Remove")
	}

	if _, err := q.Add(uic(0o300, 4), 10, 1, 0); err != nil {
		t.Fatal(err)
	}

	block := tv.block(q.Fid(), 1)

	slot3, _ := ondisk.DecodeQuotaRecord(block[3*32:])
	if slot3.Owner != uic(0o300, 4) {
		t.Errorf("slot 3 = %+v, want [300,4], in [300,2]'s freed slot", slot3)
	}

	// Usage: a charge, then a credit that stops at 0.
	if r, err := q.AdjustUsage(uic(0o300, 1), 12); err != nil || r.Usage != 12 {
		t.Errorf("AdjustUsage +12: %+v, %v", r, err)
	}

	if r, err := q.AdjustUsage(uic(0o300, 1), -20); err != nil || r.Usage != 0 {
		t.Errorf("AdjustUsage -20 from 12: %+v, %v; want 0", r, err)
	}

	if _, err := q.AdjustUsage(uic(0o777, 1), 1); !errors.Is(err, ErrNoQuotaEntry) {
		t.Errorf("AdjustUsage of an owner with no entry: %v, want ErrNoQuotaEntry", err)
	}

	// Removing [0,0] works, and leaves the defaults 0/0.
	if _, _, err := q.Remove(QuotaSelector{}, 0); err != nil {
		t.Fatal(err)
	}

	if perm, over := q.Defaults(); perm != 0 || over != 0 {
		t.Errorf("Defaults without [0,0] = %d/%d, want 0/0", perm, over)
	}

	// Every change reached the disk: a fresh open reads the same.
	want := q.Entries()

	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := OpenQuotaFile(tv.vol)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = again.Close() }()

	if got := again.Entries(); len(got) != len(want) {
		t.Errorf("reopened: %d entries, want %d", len(got), len(want))
	} else {
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("reopened entry %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	}
}

// TestQuotaFileGrows: the 17th entry adds a block, the file staying one
// extent, as VMS's did (allocation 2, end of file block 3).
func TestQuotaFileGrows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cluster  uint16
		occupied bool // a file takes the cluster after the quota file's
	}{
		{"in place", 1, false},
		{"moved", 1, true},
		{"within the cluster", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tv := newQuotaTestVolume(t, tc.cluster)

			q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = q.Close() }()

			before, _ := q.File().Header.RetrievalPointers()

			if tc.occupied {
				tv.file("NEIGHBOUR.DAT", system, 1)

			}

			for member := uint16(1); member <= 16; member++ {
				if _, err := q.Add(uic(0o500, member), 5, 1, uint32(member)); err != nil {
					t.Fatal(err)
				}
			}

			h := q.File().Header
			ra := h.RecordAttributes
			cluster := uint32(tc.cluster)
			wantAlloc := (2 + cluster - 1) / cluster * cluster

			if ra.HighestBlock != wantAlloc || ra.EndOfFileBlock != 3 || ra.FirstFreeByte != 0 {
				t.Errorf("allocation %d, end of file %d/%d; want %d, 3/0", ra.HighestBlock, ra.EndOfFileBlock, ra.FirstFreeByte, wantAlloc)
			}

			extents, _ := h.RetrievalPointers()
			if len(extents) != 1 {
				t.Fatalf("extents = %v, want one", extents)
			}

			moved := extents[0].StartLBN != before[0].StartLBN
			if moved != tc.occupied {
				t.Errorf("moved = %v (from LBN %d to %d), want %v", moved, before[0].StartLBN, extents[0].StartLBN, tc.occupied)
			}

			// What's on the disk, through a fresh open after a remount.
			if err := q.Close(); err != nil {
				t.Fatal(err)
			}

			tv.remount()

			if q, err = OpenQuotaFile(tv.vol); err != nil {
				t.Fatal(err)
			}

			entries := q.Entries()
			if len(entries) != 17 || entries[16].Owner != uic(0o500, 16) || entries[16].Usage != 16 {
				t.Errorf("after a remount: %d entries, the last %+v", len(entries), entries[len(entries)-1])
			}

			if tc.occupied {
				// The old block went back to the free pool.
				if !tv.bm.runFree(before[0].StartLBN/cluster, 1) {
					t.Error("the quota file's old block is still allocated")
				}
			}

			// Removing an entry frees its slot but doesn't shrink the file;
			// the next entry takes it, ahead of the second block's free
			// slots.
			if _, _, err := q.Remove(QuotaSelector{Owner: uic(0o500, 3)}, 0); err != nil {
				t.Fatal(err)
			}

			if _, err := q.Add(uic(0o600, 1), 1, 1, 0); err != nil {
				t.Fatal(err)
			}

			block := tv.block(q.Fid(), 1)
			if r, _ := ondisk.DecodeQuotaRecord(block[3*32:]); r.Owner != uic(0o600, 1) {
				t.Errorf("slot 3 = %+v, want [600,1]", r)
			}

			if q.File().Header.RecordAttributes.EndOfFileBlock != 3 {
				t.Error("the file changed size")
			}
		})
	}
}

// TestQuotaFileFromVMS opens VMS 7.1's two-block quota file (the probe's
// third pass): its entries, and a new one in its first free slot.
func TestQuotaFileFromVMS(t *testing.T) {
	vms, err := os.ReadFile("../testdata/quota/quota-pass3.bin")
	if err != nil {
		t.Fatal(err)
	}

	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	for member := uint16(1); member <= 16; member++ {
		if _, err := q.Add(uic(0o500, member), 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}

	fid := q.Fid()
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	// VMS's bytes in place of govax's.
	f, err := tv.vol.OpenFID(fid)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	for vbn := uint32(1); vbn <= 2; vbn++ {
		if err := f.WriteBlock(vbn, vms[(vbn-1)*512:vbn*512]); err != nil {
			t.Fatal(err)
		}
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if q, err = OpenQuotaFile(tv.vol); err != nil {
		t.Fatal(err)
	}

	defer func() { _ = q.Close() }()

	entries := q.Entries()
	if len(entries) != 12 {
		t.Errorf("%d entries, want 12", len(entries))
	}

	if r, ok := q.Lookup(uic(0o710, 1)); !ok || r.Usage != 30 || r.PermQuota != 10 || r.Overdraft != 20 {
		t.Errorf("[710,1] = %+v, %v; want 30 used of 10, overdraft 20", r, ok)
	}

	if r, ok := q.Lookup(ondisk.UicFromValue(0x80010005)); !ok || r.PermQuota != 44 {
		t.Errorf("the identifier's entry = %+v, %v", r, ok)
	}

	// The first free slot is 11, in the first block.
	if _, err := q.Add(uic(0o720, 1), 1, 1, 0); err != nil {
		t.Fatal(err)
	}

	got := append(tv.block(fid, 1), tv.block(fid, 2)...)
	if r, _ := ondisk.DecodeQuotaRecord(got[11*32:]); r.Owner != uic(0o720, 1) {
		t.Errorf("slot 11 = %+v, want [720,1]", r)
	}

	// Nothing else changed.
	copy(got[11*32:12*32], vms[11*32:12*32])
	if !bytes.Equal(got, vms) {
		t.Error("the file's other records changed")
	}
}

// TestRebuild recounts usage from the headers as VMS's REBUILD does: a
// file's blocks and one per header, to its owner; files 1 to 3 charged
// to no one; owners without entries added in file number order with
// [0,0]'s quotas.
func TestRebuild(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = q.Close() }()

	user := uic(0o200, 0o201)
	other := uic(0o300, 1)
	idle := uic(0o400, 1)

	if _, _, err := q.Modify(QuotaSelector{}, 0, QuotaChange{SetPermQuota: true, PermQuota: 500, SetOverdraft: true, Overdraft: 50}); err != nil {
		t.Fatal(err)
	}

	if _, err := q.Add(idle, 10, 1, 99); err != nil {
		t.Fatal(err)
	}

	tv.file("A.DAT", user, 10) // 11
	tv.file("B.DAT", user, 0)  // 1
	tv.file("C.DAT", other, 100)

	// A file of two headers: its blocks fragmented until its map spills
	// into an extension header.
	frag := tv.file("FRAG.DAT", user, 0)

	if err := frag.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	for frag.Header.ExtensionFid.IsZero() {
		if err := Extend(frag, tv.bm, tv.ib, 1); err != nil {
			t.Fatal(err)
		}

		fragment(t, tv.bm)
	}

	if err := frag.Close(); err != nil {
		t.Fatal(err)
	}

	added, err := q.Rebuild()
	if err != nil {
		t.Fatal(err)
	}

	usage, err := CountOwnerUsage(tv.vol.Devices[0])
	if err != nil {
		t.Fatal(err)
	}

	byOwner := map[ondisk.Uic]uint32{}
	for _, u := range usage {
		byOwner[u.Owner] = u.Blocks
	}

	wantUser := 11 + 1 + frag.Blocks() + 2
	if byOwner[user] != wantUser || byOwner[other] != 101 {
		t.Errorf("counted %v: %d, %v: %d; want %d and 101", user, byOwner[user], other, byOwner[other], wantUser)
	}

	// The volume's owner [1,1] has the reserved files 4 on, and [1,4]
	// the quota file: 1 block and its header.
	volumeOwner := uic(1, 1)

	if byOwner[system] != 2 {
		t.Errorf("[1,4] (the quota file's owner) counted %d, want 2", byOwner[system])
	}

	// Files 4 on of the reserved files: what they hold, plus a header
	// each. Files 1 to 3 aren't counted.
	var wantReserved uint32

	for n := uint32(4); n <= uint32(tv.vol.Devices[0].Home.ReservedFiles); n++ {
		f, err := tv.vol.OpenFID(ondisk.Fid{Num: uint16(n), Seq: uint16(n)})
		if err != nil {
			t.Fatal(err)
		}

		wantReserved += f.Blocks() + 1
	}

	if byOwner[volumeOwner] != wantReserved {
		t.Errorf("[1,1] counted %d, want %d (files 4 on of the reserved files)", byOwner[volumeOwner], wantReserved)
	}

	// The entries: the volume owner (the reserved files), the quota
	// file's owner, the user, and the other added, in file number order,
	// with [0,0]'s quotas.
	if len(added) != 4 || added[0].Owner != volumeOwner || added[1].Owner != system || added[2].Owner != user || added[3].Owner != other {
		t.Fatalf("added %+v, want [1,1], [1,4], [200,201], [300,1]", added)
	}

	for _, r := range added {
		if r.PermQuota != 500 || r.Overdraft != 50 || r.Usage != byOwner[r.Owner] {
			t.Errorf("added %+v, want 500/50 and the usage counted", r)
		}
	}

	if r, _ := q.Lookup(idle); r.Usage != 0 || r.PermQuota != 10 {
		t.Errorf("an owner with no files = %+v, want usage 0, its quota kept", r)
	}

	if r, _ := q.Lookup(system); r.Usage != 2 {
		t.Errorf("[1,4] = %+v, want usage 2", r)
	}
}

func TestExtensionHeaderKeepsOwner(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)
	user := uic(0o200, 0o201)
	f := tv.file("FRAG.DAT", user, 0)

	if err := f.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	for f.Header.ExtensionFid.IsZero() {
		if err := Extend(f, tv.bm, tv.ib, 1); err != nil {
			t.Fatal(err)
		}

		fragment(t, tv.bm)
	}

	seg, err := readFileHeaderViaIndex(f.Device, f.Device.IndexFile.Extents, f.Header.ExtensionFid)
	if err != nil {
		t.Fatal(err)
	}

	if seg.Owner != user || seg.FileProtection != f.Header.FileProtection {
		t.Errorf("extension header owner %v protection %#x; want the file's, %v %#x", seg.Owner, seg.FileProtection, user, f.Header.FileProtection)
	}
}

// TestOpenQuotaFileForgedEndOfFile: a quota file whose end of file claims 4
// billion blocks is read for the blocks its map holds, not given room for 64
// billion records (SECURITY.md in govax, S2-7).
func TestOpenQuotaFileForgedEndOfFile(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)

	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	fid := q.Fid()
	mapped := mappedBlocks(q.File())

	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	f, err := tv.vol.OpenFID(fid)
	if err != nil {
		t.Fatal(err)
	}

	err = UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) {
		h.RecordAttributes.EndOfFileBlock = 0xFFFFFF00
	})
	if err != nil {
		t.Fatal(err)
	}

	q, err = OpenQuotaFileFid(tv.vol, fid)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = q.Close() }()

	if got, most := cap(q.records), int(mapped)*ondisk.QuotaRecordsPerBlock; got > most {
		t.Errorf("room for %d records in a file of %d blocks", got, mapped)
	}
}
