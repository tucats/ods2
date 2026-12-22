package volume

import (
	"errors"
	"fmt"
	"time"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
	"github.com/tucats/ods2/vmstime"
)

// NewFileHeader bundles what CreateHeader needs to build a brand-new file
// header: everything about the file that isn't derived from the volume
// itself (Owner/FileProtection default to the home block's -- see
// CreateHeader) or chosen by the allocator (the header slot and Fid).
type NewFileHeader struct {
	// Name is stored in the new header's IDENT area (see ondisk.Ident) --
	// this is the file's own record of its name, independent of whatever
	// directory entry (a separate on-disk structure, package volume's
	// Directory) points at it. It does NOT itself make the file visible in
	// any directory; that's a later subtask's job (docs/PHASE-02.md
	// subtask 9), which is expected to insert a directory entry pointing at
	// the Fid CreateHeader returns.
	Name string

	// Version is the directory version number the file is being created
	// as. The IDENT area records the name with it ("NAME.TYP;3"), as VMS
	// does (see ondisk.IdentName); 0 leaves it off.
	Version uint16

	// Directory is the Fid of the file's parent directory, stored as the
	// new header's Backlink -- the reverse of the (directory -> file) link
	// a directory entry records, letting a file be traced back to where it
	// lives without a directory scan.
	Directory ondisk.Fid

	// Characteristics is a bitmask of the ondisk.Fch* constants, most
	// importantly ondisk.FchDirectory for a new directory rather than an
	// ordinary file.
	Characteristics uint32

	// RecordAttributes carries the new file's record-format fields (Format,
	// MaxRecordSize, VfcSize, and so on -- see ondisk.RecAttr). Its
	// whole-file bookkeeping fields (HighestBlock, EndOfFileBlock,
	// FirstFreeByte) are always reset to zero by CreateHeader regardless of
	// what's passed here: a header CreateHeader has just allocated has no
	// data and no space yet, by construction -- Extend (below) is what
	// grows HighestBlock as space is added, and a later subtask's file
	// write path is what advances EndOfFileBlock/FirstFreeByte as data is
	// actually written.
	RecordAttributes ondisk.RecAttr

	// Owner is the new file's owner UIC (see ondisk.Uic: the "user
	// identification code" VMS checks a file's protection against). nil
	// means the volume's default owner, HomeBlock.VolumeOwner.
	Owner *ondisk.Uic

	// Protection is the new file's protection mask (FileHeader.
	// FileProtection: four 4-bit fields, system/owner/group/world from the
	// low bits up, where each SET bit DENIES read, write, execute, or
	// delete access in that order). nil means the volume's default for new
	// files, HomeBlock.FileProtection.
	Protection *uint16

	// ACL is the new file's access control list, its entries packed as a
	// header holds them (ondisk.EncodeACL); nil for none. A list too long
	// to fit in the header beside the file's name is an error.
	ACL []byte

	// Requester is the tag passed to the volume's quota keeper with the
	// new header's charge (quotacharge.go), and the new File's Requester.
	Requester any

	// Fid, when its file number isn't 0, is the file ID the new header
	// is given, its slot and its sequence number, in place of the free
	// slot the allocator would choose: how an image restore puts each
	// file back under the ID it was saved with, so that the directories
	// restored with it still name it. The slot must be free in the index
	// bitmap (ErrHeaderInUse otherwise) and within the volume's maximum
	// files; the index file is grown to hold it, as for any new header.
	Fid ondisk.Fid
}

// ErrHeaderInUse is CreateHeader's refusal of a NewFileHeader.Fid whose
// slot the index bitmap marks in use.
var ErrHeaderInUse = errors.New("the header slot is in use")

// CreateHeader allocates a free header slot from ib (see
// IndexBitmap.FindFreeSlot) and writes a brand-new, empty (zero blocks
// allocated) primary FileHeader into it, returning the resulting File --
// Extents is empty, since nothing has been allocated to the file yet (see
// Extend for growing it). The slot's bit in ib is written to disk
// (Flush) before the header is, so the header never lies in a slot marked
// free there, even before the caller's own flush.
//
// Unless opts says otherwise (Owner, Protection, ACL), the new header's owner and
// protection come from the volume's own home block
// (HomeBlock.VolumeOwner/FileProtection), not a hardcoded UIC --
// unlike the reference implementation's update_addhead(), which hardcodes
// UIC [1,4] regardless of the volume it's writing to (see
// docs/PHASE-02.md's design overview for why this project doesn't reproduce
// that).
//
// The new Fid's sequence number (Seq) follows the same convention the
// reference implementation uses, reproduced here because it's genuine
// on-disk semantics other code depends on (readFileHeaderViaIndex's stale-
// Fid check), not merely a reference artifact: one more than whatever
// sequence number the slot's previous occupant (if any) last held --
// FindFreeSlot has already confirmed the slot "looks unused" (zero checksum,
// zero file number), but its Seq field can still be nonzero if the slot once
// held a since-deleted file, and VMS keeps incrementing from there so a Fid
// captured before that deletion is reliably detected as stale rather than
// coincidentally matching a new file that reused the same slot. A wrap to 0
// is bumped to 1, since this project (matching IndexBitmap.FindFreeSlot's
// own check) treats a stored Seq of 0 as meaning "this slot has never held a
// file".
func CreateHeader(dev *Device, ib *IndexBitmap, opts NewFileHeader) (_ *File, err error) {
	container, ok := dev.Container.(diskimage.WritableContainer)
	if !ok {
		return nil, fmt.Errorf("volume: creating file header: device is not open for write")
	}

	owner := dev.Home.VolumeOwner
	if opts.Owner != nil {
		owner = *opts.Owner
	}

	// The header is charged to the owner first (quotacharge.go), and
	// given back if the file isn't made.
	if _, err := dev.charge(QuotaCharge{Kind: ChargeCreate, Owner: owner, Blocks: 1, Requester: opts.Requester}); err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	defer func() {
		if err != nil {
			dev.credit(owner, 1)
		}
	}()

	fileNumber, err := ib.FindFreeSlot()
	if opts.Fid.Number() != 0 {
		fileNumber, err = ib.claimSlot(opts.Fid.Number())
	}

	if err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	if err := ensureHeaderSlot(dev, fileNumber); err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	fid, err := nextFileFid(dev, fileNumber)
	if opts.Fid.Number() != 0 {
		fid, err = ondisk.Fid{Num: uint16(fileNumber), Nmx: uint8(fileNumber >> 16), Seq: opts.Fid.Seq}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	recAttr := opts.RecordAttributes
	recAttr.HighestBlock = 0
	recAttr.EndOfFileBlock = 0
	recAttr.FirstFreeByte = 0

	protection := dev.Home.FileProtection
	if opts.Protection != nil {
		protection = *opts.Protection
	}

	// The IDENT area's revision count records how many times the file has
	// been changed. VMS starts a file it writes at 1, but a directory at 0,
	// and leaves a directory's count alone as entries come and go: every
	// directory VMS 7.3's CREATE/DIRECTORY made on govax's Phase 33 oracle
	// volume reads 0, however many files it holds.
	revision := uint16(1)
	if opts.Characteristics&ondisk.FchDirectory != 0 {
		revision = 0
	}

	now := vmstime.FromTime(time.Now())
	h := ondisk.FileHeader{
		StructureLevel:      ondisk.FileHeaderStructureLevel,
		Fid:                 fid,
		RecordAttributes:    recAttr,
		FileCharacteristics: opts.Characteristics,
		Owner:               owner,
		FileProtection:      protection,
		Backlink:            opts.Directory,
	}
	filename, extension := ondisk.IdentName(opts.Name, opts.Version)
	areas := ondisk.FileHeaderAreas{
		Ident: &ondisk.Ident{
			Filename:          filename,
			FilenameExtension: extension,
			Revision:          revision,
			CreationDate:      now,
			RevisionDate:      now,
		},
		AclBytes: ondisk.ACLArea(opts.ACL),
	}

	// The slot is marked in use, on disk, before the header is written
	// into it. The file stays open for write after it is made, perhaps for
	// a long time (a log file, a program's output); were the bit left to
	// the caller's flush at its close, a crash meanwhile would leave a
	// valid header in a slot marked free, to be given to the next file
	// made. In this order a crash can only leave a slot marked in use with
	// no valid header in it, which nothing else is given.
	if err := ib.MarkAllocated(fileNumber); err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	if err := ib.Flush(); err != nil {
		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	decoded, err := writeHeader(dev, container, fid.Number(), h, areas)
	if err != nil {
		// The slot goes back, in memory, for the caller's flush to record.
		_ = ib.MarkFree(fileNumber)

		return nil, fmt.Errorf("volume: creating file header: %w", err)
	}

	if err := noteLastSlot(dev, container, fileNumber); err != nil {
		return nil, fmt.Errorf("volume: creating file header: recording the index file's end: %w", err)
	}

	return &File{Device: dev, Header: decoded, Requester: opts.Requester}, nil
}

// GrowIndexFileFor grows INDEXF.SYS, if it must, to hold the header slot
// of file number fileNumber, as a new header there would grow it
// (ensureHeaderSlot), and reports whether it grew: VMS's image restore
// grows the index file before it restores a file, for the highest file
// number the save set holds, and says so (BACKUP's EXTINDEXF).
func GrowIndexFileFor(dev *Device, fileNumber uint32) (bool, error) {
	before := mappedBlocks(dev.IndexFile)

	if err := ensureHeaderSlot(dev, fileNumber); err != nil {
		return false, fmt.Errorf("volume: growing the index file for file %d: %w", fileNumber, err)
	}

	return mappedBlocks(dev.IndexFile) > before, nil
}

// nextFileFid builds the Fid a newly-allocated header slot (file number
// fileNumber, already confirmed free by IndexBitmap.FindFreeSlot) should be
// given -- see CreateHeader's doc comment for the sequence-number
// convention this reproduces.
func nextFileFid(dev *Device, fileNumber uint32) (ondisk.Fid, error) {
	vbn := fileHeaderVBN(dev.Home, fileNumber)
	buf := make([]byte, ondisk.BlockSize)

	if err := dev.IndexFile.ReadBlock(vbn, buf); err != nil {
		return ondisk.Fid{}, fmt.Errorf("reading previous contents of header slot for file %d: %w", fileNumber, err)
	}
	// The slot's previous occupant (if any) is decoded purely to read its
	// now-superseded Seq -- FindFreeSlot already confirmed the slot "looks
	// unused" (checksum and file number both zero), so a checksum-
	// validation error from a genuinely blank (all-zero) slot is expected
	// here and deliberately ignored.
	previous, _ := ondisk.DecodeFileHeader(buf)

	seq := previous.Fid.Seq + 1
	if seq == 0 {
		seq = 1
	}

	return ondisk.Fid{
		Num: uint16(fileNumber),
		Nmx: uint8(fileNumber >> 16),
		Seq: seq,
		// Rvn 0: every file this project creates lives on the same device
		// its header does, matching the reference implementation's own
		// convention for a single-device volume (update_addhead() only
		// ever stores a nonzero Rvn for a device other than the volume
		// set's first member) -- Phase 2 doesn't support writing volume
		// sets at all (see docs/PHASE-02.md's non-goals), so this is never
		// anything but 0 today.
		Rvn: 0,
	}, nil
}

// writeHeader encodes h+areas and writes the result to the on-disk header
// slot for fileNumber on dev, returning the freshly-decoded header (not h
// itself) so the caller gets back exactly what a future lookup (OpenFID,
// readFileHeaderViaIndex) would see -- including the IdentOffset/MapOffset/
// EndOffset/MapWordsInUse fields EncodeFileHeader computed, which h never
// carried in the first place (see FileHeaderAreas' own doc comment).
func writeHeader(dev *Device, container diskimage.WritableContainer, fileNumber uint32, h ondisk.FileHeader, areas ondisk.FileHeaderAreas) (ondisk.FileHeader, error) {
	buf, err := ondisk.EncodeFileHeader(h, areas)
	if err != nil {
		return ondisk.FileHeader{}, fmt.Errorf("encoding header for file %d: %w", fileNumber, err)
	}

	return writeHeaderBytes(dev, container, fileNumber, buf)
}

// writeHeaderBytes writes an already-encoded 512-byte header block to
// fileNumber's on-disk slot and returns it decoded back, the low-level step
// writeHeader and appendExtent both build on.
func writeHeaderBytes(dev *Device, container diskimage.WritableContainer, fileNumber uint32, buf []byte) (ondisk.FileHeader, error) {
	vbn := fileHeaderVBN(dev.Home, fileNumber)

	lbn, err := resolveExtentLBN(dev.IndexFile.Extents, vbn)
	if err != nil {
		return ondisk.FileHeader{}, fmt.Errorf("locating header slot for file %d (VBN %d): %w", fileNumber, vbn, err)
	}

	if err := container.WriteBlock(lbn, buf); err != nil {
		return ondisk.FileHeader{}, fmt.Errorf("writing header slot for file %d (LBN %d): %w", fileNumber, lbn, err)
	}

	// A VMS volume keeps a backup copy of INDEXF.SYS's header at the home
	// block's AlternateIndexLBN, identical to the primary, so the index
	// file can still be found if its primary header is damaged. Keep it in
	// step whenever the primary changes: ANALYZE/DISK_STRUCTURE reports a
	// stale copy as an invalid alternate index file header (ALTIHDBAD).
	if fileNumber == uint32(ondisk.IndexFileFid.Number()) && dev.Home.AlternateIndexLBN != 0 {
		if err := container.WriteBlock(dev.Home.AlternateIndexLBN, buf); err != nil {
			return ondisk.FileHeader{}, fmt.Errorf("writing the alternate index file header (LBN %d): %w", dev.Home.AlternateIndexLBN, err)
		}
	}

	decoded, err := ondisk.DecodeFileHeader(buf)
	if err != nil {
		// Unreachable: EncodeFileHeader always produces a checksum that
		// validates against its own output.
		return ondisk.FileHeader{}, fmt.Errorf("decoding just-written header for file %d: %w", fileNumber, err)
	}

	return decoded, nil
}

// Extend grows f by allocating additionalBlocks more blocks of space
// (rounded up to whole clusters -- see Bitmap's own doc comment on why
// space is always allocated in clusters, not individual blocks) from bm,
// and links that new space into f's retrieval-pointer map.
//
// New space is appended to whichever header segment currently has room in
// its own retrieval-pointer map -- normally the primary header, or the last
// extension segment already chained onto it -- found by following
// ExtensionFid to the end of the chain, the same walk buildFile performs
// when opening a file. When that segment's map has run out of room, Extend
// allocates a brand new extension segment (a fresh header slot from ib,
// via the same path CreateHeader uses) and links it on by setting the old
// tail's ExtensionFid, mirroring how the reference implementation's
// update_extend() grows a file whose header has run out of map space --
// except that here it's always a normal, handled case, never the
// directory-splitting exit(0) the reference reserves for a DIFFERENT
// out-of-room case (see docs/PHASE-02.md's "what we're deliberately not
// porting" table).
//
// The additionalBlocks new blocks are allocated but never written: they
// read back as zero via File.ReadBlock, because Extend never moves
// HighWaterMark forward -- every VBN at or beyond it (which already covered
// every block being added here, since HighWaterMark can never exceed a
// file's previous HighestBlock) continues to read as unwritten until an
// actual write (a later subtask) advances it. RecordAttributes.HighestBlock
// on the primary header IS updated, to the new, larger total allocation.
//
// A failure partway through (a disk write error, or running out of free
// space after already placing some new extents) can leave some newly
// allocated clusters marked used in bm without any header actually
// referencing them yet -- a leak, not a correctness hazard (nothing else
// will hand out the same space while it's still marked allocated), and
// exactly the kind of inconsistency ANALYZE/DISK (a later subtask) is
// designed to detect and, with /REPAIR, reclaim.
//
// Extend writes bm's changed blocks (Flush) as soon as the new space is
// allocated, before any header maps it, and ib's as soon as an extension
// segment's slot is taken, before the segment is written. Unlike this
// package's other operations, whose callers flush when the operation is
// done, Extend runs for a file open for write each time a write passes
// its end, perhaps many times before the file closes; leaving the bitmap
// to the close would let a crash meanwhile leave the file's new blocks
// marked free. Written in this order, a crash can only leak space.
func Extend(f *File, bm *Bitmap, ib *IndexBitmap, additionalBlocks uint32) error {
	return extend(f, bm, ib, additionalBlocks)
}

// extend is Extend's work.
func extend(f *File, bm *Bitmap, ib *IndexBitmap, additionalBlocks uint32) error {
	dev := f.Device

	container, ok := dev.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: extending file %v: device is not open for write", f.Header.Fid)
	}

	if additionalBlocks == 0 {
		return fmt.Errorf("volume: extending file %v: additionalBlocks must be at least 1, got 0", f.Header.Fid)
	}

	// The blocks are charged to the file's owner before they're
	// allocated (quotacharge.go): whole clusters, as many as asked, or as
	// the keeper grants of them (a last extend into the overdraft may be
	// cut). What isn't a whole cluster of the grant goes back.
	owner := f.Header.Owner
	cluster := max(bm.clusterSize, 1)
	asked := (additionalBlocks + cluster - 1) / cluster * cluster

	granted, err := dev.charge(QuotaCharge{Kind: ChargeExtend, Owner: owner, Blocks: asked, Requester: f.Requester, File: f})
	if err != nil {
		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
	}

	if whole := granted / cluster * cluster; whole < granted {
		dev.credit(owner, granted-whole)
		granted = whole
	}

	if granted == 0 {
		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, ErrDiskQuota)
	}

	newExtents, err := allocateExtents(bm, granted)
	if err != nil {
		dev.credit(owner, granted)

		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
	}

	// The new space is recorded as allocated on disk before any header
	// maps it. A file open for write grows by Extend while it stays open,
	// perhaps for a long time, with no other flush to come until it
	// closes; if the bitmap waited for that, a crash meanwhile would leave
	// blocks the file holds marked free, to be handed to another file.
	// Written first, the worst a crash can leave is space marked in use
	// that no header maps, a leak ANALYZE/DISK_STRUCTURE/REPAIR reclaims.
	// Flush writes only the bitmap blocks this allocation changed.
	if err := bm.Flush(); err != nil {
		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
	}

	tail, err := tailHeader(dev, f.Header)
	if err != nil {
		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
	}

	var grown uint32

	for _, e := range newExtents {
		var (
			updated ondisk.FileHeader
			fits    bool
		)

		updated, fits, err = appendExtent(dev, container, tail, e)
		if err != nil {
			return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
		}

		if !fits {
			var relinkedTail ondisk.FileHeader

			relinkedTail, updated, err = linkNewExtensionSegment(dev, container, ib, tail, e)
			if err != nil {
				return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
			}

			// The new header is charged too, and can't be refused: the
			// blocks it maps were granted already.
			_, _ = dev.charge(QuotaCharge{Kind: ChargeForced, Owner: owner, Blocks: 1, Requester: f.Requester, File: f})
			// linkNewExtensionSegment just rewrote tail's own on-disk slot
			// (to point ExtensionFid at the new segment) independently of
			// the "tail == primary?" bookkeeping below -- if tail WAS the
			// primary header, f.Header's in-memory copy needs the same
			// update, or the final RecordAttributes rewrite below would
			// re-encode f.Header from its now-stale (pre-relink) copy and
			// silently erase the ExtensionFid this just wrote.
			if relinkedTail.Fid.Number() == f.Header.Fid.Number() {
				f.Header = relinkedTail
			}
		}

		tail = updated
		if tail.Fid.Number() == f.Header.Fid.Number() {
			f.Header = tail
		}

		grown += e.Count

		// The in-memory extent list follows the header: an extent
		// contiguous with the last one on the same volume grows it.
		if n := len(f.Extents); n > 0 && fits && f.Extents[n-1].Rvn == dev.Rvn &&
			f.Extents[n-1].StartLBN+f.Extents[n-1].Count == e.StartLBN {
			f.Extents[n-1].Count += e.Count
		} else {
			f.Extents = append(f.Extents, ExtentLocation{Extent: e, Rvn: dev.Rvn})
		}
	}

	// HighestBlock lives on the primary header, and needs recording even
	// when every new extent above landed in an extension segment (in which
	// case the primary header's own map/ident content is unchanged, but
	// its RecordAttributes still needs rewriting).
	f.Header.RecordAttributes.HighestBlock += grown

	areas, err := existingAreas(f.Header)
	if err != nil {
		return fmt.Errorf("volume: extending file %v: %w", f.Header.Fid, err)
	}

	decoded, err := writeHeader(dev, container, f.Header.Fid.Number(), f.Header, areas)
	if err != nil {
		return fmt.Errorf("volume: extending file %v: recording new HighestBlock: %w", f.Header.Fid, err)
	}

	f.Header = decoded

	return nil
}

// tailHeader walks f's header-extension chain (following ExtensionFid, the
// same way buildFile does when opening a file) and returns its LAST
// segment -- the one new retrieval-pointer entries should be tried against
// first, since VMS always appends new space to the end of the chain rather
// than searching earlier segments for room.
func tailHeader(dev *Device, primary ondisk.FileHeader) (ondisk.FileHeader, error) {
	chain, err := fileHeaderChain(dev, primary)
	if err != nil {
		return ondisk.FileHeader{}, err
	}

	return chain[len(chain)-1], nil
}

// fileHeaderChain returns every header segment belonging to a file, in
// order: primary (SegmentNumber 0) first, then each successive extension
// segment reached by following ExtensionFid, up to and including the last
// one (the segment whose own ExtensionFid is zero). This is the same
// traversal tailHeader (above) and buildFile (file.go) each
// perform for their own purposes -- tailHeader only wants the last segment,
// and buildFile only wants each segment's flattened Extents -- but a
// caller that needs every segment's own identity (its Fid/file number, not
// just the space it describes) needs the whole chain kept apart, which is
// exactly what freeing a file's storage requires (see delete.go): every
// segment's own header slot has to be freed individually, not just the
// space its retrieval pointers describe.
//
// Unlike buildFile, this never needs the "still bootstrapping INDEXF.SYS's
// own File" special case (dev.IndexFile == nil) -- both of this function's
// callers only ever run against an already-fully-mounted device, long
// after dev.IndexFile has been resolved.
func fileHeaderChain(dev *Device, primary ondisk.FileHeader) ([]ondisk.FileHeader, error) {
	chain := []ondisk.FileHeader{primary}

	header := primary
	for !header.ExtensionFid.IsZero() {
		next, err := readFileHeaderViaIndex(dev, dev.IndexFile.Extents, header.ExtensionFid)
		if err != nil {
			return nil, fmt.Errorf("following header extension chain for file %v: %w", primary.Fid, err)
		}

		chain = append(chain, next)
		header = next
	}

	return chain, nil
}

// headerIdent decodes header's IDENT area, or returns (nil, nil) if it has
// none -- the same "IdentOffset == MapOffset means a zero-length IDENT
// area" convention EncodeFileHeader itself uses (see FileHeaderAreas.Ident's
// doc comment), needed here to correctly round-trip a header (such as an
// extension segment, which the reference implementation always writes with
// an empty IDENT area) that was built that way.
func headerIdent(header ondisk.FileHeader) (*ondisk.Ident, error) {
	if header.IdentOffset == header.MapOffset {
		return nil, nil
	}

	id, err := header.Ident()
	if err != nil {
		return nil, fmt.Errorf("decoding existing IDENT area: %w", err)
	}

	return &id, nil
}

// existingAreas reconstructs the FileHeaderAreas a decoded header's current
// IDENT and retrieval-pointer content came from, suitable for re-encoding
// via EncodeFileHeader with some field of the header itself changed (a new
// ExtensionFid, a larger HighestBlock, ...) while leaving its variable
// content exactly as it already was. header must have come from
// ondisk.DecodeFileHeader (its raw bytes are what Ident()/
// RetrievalPointers() read from) -- every header this function is called
// with does, since it's only ever used on headers this package has just
// read or just written back.
func existingAreas(header ondisk.FileHeader) (ondisk.FileHeaderAreas, error) {
	ident, err := headerIdent(header)
	if err != nil {
		return ondisk.FileHeaderAreas{}, err
	}

	extents, err := header.RetrievalPointers()
	if err != nil {
		return ondisk.FileHeaderAreas{}, fmt.Errorf("decoding existing retrieval pointers: %w", err)
	}

	mapBytes, err := ondisk.EncodeRetrievalPointers(extents)
	if err != nil {
		return ondisk.FileHeaderAreas{}, fmt.Errorf("re-encoding existing retrieval pointers: %w", err)
	}

	// The access control list goes with the header: a rewrite that
	// dropped it (as every rewrite here once did) would take away the
	// access it grants or denies.
	acl, err := header.ACL()
	if err != nil {
		return ondisk.FileHeaderAreas{}, fmt.Errorf("decoding existing access control list: %w", err)
	}

	return ondisk.FileHeaderAreas{Ident: ident, MapBytes: mapBytes, AclBytes: ondisk.ACLArea(acl)}, nil
}

// addExtent returns extents with extent added at the end. When extent
// starts at the very next LBN after the last one ends (the file grew into
// the space right behind it, as it does whenever a file is written a
// little at a time onto a volume with free space after it), the last
// extent simply grows to cover it, as VMS records contiguous space: one
// retrieval pointer, its count larger, rather than one pointer per
// allocation. (A file written a block at a time used to get a pointer
// per block, filling its header with them and spilling into extension
// headers long before it needed to.) EncodeRetrievalPointers picks a wider
// pointer format if the grown count needs one.
func addExtent(extents []ondisk.Extent, extent ondisk.Extent) []ondisk.Extent {
	if n := len(extents); n > 0 {
		last := extents[n-1]
		if last.StartLBN+last.Count == extent.StartLBN {
			grown := append([]ondisk.Extent(nil), extents...)
			grown[n-1].Count += extent.Count

			return grown
		}
	}

	return append(extents, extent)
}

// appendExtent tries to add extent to header's own retrieval-pointer map
// and write the result back to header's on-disk slot. fits is false (with
// no error) when the map area doesn't have room for one more entry -- the
// same "is the map area nearly full" case the reference implementation's
// update_extend() checks (update.c:412-413) before falling back to a new
// extension segment; Extend treats that as an ordinary, expected outcome,
// not a failure.
func appendExtent(dev *Device, container diskimage.WritableContainer, header ondisk.FileHeader, extent ondisk.Extent) (result ondisk.FileHeader, fits bool, err error) {
	areas, err := existingAreas(header)
	if err != nil {
		return ondisk.FileHeader{}, false, err
	}

	extents, err := header.RetrievalPointers()
	if err != nil {
		return ondisk.FileHeader{}, false, fmt.Errorf("decoding existing retrieval pointers: %w", err)
	}

	mapBytes, err := ondisk.EncodeRetrievalPointers(addExtent(extents, extent))
	if err != nil {
		return ondisk.FileHeader{}, false, fmt.Errorf("encoding retrieval pointers: %w", err)
	}

	areas.MapBytes = mapBytes

	buf, err := ondisk.EncodeFileHeader(header, areas)
	if err != nil {
		// The only way EncodeFileHeader fails against content this
		// function itself assembled is the combined IDENT+map+ACL area
		// overflowing the header's 402 available bytes -- i.e. no room
		// left in THIS segment, not a genuine error.
		return ondisk.FileHeader{}, false, nil
	}

	decoded, err := writeHeaderBytes(dev, container, header.Fid.Number(), buf)
	if err != nil {
		return ondisk.FileHeader{}, false, err
	}

	return decoded, true, nil
}

// linkNewExtensionSegment allocates a fresh header slot from ib (the same
// path CreateHeader uses), writes a new extension-header segment into it
// containing exactly extent, and links it onto the end of the chain by
// rewriting tail's on-disk ExtensionFid to point at it. It returns both the
// relinked tail (decoded back from what was just written, since the caller
// may need to keep its own copy of that same segment in sync -- see
// Extend) and the new segment's decoded header.
//
// The new segment's Backlink is set to tail's own Fid, not the file's
// parent directory -- reproducing the reference implementation's
// update_extend()/update_addhead() convention of chaining each extension
// segment's backlink to the segment it extends (primary or a prior
// extension), rather than to the directory a primary header's Backlink
// points at. This is real on-disk semantics worth keeping intact, not a
// reference artifact: it lets a segment be traced back to what it extends
// without needing to trust the FORWARD ExtensionFid chain (useful to a
// future ANALYZE/DISK-style consistency check), symmetric with how a
// primary header's own Backlink lets it be traced back to its directory.
func linkNewExtensionSegment(dev *Device, container diskimage.WritableContainer, ib *IndexBitmap, tail ondisk.FileHeader, extent ondisk.Extent) (relinkedTail, newSegment ondisk.FileHeader, err error) {
	// VMS 7.1 never gives INDEXF.SYS an extension header: its header full
	// is the end of its growth (ErrHeaderFull's comment). Any other file's
	// segment gets a slot the usual way, growing the index file if need be.
	if tail.Fid.Number() == ondisk.IndexFileFid.Number() {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("extending the index file: %w", ErrHeaderFull)
	}

	segFileNumber, err := ib.FindFreeSlot()
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("allocating extension header segment: %w", err)
	}

	if err := ensureHeaderSlot(dev, segFileNumber); err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("allocating extension header segment: %w", err)
	}

	segFid, err := nextFileFid(dev, segFileNumber)
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, err
	}

	// Relink the current tail onto the new segment BEFORE writing the new
	// segment itself, so a failure partway through never leaves a segment
	// on disk that nothing points at yet (the reverse order would risk
	// exactly that).
	tailAreas, err := existingAreas(tail)
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, err
	}

	previousFid := tail.Fid
	tail.ExtensionFid = segFid

	relinkedTail, err = writeHeader(dev, container, tail.Fid.Number(), tail, tailAreas)
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("linking new extension segment onto file %v: %w", previousFid, err)
	}

	if err := ib.MarkAllocated(segFileNumber); err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("marking new extension header slot allocated: %w", err)
	}

	// The slot is recorded as in use on disk before the segment is
	// written into it, for the reason Extend writes the storage bitmap
	// before the header that maps new space: a crash between the two
	// then leaves a slot marked in use with no valid header in it, which
	// nothing else is given, never a valid header in a slot marked free.
	if err := ib.Flush(); err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("recording new extension header slot: %w", err)
	}

	if err := noteLastSlot(dev, container, segFileNumber); err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("recording the index file's end: %w", err)
	}

	mapBytes, err := ondisk.EncodeRetrievalPointers([]ondisk.Extent{extent})
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("encoding new extension segment's retrieval pointers: %w", err)
	}

	// A segment carries the file's owner and protection, as every header
	// of a VMS file does: copied from the segment it extends, which has
	// them from the primary.
	segHeader := ondisk.FileHeader{
		SegmentNumber:  tail.SegmentNumber + 1,
		StructureLevel: ondisk.FileHeaderStructureLevel,
		Fid:            segFid,
		Owner:          tail.Owner,
		FileProtection: tail.FileProtection,
		Backlink:       previousFid,
	}

	newSegment, err = writeHeader(dev, container, segFileNumber, segHeader, ondisk.FileHeaderAreas{MapBytes: mapBytes})
	if err != nil {
		return ondisk.FileHeader{}, ondisk.FileHeader{}, fmt.Errorf("writing new extension segment: %w", err)
	}

	return relinkedTail, newSegment, nil
}

// allocateExtents allocates enough space from bm to cover at least blocks
// virtual blocks, in whatever number of Extents that takes -- more than one
// when the volume is fragmented enough that no single free run is long
// enough by itself, per docs/PHASE-02.md subtask 6's own note that a caller
// needing more space than the single largest free run offers is expected to
// call FindFree again for a smaller amount and accept fragmentation, rather
// than requiring Bitmap to solve multi-extent allocation itself. Each
// returned Extent has already been marked allocated in bm (in memory only
// -- see Bitmap.Flush for when that reaches disk).
//
// Each extent is the first free run of the largest size that still fits
// the remaining request: the whole remainder if some run is that long,
// otherwise the volume's longest free run (LargestFreeRun), found in one
// scan of the bitmap. (This used to try the remainder, then one cluster
// less, and so on, a scan per step: a request far larger than the volume
// took effectively forever to fail.) A request for more clusters than the
// volume has free fails at once, allocating nothing.
func allocateExtents(bm *Bitmap, blocks uint32) (extents []ondisk.Extent, err error) {
	if blocks == 0 {
		return nil, fmt.Errorf("volume: allocateExtents requires at least one block, got 0")
	}

	if bm.clusterSize == 0 {
		return nil, fmt.Errorf("volume: bitmap has a zero cluster size")
	}

	defer func() {
		if err != nil {
			// Roll back whatever this call itself allocated, so a failed
			// Extend doesn't leave bm's in-memory state dirty with space
			// the caller never ended up using.
			for _, e := range extents {
				_ = bm.MarkFree(e)
			}
		}
	}()

	clusters := (uint64(blocks) + uint64(bm.clusterSize) - 1) / uint64(bm.clusterSize)
	if free := uint64(bm.FreeClusters()); free < clusters {
		return nil, fmt.Errorf("%w: %d cluster(s) needed, %d free", ErrNoSpace, clusters, free)
	}

	remaining := uint32(clusters)
	for remaining > 0 {
		request := min(remaining, bm.LargestFreeRun())
		if request == 0 {
			return extents, fmt.Errorf("%w: %d cluster(s) still needed, none available", ErrNoSpace, remaining)
		}

		extent, findErr := bm.FindFree(request)
		if findErr != nil {
			// Unreachable: a run of request clusters was just found.
			return extents, findErr
		}

		if err := bm.MarkAllocated(extent); err != nil {
			return extents, fmt.Errorf("marking newly-found extent allocated: %w", err)
		}

		extents = append(extents, extent)
		remaining -= extent.Count / bm.clusterSize
	}

	return extents, nil
}

// indexFileGrowthPercent is how much of the room left in INDEXF.SYS
// (the header slots MaxFiles allows that it doesn't yet map) the index file
// grows by when a new file needs a slot past its end (indexFileGrowth).
//
// This is VMS 7.1's rule, read from its own volume (govax's
// testdata/err113, the INDEX section: an RD51 initialized /HEADERS=16,
// MaxFiles 5,400, and 3,000 files made): the index file grew by 807, 686,
// 583, 496, 421, and 358 blocks, each 15% of the slots then left (5,383,
// 4,576, 3,890, 3,307, 2,811, and 2,390), the fraction dropped. So the index
// file grows in a few large pieces, each a single retrieval pointer, and its
// header doesn't fill.
const indexFileGrowthPercent = 15

// indexFileGrowth is how many blocks INDEXF.SYS grows by, given that it
// maps have blocks now and needs at least needed more for the new header's
// slot: indexFileGrowthPercent of the slots left, or needed if that's more,
// in one piece if the volume has a free run that long, else as long as its
// longest free run, else needed (which allocateExtents may then find in
// pieces).
//
// VMS's volume showed the first and last of these: each growth was one
// contiguous extent, and on a volume with a single free block the index file
// grew by that one block, where 15% of the slots left was 807. Where VMS puts
// the piece (it isn't always the first free run that fits) isn't followed:
// ods2 takes the first, as for any file.
func indexFileGrowth(home ondisk.HomeBlock, bm *Bitmap, have, needed uint32) uint32 {
	// The blocks before the first header slot: the boot and home blocks,
	// the backup header, and the index file bitmap (fileHeaderVBN).
	overhead := uint32(home.IndexBitmapVBN) + uint32(home.IndexBitmapSize) - 1

	var slots uint32
	if have > overhead {
		slots = have - overhead
	}

	var want uint32
	if home.MaxFiles > slots {
		want = (home.MaxFiles - slots) * indexFileGrowthPercent / 100
	}

	want = max(want, needed)

	if run := bm.LargestFreeRun() * bm.clusterSize; want > run {
		want = max(run, needed)
	}

	return want
}

// ensureHeaderSlot makes sure INDEXF.SYS is long enough to hold the header
// slot for fileNumber, growing it if not.
//
// A header slot is a block of INDEXF.SYS: file N's header is at VBN
// IndexBitmapVBN + IndexBitmapSize + N - 1 (fileHeaderVBN). The index file
// bitmap tracks MaxFiles slots, but a volume doesn't have to allocate
// blocks for all of them up front: real VMS INITIALIZE preallocates only a
// few (16 by default, more with /HEADERS=n), and the file system extends
// INDEXF.SYS when a new file's slot lies past its end. Without that, only a
// handful of files could ever be created on a volume VMS initialized.
//
// Each growth is a retrieval pointer in the index file's header, and VMS
// 7.1 never gives the index file an extension header: when the header's
// map area can't take the growth's pointers, the new file can't be made,
// ErrHeaderFull (growIndexFile).
func ensureHeaderSlot(dev *Device, fileNumber uint32) error {
	idx := dev.IndexFile
	vbn := fileHeaderVBN(dev.Home, fileNumber)
	have := mappedBlocks(idx)

	if vbn <= have {
		return nil
	}

	container, ok := dev.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("growing the index file: device is not open for write")
	}

	bm, err := dev.Bitmap()
	if err != nil {
		return fmt.Errorf("growing the index file: %w", err)
	}

	return growIndexFile(dev, container, bm, indexFileGrowth(dev.Home, bm, have, vbn-have))
}

// growIndexFile extends INDEXF.SYS by blocks: the new extents' retrieval
// pointers added to its last header, the new blocks zeroed (a header slot
// must read as all zeros until a header is written to it, which
// IndexBitmap.FindFreeSlot checks, and the space may hold leftovers of a
// deleted file), and its size, end of file, and high-water mark moved past
// them, as VMS keeps them for the index file. The index file is marked
// contiguous-best-try, as every index file VMS 7.1 has grown is (and none it
// hasn't). If the header's map area can't take the new pointers, nothing is
// allocated and the error wraps ErrHeaderFull.
func growIndexFile(dev *Device, container diskimage.WritableContainer, bm *Bitmap, blocks uint32) error {
	idx := dev.IndexFile

	extents, err := allocateExtents(bm, blocks)
	if err != nil {
		return fmt.Errorf("growing the index file: %w", err)
	}

	release := func() {
		for _, e := range extents {
			_ = bm.MarkFree(e)
		}
	}

	tail, err := tailHeader(dev, idx.Header)
	if err != nil {
		release()

		return fmt.Errorf("growing the index file: %w", err)
	}

	isPrimary := tail.Fid.Number() == idx.Header.Fid.Number()

	var grown uint32
	for _, e := range extents {
		grown += e.Count
	}

	mapped := mappedBlocks(idx) + grown

	// The primary header's own fields change with its map, in one write
	// when it is also the last header.
	primary := idx.Header
	primary.RecordAttributes.HighestBlock += grown
	primary.RecordAttributes.EndOfFileBlock = mapped + 1
	primary.RecordAttributes.FirstFreeByte = 0
	primary.HighWaterMark = mapped + 1
	primary.FileCharacteristics |= ondisk.FchContigB

	if isPrimary {
		tail = primary
	}

	pointers, err := tail.RetrievalPointers()
	if err != nil {
		release()

		return fmt.Errorf("growing the index file: decoding its retrieval pointers: %w", err)
	}

	for _, e := range extents {
		pointers = addExtent(pointers, e)
	}

	areas, err := existingAreas(tail)
	if err != nil {
		release()

		return fmt.Errorf("growing the index file: %w", err)
	}

	if areas.MapBytes, err = ondisk.EncodeRetrievalPointers(pointers); err != nil {
		release()

		return fmt.Errorf("growing the index file: encoding its retrieval pointers: %w", err)
	}

	buf, err := ondisk.EncodeFileHeader(tail, areas)
	if err != nil {
		// No room in the map area for the new pointers.
		release()

		return fmt.Errorf("growing the index file by %d block(s): %w", blocks, ErrHeaderFull)
	}

	zero := make([]byte, ondisk.BlockSize)

	for _, e := range extents {
		for lbn := e.StartLBN; lbn < e.StartLBN+e.Count; lbn++ {
			if err := container.WriteBlock(lbn, zero); err != nil {
				release()

				return fmt.Errorf("growing the index file: zeroing LBN %d: %w", lbn, err)
			}
		}
	}

	decoded, err := writeHeaderBytes(dev, container, tail.Fid.Number(), buf)
	if err != nil {
		return fmt.Errorf("growing the index file: %w", err)
	}

	if isPrimary {
		primary = decoded
	} else {
		primaryAreas, err := existingAreas(primary)
		if err != nil {
			return fmt.Errorf("growing the index file: %w", err)
		}

		if primary, err = writeHeader(dev, container, primary.Fid.Number(), primary, primaryAreas); err != nil {
			return fmt.Errorf("growing the index file: recording its new size: %w", err)
		}
	}

	idx.Header = primary

	// The in-memory extent list follows the header: an extent contiguous
	// with the last one grows it.
	for _, e := range extents {
		if n := len(idx.Extents); n > 0 && idx.Extents[n-1].Rvn == dev.Rvn &&
			idx.Extents[n-1].StartLBN+idx.Extents[n-1].Count == e.StartLBN {
			idx.Extents[n-1].Count += e.Count
		} else {
			idx.Extents = append(idx.Extents, ExtentLocation{Extent: e, Rvn: dev.Rvn})
		}
	}

	return nil
}

// noteLastSlot moves INDEXF.SYS's end of file to its whole size when a new
// header is written in the last block it maps, as VMS 7.1 keeps it: on its
// volumes an index file of 22 blocks, initialized with 16 headers, read
// end of file block 17 with 15 files and 23 with 16 (govax's testdata/err113,
// round 2's FULL2, and the volumes in testdata/disks). The end of file
// otherwise moves only when the index file grows (growIndexFile).
func noteLastSlot(dev *Device, container diskimage.WritableContainer, fileNumber uint32) error {
	idx := dev.IndexFile
	mapped := mappedBlocks(idx)

	if fileHeaderVBN(dev.Home, fileNumber) != mapped || idx.Header.RecordAttributes.EndOfFileBlock > mapped {
		return nil
	}

	idx.Header.RecordAttributes.EndOfFileBlock = mapped + 1
	idx.Header.RecordAttributes.FirstFreeByte = 0
	idx.Header.HighWaterMark = max(idx.Header.HighWaterMark, mapped+1)

	areas, err := existingAreas(idx.Header)
	if err != nil {
		return err
	}

	decoded, err := writeHeader(dev, container, idx.Header.Fid.Number(), idx.Header, areas)
	if err != nil {
		return err
	}

	idx.Header = decoded

	return nil
}

// mappedBlocks is how many virtual blocks f's retrieval pointers map: the
// blocks that really exist on disk for it. For deciding whether a header
// slot exists, this is more trustworthy than the size the header records
// (File.Blocks), which a hand-built or damaged index file header may not
// keep in step with its map.
func mappedBlocks(f *File) uint32 {
	var n uint32

	for _, e := range f.Extents {
		n += e.Count
	}

	return n
}
