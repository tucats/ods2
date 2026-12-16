package volume

import (
	"errors"
	"fmt"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// This file is a volume's quota file, [000000]QUOTA.SYS;1: disk quotas.
//
// # What a disk quota is
//
// A VMS volume may limit how many blocks each owner's files take. The
// limits live in the quota file, one 32-byte record per owner (UIC or
// rights identifier; ondisk.QuotaRecord has the layout): the blocks the
// owner has now (its usage), its permanent quota, and an overdraft, a
// margin past the quota that a file already open may grow into. An owner
// is charged for every block allocated to its files and one block more
// for each file header, so an empty file costs 1 (VMS 7.1, govax's
// testdata/dq164).
//
// [0,0]'s entry owns nothing. Its quotas are the defaults a new entry
// gets when none are given (Defaults).
//
// # What this file does
//
// QuotaFile is a volume's quota file, open: the operations VMS's file
// system offers through IO$_ACPCONTROL (the I/O User's Reference Manual,
// 1.6.8.4) and SYSMAN's DISKQUOTA commands are built on: add an entry
// (Add), examine one or each that a wildcard matches (Find), change them
// (Modify), remove them (Remove), change an owner's usage (AdjustUsage),
// and recount every owner's usage from the file headers (Rebuild,
// CountOwnerUsage). CreateQuotaFile makes a volume's quota file.
//
// Whether quotas are on for a mounted volume, who may do what, and when
// an allocation is refused are the caller's (govax's RMS): this package
// keeps the file, as it keeps directories, and knows nothing of
// processes.
//
// # Written through
//
// Each change is written to the disk before the operation returns: the
// block holding the record, and the header too when the file grew. A
// QuotaFile also keeps every record in memory, read when it is opened;
// it holds the file accessed for write, denying others write access, so
// nothing else can change the file meanwhile (VMS holds an enabled quota
// file open itself, and refuses another writer).

// QuotaFileName is the quota file's name. It is always version 1, in the
// master file directory of the volume (relative volume 1 of a set).
const QuotaFileName = "QUOTA.SYS"

// QuotaFileProtection is the protection VMS gives a quota file it
// creates, (S:RWED,O:RWED,G:RE,W:): a set bit denies, world denied
// everything and group write and delete.
const QuotaFileProtection uint16 = 0xFA00

// reservedChargeFiles is how many of the reserved files, from file 1,
// a rebuild skips: INDEXF.SYS, BITMAP.SYS, and BADBLK.SYS are charged to
// no one (VMS 7.1's DISKQUOTA REBUILD gave BITMAP.SYS's and BADBLK.SYS's
// owners no entry); every other file, the volume's other reserved files
// and the quota file itself included, is charged to its owner.
const reservedChargeFiles = 3

var (
	// ErrBadQuotaFile is a file that can't be a quota file: not fixed
	// 32-byte records, or not a whole number of blocks of them (VMS's
	// SS$_BADQFILE).
	ErrBadQuotaFile = errors.New("invalid quota file")

	// ErrDuplicateQuota is an Add for an owner that has an entry already
	// (SS$_DUPDSKQUOTA).
	ErrDuplicateQuota = errors.New("duplicate disk quota entry")

	// ErrNoQuotaEntry is an owner with no entry, or no more entries a
	// selector matches (SS$_NODISKQUOTA).
	ErrNoQuotaEntry = errors.New("no disk quota entry")
)

// QuotaFile is a volume's quota file, open and accessed for write.
type QuotaFile struct {
	vol    *Volume
	access *Access

	// records is every slot of the file, free ones included, through its
	// end of file: slot n is record n%16 of virtual block n/16+1.
	records []ondisk.QuotaRecord
}

// QuotaSelector picks quota entries: Owner's, or with AllMembers every
// member of Owner's group ([g,*]), with AllGroups too every entry ([*,*],
// identifiers' included). These are IO$_ACPCONTROL's FIB$V_ALL_MEM and
// FIB$V_ALL_GRP. AllGroups without AllMembers is every group's member
// Owner.Member.
type QuotaSelector struct {
	Owner      ondisk.Uic
	AllMembers bool
	AllGroups  bool
}

// matches reports whether s picks owner.
func (s QuotaSelector) matches(owner ondisk.Uic) bool {
	return (s.AllGroups || owner.Group == s.Owner.Group) &&
		(s.AllMembers || owner.Member == s.Owner.Member)
}

// QuotaChange is what Modify changes in each entry it picks: the
// permanent quota, the overdraft, and the usage, each only if its Set
// flag is (FIB$V_MOD_PERM, MOD_OVER, MOD_USE).
type QuotaChange struct {
	SetPermQuota bool
	PermQuota    uint32

	SetOverdraft bool
	Overdraft    uint32

	SetUsage bool
	Usage    uint32
}

// CreateQuotaFile makes the volume's quota file, [000000]QUOTA.SYS;1, as
// VMS's DISKQUOTA CREATE does, and opens it. The file is sequential,
// fixed 32-byte records, contiguous, one cluster allocated, no extension
// size, owned by owner with the protection given, and holds one entry,
// [0,0] with the defaults VMS gives it (ondisk.DefaultPermQuota and
// DefaultOverdraft); its end of file is the end of its first block, so
// the block's other fifteen records are free slots. A volume that has
// the file already is an error wrapping ErrExists (SS$_DUPFILENAME).
//
// The new file is charged to no one here: charging is the caller's.
func CreateQuotaFile(vol *Volume, owner ondisk.Uic, protection uint16) (*QuotaFile, error) {
	fail := func(err error) (*QuotaFile, error) {
		return nil, fmt.Errorf("volume: creating the quota file: %w", err)
	}

	dev, err := vol.deviceByRvn(1)
	if err != nil {
		return fail(err)
	}

	bm, err := dev.Bitmap()
	if err != nil {
		return fail(err)
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		return fail(err)
	}

	mfd, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		return fail(err)
	}

	recAttr := ondisk.RecAttr{
		Format:        ondisk.RecordFormatFixed,
		RecordSize:    ondisk.QuotaRecordSize,
		MaxRecordSize: ondisk.QuotaRecordSize,
	}

	f, err := vol.CreateFileVersionWith(mfd, QuotaFileName, 1, recAttr,
		&NewFileProfile{Owner: &owner, Protection: &protection}, bm, ib)
	if err != nil {
		return fail(err)
	}

	// One cluster, in one run (a single cluster always is), so the file
	// is contiguous as VMS's is.
	if err := Extend(f, bm, ib, 1); err != nil {
		return fail(err)
	}

	if err := UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) {
		h.FileCharacteristics |= ondisk.FchContig
	}); err != nil {
		return fail(err)
	}

	block := make([]byte, ondisk.BlockSize)
	copy(block, ondisk.EncodeQuotaRecord(ondisk.QuotaRecord{
		Flags:     ondisk.QuotaActive,
		PermQuota: ondisk.DefaultPermQuota,
		Overdraft: ondisk.DefaultOverdraft,
	}))

	if err := f.WriteBlock(1, block); err != nil {
		return fail(err)
	}

	if err := f.Close(); err != nil {
		return fail(err)
	}

	if err := bm.Flush(); err != nil {
		return fail(err)
	}

	if err := ib.Flush(); err != nil {
		return fail(err)
	}

	return OpenQuotaFileFid(vol, f.Header.Fid)
}

// OpenQuotaFile opens the volume's quota file, found by name in the
// master file directory. A volume without one is an error wrapping
// ErrNotFound (SS$_NOSUCHFILE).
func OpenQuotaFile(vol *Volume) (*QuotaFile, error) {
	mfd, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
	if err != nil {
		return nil, fmt.Errorf("volume: opening the quota file: %w", err)
	}

	entry, err := mfd.Lookup(QuotaFileName, 1)
	if err != nil {
		return nil, fmt.Errorf("volume: opening the quota file: %w", err)
	}

	return OpenQuotaFileFid(vol, entry.Fid)
}

// OpenQuotaFileFid opens the file fid as the volume's quota file, as
// IO$_ACPCONTROL's enable does for a file named by its ID. The file is
// accessed for write, others denied write, until Close; one another
// accessor writes is an error wrapping ErrAccessConflict. A file that
// isn't fixed 32-byte records is an error wrapping ErrBadQuotaFile.
func OpenQuotaFileFid(vol *Volume, fid ondisk.Fid) (*QuotaFile, error) {
	a, err := vol.Access(fid, AccessMode{Write: true, NoWrite: true})
	if err != nil {
		return nil, fmt.Errorf("volume: opening the quota file: %w", err)
	}

	q := &QuotaFile{vol: vol, access: a}

	if err := q.load(); err != nil {
		_ = a.Deaccess()

		return nil, fmt.Errorf("volume: opening the quota file %v: %w", fid, err)
	}

	return q, nil
}

// load reads every record through the end of file.
func (q *QuotaFile) load() error {
	f := q.access.File
	attr := f.Header.RecordAttributes

	if attr.Format != ondisk.RecordFormatFixed || attr.RecordSize != ondisk.QuotaRecordSize {
		return fmt.Errorf("%w: records are not fixed %d bytes", ErrBadQuotaFile, ondisk.QuotaRecordSize)
	}

	if attr.FirstFreeByte != 0 {
		return fmt.Errorf("%w: the end of file is not at a block's end", ErrBadQuotaFile)
	}

	// The end of file is the header's, which a damaged or forged volume can
	// set to 4 billion blocks: room for 64 billion records. The records are
	// read only from the blocks the file's map holds.
	used := min(f.UsedBlocks(), mappedBlocks(f))
	buf := make([]byte, ondisk.BlockSize)
	q.records = make([]ondisk.QuotaRecord, 0, used*ondisk.QuotaRecordsPerBlock)

	for vbn := uint32(1); vbn <= used; vbn++ {
		if err := f.ReadBlock(vbn, buf); err != nil {
			return err
		}

		records, err := ondisk.DecodeQuotaBlock(buf)
		if err != nil {
			return err
		}

		q.records = append(q.records, records...)
	}

	return nil
}

// Close ends the quota file's access. Closing again does nothing.
func (q *QuotaFile) Close() error {
	return q.access.Deaccess()
}

// Fid is the quota file's file ID.
func (q *QuotaFile) Fid() ondisk.Fid {
	return q.access.File.Header.Fid
}

// File is the quota file's shared, open File: its header (owner,
// protection) for the caller's access checks.
func (q *QuotaFile) File() *File {
	return q.access.File
}

// Entries is every entry in use, in the file's order.
func (q *QuotaFile) Entries() []ondisk.QuotaRecord {
	var entries []ondisk.QuotaRecord

	for _, r := range q.records {
		if r.Active() {
			entries = append(entries, r)
		}
	}

	return entries
}

// Lookup is owner's entry, if it has one.
func (q *QuotaFile) Lookup(owner ondisk.Uic) (ondisk.QuotaRecord, bool) {
	if slot := q.slotOf(owner); slot >= 0 {
		return q.records[slot], true
	}

	return ondisk.QuotaRecord{}, false
}

// slotOf is the slot of owner's entry, or -1.
func (q *QuotaFile) slotOf(owner ondisk.Uic) int {
	for i, r := range q.records {
		if r.Active() && r.Owner == owner {
			return i
		}
	}

	return -1
}

// Defaults are the quotas a new entry gets when none are given: [0,0]'s,
// or none (0 and 0) if [0,0] has no entry (VMS 7.1 gave an entry added
// after [0,0]'s was removed 0/0).
func (q *QuotaFile) Defaults() (permQuota, overdraft uint32) {
	r, ok := q.Lookup(ondisk.Uic{})
	if !ok {
		return 0, 0
	}

	return r.PermQuota, r.Overdraft
}

// Add adds an entry for owner with the quotas given and the usage, in
// the first free slot, growing the file by a block if it has none (the
// new block's other records free). An owner with an entry already is an
// error wrapping ErrDuplicateQuota. It returns the entry written.
func (q *QuotaFile) Add(owner ondisk.Uic, permQuota, overdraft, usage uint32) (ondisk.QuotaRecord, error) {
	if q.slotOf(owner) >= 0 {
		return ondisk.QuotaRecord{}, fmt.Errorf("volume: adding the quota entry for %v: %w", owner, ErrDuplicateQuota)
	}

	r := ondisk.QuotaRecord{
		Flags:     ondisk.QuotaActive,
		Owner:     owner,
		Usage:     usage,
		PermQuota: permQuota,
		Overdraft: overdraft,
	}

	slot := -1

	for i, existing := range q.records {
		if !existing.Active() {
			slot = i
			break
		}
	}

	if slot < 0 {
		if err := q.grow(); err != nil {
			return ondisk.QuotaRecord{}, fmt.Errorf("volume: adding the quota entry for %v: %w", owner, err)
		}

		slot = len(q.records) - ondisk.QuotaRecordsPerBlock
	}

	q.records[slot] = r

	if err := q.writeSlot(slot); err != nil {
		return ondisk.QuotaRecord{}, fmt.Errorf("volume: adding the quota entry for %v: %w", owner, err)
	}

	return r, nil
}

// Find is the first entry sel picks at or after slot context (0 to
// start), and the context that goes on past it: IO$_ACPCONTROL's examine,
// FIB$L_WCC being the context. No entry left is an error wrapping
// ErrNoQuotaEntry, the context then the file's number of records (every
// one looked at).
//
// The context is the entry's record number, counting from 1 (its slot
// plus one), as VMS 7.1's FIB$L_WCC was: a walk of a file whose sixth to
// eighth records matched gave 6, 7, and 8, then 16, a block's records,
// with SS$_NODISKQUOTA.
func (q *QuotaFile) Find(sel QuotaSelector, context uint32) (ondisk.QuotaRecord, uint32, error) {
	slot, err := q.find(sel, context)
	if err != nil {
		return ondisk.QuotaRecord{}, q.endContext(context), err
	}

	return q.records[slot], uint32(slot) + 1, nil
}

// find is the slot of the first entry sel picks at or after context.
func (q *QuotaFile) find(sel QuotaSelector, context uint32) (int, error) {
	for i := int(context); i < len(q.records); i++ {
		if r := q.records[i]; r.Active() && sel.matches(r.Owner) {
			return i, nil
		}
	}

	return 0, fmt.Errorf("volume: quota entry %v: %w", sel.Owner, ErrNoQuotaEntry)
}

// endContext is the context a search from context that found nothing
// leaves: the number of records, every one looked at, or context itself
// if it was past them already.
func (q *QuotaFile) endContext(context uint32) uint32 {
	return max(context, uint32(len(q.records)))
}

// Modify changes the first entry sel picks at or after context as change
// says, and returns it changed with the context past it, as Find (and
// Find's context when there is none).
func (q *QuotaFile) Modify(sel QuotaSelector, context uint32, change QuotaChange) (ondisk.QuotaRecord, uint32, error) {
	slot, err := q.find(sel, context)
	if err != nil {
		return ondisk.QuotaRecord{}, q.endContext(context), err
	}

	r := &q.records[slot]

	if change.SetPermQuota {
		r.PermQuota = change.PermQuota
	}

	if change.SetOverdraft {
		r.Overdraft = change.Overdraft
	}

	if change.SetUsage {
		r.Usage = change.Usage
	}

	if err := q.writeSlot(slot); err != nil {
		return ondisk.QuotaRecord{}, context, fmt.Errorf("volume: changing the quota entry for %v: %w", r.Owner, err)
	}

	return *r, uint32(slot) + 1, nil
}

// Remove frees the first entry sel picks at or after context, zeroing its
// whole record as VMS does, and returns the entry as it was, with the
// context past it, as Find (and Find's context when there is none). The
// file never shrinks. [0,0]'s entry may be
// removed (VMS 7.1's could, though the manual says not).
func (q *QuotaFile) Remove(sel QuotaSelector, context uint32) (ondisk.QuotaRecord, uint32, error) {
	slot, err := q.find(sel, context)
	if err != nil {
		return ondisk.QuotaRecord{}, q.endContext(context), err
	}

	removed := q.records[slot]
	q.records[slot] = ondisk.QuotaRecord{}

	if err := q.writeSlot(slot); err != nil {
		return ondisk.QuotaRecord{}, context, fmt.Errorf("volume: removing the quota entry for %v: %w", removed.Owner, err)
	}

	return removed, uint32(slot) + 1, nil
}

// AdjustUsage adds delta blocks (a charge if positive, a credit if
// negative) to owner's usage and returns the entry. A credit stops at 0,
// as VMS's does: an owner credited more than it was charged has 0. An
// owner with no entry is an error wrapping ErrNoQuotaEntry. AdjustUsage
// checks no limit; whether a charge is allowed is the caller's.
func (q *QuotaFile) AdjustUsage(owner ondisk.Uic, delta int64) (ondisk.QuotaRecord, error) {
	slot := q.slotOf(owner)
	if slot < 0 {
		return ondisk.QuotaRecord{}, fmt.Errorf("volume: quota entry %v: %w", owner, ErrNoQuotaEntry)
	}

	if delta == 0 {
		return q.records[slot], nil
	}

	r := &q.records[slot]
	r.Usage = uint32(min(max(int64(r.Usage)+delta, 0), int64(^uint32(0))))

	if err := q.writeSlot(slot); err != nil {
		return ondisk.QuotaRecord{}, fmt.Errorf("volume: charging %v: %w", owner, err)
	}

	return *r, nil
}

// Rebuild recounts every owner's usage from the volume's file headers
// (CountOwnerUsage), as DISKQUOTA REBUILD does: each entry's usage
// becomes what its owner's files take (0 for an owner with none), and an
// owner with files but no entry gets one, with the defaults (Defaults),
// in the order its first file comes in the index file. It returns the
// entries added.
func (q *QuotaFile) Rebuild() ([]ondisk.QuotaRecord, error) {
	dev, err := q.vol.deviceByRvn(1)
	if err != nil {
		return nil, fmt.Errorf("volume: rebuilding the quota file: %w", err)
	}

	usage, err := CountOwnerUsage(dev)
	if err != nil {
		return nil, fmt.Errorf("volume: rebuilding the quota file: %w", err)
	}

	counted := make(map[ondisk.Uic]uint32, len(usage))
	for _, u := range usage {
		counted[u.Owner] = u.Blocks
	}

	for slot, r := range q.records {
		if !r.Active() || r.Usage == counted[r.Owner] {
			continue
		}

		q.records[slot].Usage = counted[r.Owner]

		if err := q.writeSlot(slot); err != nil {
			return nil, fmt.Errorf("volume: rebuilding the quota file: %w", err)
		}
	}

	permQuota, overdraft := q.Defaults()

	var added []ondisk.QuotaRecord

	for _, u := range usage {
		if q.slotOf(u.Owner) >= 0 {
			continue
		}

		r, err := q.Add(u.Owner, permQuota, overdraft, u.Blocks)
		if err != nil {
			return added, fmt.Errorf("volume: rebuilding the quota file: %w", err)
		}

		added = append(added, r)
	}

	return added, nil
}

// writeSlot writes the block holding slot's record.
func (q *QuotaFile) writeSlot(slot int) error {
	first := slot / ondisk.QuotaRecordsPerBlock * ondisk.QuotaRecordsPerBlock
	block := make([]byte, 0, ondisk.BlockSize)

	for _, r := range q.records[first : first+ondisk.QuotaRecordsPerBlock] {
		block = append(block, ondisk.EncodeQuotaRecord(r)...)
	}

	return q.access.File.WriteBlock(uint32(first/ondisk.QuotaRecordsPerBlock)+1, block)
}

// grow adds a block of free slots to the file: its end of file moves on
// a block, within the allocation if the file has a block to spare (a
// volume with clusters of more than one block), and otherwise after the
// file is extended by a cluster, still contiguous (VMS 7.1's quota file
// grew so, from one block to two). The new block is written zero, and
// the header, with the new end of file, before grow returns.
func (q *QuotaFile) grow() error {
	f := q.access.File
	used := f.UsedBlocks()

	if used+1 > f.Blocks() {
		if err := extendContiguous(f, 1); err != nil {
			return err
		}
	}

	q.records = append(q.records, make([]ondisk.QuotaRecord, ondisk.QuotaRecordsPerBlock)...)

	if err := f.WriteBlock(used+1, make([]byte, ondisk.BlockSize)); err != nil {
		return err
	}

	f.SetEndOfFile(used+2, 0)

	return f.WriteAttributes()
}

// extendContiguous grows f, a file of one extent, by at least blocks
// blocks (whole clusters) and keeps it one extent: into the clusters
// right after it if they are free, or else by moving the file to a free
// run long enough for all of it, its blocks copied and the old ones
// freed (as a directory is moved, Directory.relocate). The new blocks are
// written zero. A file of several extents is extended as Extend does.
func extendContiguous(f *File, blocks uint32) error {
	dev := f.Device

	container, ok := dev.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("extending file %v: device is not open for write", f.Header.Fid)
	}

	bm, err := dev.Bitmap()
	if err != nil {
		return err
	}

	ib, err := dev.IndexBitmap()
	if err != nil {
		return err
	}

	old, err := f.Header.RetrievalPointers()
	if err != nil {
		return err
	}

	if len(old) != 1 || !f.Header.ExtensionFid.IsZero() {
		return Extend(f, bm, ib, blocks)
	}

	cluster := bm.clusterSize
	grow := (blocks + cluster - 1) / cluster * cluster
	current := old[0]
	next := current.StartLBN + current.Count

	// Charged to the file's owner, as any file's growth, and never
	// refused (quotacharge.go): the quota file must take its entries.
	_, _ = dev.charge(QuotaCharge{Kind: ChargeForced, Owner: f.Header.Owner, Blocks: grow, Requester: f.Requester, File: f})

	var (
		extent ondisk.Extent
		moved  bool
	)

	if next%cluster == 0 && bm.runFree(next/cluster, grow/cluster) {
		addition := ondisk.Extent{StartLBN: next, Count: grow}
		if err := bm.MarkAllocated(addition); err != nil {
			return err
		}

		extent = ondisk.Extent{StartLBN: current.StartLBN, Count: current.Count + grow}
	} else {
		extent, err = bm.FindFree((current.Count + grow) / cluster)
		if err != nil {
			return fmt.Errorf("extending file %v: %w", f.Header.Fid, err)
		}

		if err := bm.MarkAllocated(extent); err != nil {
			return err
		}

		buf := make([]byte, ondisk.BlockSize)

		for i := uint32(0); i < current.Count; i++ {
			if err := container.ReadBlock(current.StartLBN+i, buf); err != nil {
				return err
			}

			if err := container.WriteBlock(extent.StartLBN+i, buf); err != nil {
				return err
			}
		}

		moved = true
	}

	zero := make([]byte, ondisk.BlockSize)
	for lbn := extent.StartLBN + extent.Count - grow; lbn < extent.StartLBN+extent.Count; lbn++ {
		if err := container.WriteBlock(lbn, zero); err != nil {
			return err
		}
	}

	// The new space is recorded as allocated before the header maps it,
	// as Extend does.
	if err := bm.Flush(); err != nil {
		return err
	}

	areas, err := existingAreas(f.Header)
	if err != nil {
		return err
	}

	if areas.MapBytes, err = ondisk.EncodeRetrievalPointers([]ondisk.Extent{extent}); err != nil {
		return err
	}

	h := f.Header
	h.RecordAttributes.HighestBlock = extent.Count

	decoded, err := writeHeader(dev, container, h.Fid.Number(), h, areas)
	if err != nil {
		return err
	}

	f.Header = decoded
	f.Extents = []ExtentLocation{{Extent: extent, Rvn: dev.Rvn}}

	if moved {
		if err := bm.MarkFree(current); err != nil {
			return err
		}

		if err := bm.Flush(); err != nil {
			return err
		}
	}

	return nil
}

// runFree reports whether the count clusters from first are all on the
// volume and free.
func (bm *Bitmap) runFree(first, count uint32) bool {
	if first+count > bm.totalClusters {
		return false
	}

	for c := first; c < first+count; c++ {
		if !ondisk.BitmapTest(bm.bits, c) { // a set bit is a free cluster
			return false
		}
	}

	return true
}

// OwnerUsage is the blocks one owner's files take on a volume.
type OwnerUsage struct {
	Owner  ondisk.Uic
	Blocks uint32
}

// CountOwnerUsage counts what each owner's files take on dev, as VMS
// charges them: each file's allocated blocks, and one block for each of
// its headers (its primary header and every extension header), charged
// to the owner its primary header names. INDEXF.SYS, BITMAP.SYS, and
// BADBLK.SYS (files 1 to 3) are charged to no one. The owners come in
// the order of their first file in the index file.
func CountOwnerUsage(dev *Device) ([]OwnerUsage, error) {
	if dev.IndexFile == nil {
		return nil, fmt.Errorf("volume: counting usage: device has not been mounted")
	}

	// Every header in use, by file number: its blocks, and the segment
	// after it.
	type segment struct {
		header ondisk.FileHeader
		blocks uint32
	}

	headers := map[uint32]segment{}
	buf := make([]byte, ondisk.BlockSize)

	for fileNumber := uint32(1); fileNumber <= dev.Home.MaxFiles; fileNumber++ {
		if err := dev.IndexFile.ReadBlock(fileHeaderVBN(dev.Home, fileNumber), buf); err != nil {
			return nil, fmt.Errorf("volume: counting usage: reading the header of file %d: %w", fileNumber, err)
		}

		header, err := ondisk.DecodeFileHeader(buf)
		if err != nil || header.Fid.Number() != fileNumber {
			continue // a free slot (or one that isn't a valid header)
		}

		extents, err := header.RetrievalPointers()
		if err != nil {
			return nil, fmt.Errorf("volume: counting usage: file %d's map: %w", fileNumber, err)
		}

		var blocks uint32
		for _, e := range extents {
			blocks += e.Count
		}

		headers[fileNumber] = segment{header: header, blocks: blocks}
	}

	var (
		order []ondisk.Uic
		total = map[ondisk.Uic]uint32{}
	)

	for fileNumber := uint32(reservedChargeFiles) + 1; fileNumber <= dev.Home.MaxFiles; fileNumber++ {
		primary, ok := headers[fileNumber]
		if !ok || primary.header.SegmentNumber != 0 {
			continue
		}

		charge := primary.blocks + 1

		// The extension headers, each charged to the primary's owner. The
		// walk stops at a link to a slot that doesn't hold the segment it
		// names, and can't loop: the segments' numbers climb.
		seg := primary
		for !seg.header.ExtensionFid.IsZero() {
			next, ok := headers[seg.header.ExtensionFid.Number()]
			if !ok || next.header.Fid.Seq != seg.header.ExtensionFid.Seq || next.header.SegmentNumber <= seg.header.SegmentNumber {
				break
			}

			charge += next.blocks + 1
			seg = next
		}

		owner := primary.header.Owner
		if _, seen := total[owner]; !seen {
			order = append(order, owner)
		}

		total[owner] += charge
	}

	usage := make([]OwnerUsage, len(order))
	for i, owner := range order {
		usage[i] = OwnerUsage{Owner: owner, Blocks: total[owner]}
	}

	return usage, nil
}
