package volume

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// Directory is a File whose data holds directory records rather than
// arbitrary file content — every ODS-2 directory is simply a file with
// the "directory" characteristic bit set in its header (see
// ondisk.FileHeader.IsDirectory), and its data, read block by block, is a
// sequence of records decoded by ondisk.DecodeDirectoryBlock.
type Directory struct {
	*File
}

// Directory reinterprets an already-open File as a Directory, failing if
// the file's header doesn't actually have the directory characteristic
// set.
func (f *File) Directory() (*Directory, error) {
	if !f.Header.IsDirectory() {
		return nil, fmt.Errorf("volume: file %v is not a directory", f.Header.Fid)
	}

	return &Directory{File: f}, nil
}

// OpenDirectory opens the directory identified by fid — a convenience for
// vol.OpenFID(fid) followed by (*File).Directory().
func (vol *Volume) OpenDirectory(fid ondisk.Fid) (*Directory, error) {
	f, err := vol.OpenFID(fid)
	if err != nil {
		return nil, err
	}

	return f.Directory()
}

// List returns every entry recorded in the directory, across all of its
// data blocks, in on-disk order: entries are grouped by name (ascending),
// with every existing version of a given name appearing together under
// it.
func (d *Directory) List() ([]ondisk.DirEntry, error) {
	blocks, err := d.blockEntries()
	if err != nil {
		return nil, err
	}

	var all []ondisk.DirEntry
	for _, block := range blocks {
		all = append(all, block...)
	}

	return all, nil
}

// blockEntries returns the directory's entries block by block: one slice
// for each block in use, in order. Insert and Remove work on the one block
// an entry belongs in, as VMS does, so they need to know where each block
// begins and ends.
func (d *Directory) blockEntries() ([][]ondisk.DirEntry, error) {
	var blocks [][]ondisk.DirEntry

	buf := make([]byte, ondisk.BlockSize)

	// Bound the walk by UsedBlocks, not Blocks(): a directory routinely
	// has more blocks allocated than it currently uses (VMS pre-extends
	// by HomeBlock.DefaultExtendSize at a time), and that trailing slack
	// — whether it's real, physically-zeroed disk space below the
	// high-water mark, or still-unwritten space at/beyond it — isn't
	// directory content and can't be decoded as any. See UsedBlocks'
	// own doc comment for why Blocks() alone isn't the right bound here.
	limit := d.Blocks()
	if used := d.UsedBlocks(); used < limit {
		limit = used
	}

	for vbn := uint32(1); vbn <= limit; vbn++ {
		if d.isUnwritten(vbn) {
			// Should be unreachable given the UsedBlocks-derived limit
			// above (a well-formed header never records data as "used"
			// past its own high-water mark) — kept as a defensive
			// fallback so a header with an internally inconsistent
			// EndOfFileBlock/HighWaterMark still stops here rather than
			// trying to decode simulated-zero content as real records.
			break
		}

		if err := d.ReadBlock(vbn, buf); err != nil {
			return nil, fmt.Errorf("volume: reading directory block %d: %w", vbn, err)
		}

		entries, err := ondisk.DecodeDirectoryBlock(buf)
		if err != nil {
			return nil, fmt.Errorf("volume: decoding directory block %d: %w", vbn, err)
		}

		blocks = append(blocks, entries)
	}

	return blocks, nil
}

// ErrNotFound is the error Lookup wraps when the directory simply has no
// entry for the requested name (or name and version), so a caller can
// tell that ordinary outcome apart from a failure to read the directory
// at all with errors.Is(err, ErrNotFound). A VMS-style caller needs the
// distinction: "no such file" (SS$_NOSUCHFILE) is something to report to
// the program, while an unreadable directory block is a device error.
var ErrNotFound = errors.New("not found")

// ErrExists is the error Insert (and so CreateFileVersion) wraps when the
// directory already has an entry with the same name and version: VMS's
// SS$_DUPFILENAME. A directory can hold many versions of one name, but
// never two entries for the same version.
var ErrExists = errors.New("already exists")

// Lookup finds one specific (name, version) entry in the directory. Name
// matching is case-insensitive, matching VMS's own convention. Passing
// version 0 — not itself a legal VMS version number, so this is
// unambiguous — selects the highest existing version of that name instead
// of an exact version.
//
// A name (or version) that isn't there is reported as an error wrapping
// ErrNotFound; any other error means the directory itself couldn't be
// read.
//
// This is a simple, non-wildcard lookup: matching wildcards like "*" and
// "%" against directory contents, and resolving relative version
// references like ";-1", are handled by package filespec, built on top of
// List rather than by this method.
func (d *Directory) Lookup(name string, version uint16) (ondisk.DirEntry, error) {
	entries, err := d.List()
	if err != nil {
		return ondisk.DirEntry{}, err
	}

	var best *ondisk.DirEntry

	for i := range entries {
		e := &entries[i]
		if !strings.EqualFold(e.Name, name) {
			continue
		}

		if version != 0 {
			if e.Version == version {
				return *e, nil
			}

			continue
		}

		if best == nil || e.Version > best.Version {
			best = e
		}
	}

	if best != nil {
		return *best, nil
	}

	if version != 0 {
		return ondisk.DirEntry{}, fmt.Errorf("volume: %s;%d: %w", name, version, ErrNotFound)
	}

	return ondisk.DirEntry{}, fmt.Errorf("volume: %s: %w", name, ErrNotFound)
}

// NextVersion reports the version number a new entry named name should be
// given: one more than the highest existing version of that name already in
// the directory, or 1 if the name isn't present at all -- the same "highest
// existing version + 1" rule the reference implementation's search_ent()
// applies when creating a new file (direct.c:630-636).
func (d *Directory) NextVersion(name string) (uint16, error) {
	entries, err := d.List()
	if err != nil {
		return 0, err
	}

	var highest uint16
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) && e.Version > highest {
			highest = e.Version
		}
	}

	return highest + 1, nil
}

// Insert adds one new (name, version, fid) entry to the directory, or
// returns an error wrapping ErrExists, changing nothing, if the directory
// already has that name and version. bm and ib
// are the volume's storage- and index-file bitmap caches (see OpenBitmap/
// OpenIndexBitmap) -- Insert consults them only to grow the directory's own
// data (via Extend) when its current allocation has no room left for the
// larger entry set; it never allocates a file header itself (that's
// CreateHeader's job, on the caller's side of a full "create a file"
// operation -- see docs/PHASE-02.md subtask 10).
//
// Insert works as VMS does: the new entry goes into the one block where
// it sorts, and only that block is written. When that block has no room,
// it is split in two, and the blocks after it move up one; the directory
// is moved to a larger allocation first if it has no block to spare
// (relocate). Blocks are not kept full, so most inserts write one block
// and nothing else: a directory of n entries is built with about n
// writes, where repacking every entry on every insert took about n²/30.
// The directory's last block is split at three quarters, so files made
// in the order of their names leave each block a quarter empty
// (directoryLastBlockFill).
func (d *Directory) Insert(name string, version uint16, fid ondisk.Fid, bm *Bitmap, ib *IndexBitmap) error {
	return d.insert(name, version, fid, d.Header.RecordAttributes.VersionLimit, bm, ib)
}

// insert is Insert, with the version limit a new name's record gets given
// explicitly rather than taken from the directory's default: an entry for
// a new directory has no limit (see CreateDirectory).
func (d *Directory) insert(name string, version uint16, fid ondisk.Fid, newNameLimit uint16, bm *Bitmap, ib *IndexBitmap) error {
	_ = ib

	container, ok := d.Device.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: inserting %s;%d: device is not open for write", name, version)
	}

	blocks, err := d.blockEntries()
	if err != nil {
		return fmt.Errorf("volume: inserting %s;%d: %w", name, version, err)
	}

	limit := newNameLimit

	for _, block := range blocks {
		for _, e := range block {
			if !strings.EqualFold(e.Name, name) {
				continue
			}

			if e.Version == version {
				return fmt.Errorf("volume: inserting %s;%d: %w", name, version, ErrExists)
			}

			// A new version of an existing name shares that name's record, and
			// so its version limit (see ondisk.EncodeDirectoryBlock), whatever
			// the directory's default.
			limit = e.VersionLimit
		}
	}

	// A new name gets newNameLimit (Insert: the directory's own default
	// version limit); 0 means no limit, which the encoder writes as
	// ondisk.NoVersionLimit.
	entry := ondisk.DirEntry{Name: name, Version: version, Fid: fid, VersionLimit: limit}

	// An empty directory may have no block in use yet.
	if len(blocks) == 0 {
		blocks = [][]ondisk.DirEntry{nil}
	}

	// The entry goes in the first block whose last entry sorts after it,
	// or in the last block if none does.
	k := len(blocks) - 1

	for i, block := range blocks {
		if len(block) > 0 && !directoryEntryLess(block[len(block)-1], entry) {
			k = i

			break
		}
	}

	target := append(append([]ondisk.DirEntry{}, blocks[k]...), entry)
	sort.SliceStable(target, func(i, j int) bool { return directoryEntryLess(target[i], target[j]) })

	used := len(blocks)

	if _, err := ondisk.EncodeDirectoryBlock(target); err == nil {
		blocks[k] = target
	} else {
		// The directory's last block is split at three quarters, and any
		// other in half.
		mark := directoryHalfBlock
		if k == len(blocks)-1 {
			mark = directoryLastBlockFill
		}

		pieces := splitDirectoryBlockAt(blocks[k], entry, mark)
		if pieces == nil {
			at := sort.Search(len(target), func(i int) bool { return !directoryEntryLess(target[i], entry) })

			pieces, err = splitDirectoryBlock(target, at)
			if err != nil {
				return fmt.Errorf("volume: inserting %s;%d: %w", name, version, err)
			}
		}

		blocks = append(blocks[:k], append(pieces, blocks[k+1:]...)...)
	}

	// The blocks from k on are written: just block k when it had room,
	// or k and every block after it when it split.
	first, last := k, k
	if len(blocks) != used {
		last = len(blocks) - 1
	}

	if needed := uint32(len(blocks)); needed > d.Blocks() {
		if err := d.relocate(container, bm, needed, ChargeForced); err != nil {
			return fmt.Errorf("volume: inserting %s;%d: extending directory: %w", name, version, err)
		}

		// The new allocation holds only zeros: every block is written.
		first, last = 0, len(blocks)-1
	}

	if err := d.writeBlocks(container, blocks, first, last); err != nil {
		return fmt.Errorf("volume: inserting %s;%d: %w", name, version, err)
	}

	// The header changes only when the number of blocks in use does (and
	// a directory that had none in use counts as such a change).
	if len(blocks) != used || d.UsedBlocks() != uint32(used) {
		if err := d.recordUsedBlocks(container, uint32(len(blocks))); err != nil {
			return fmt.Errorf("volume: inserting %s;%d: %w", name, version, err)
		}
	}

	return nil
}

// directoryEntryLess is the order of a directory's entries: by name, and a
// name's versions highest first (ondisk.EncodeDirectoryBlock's order).
func directoryEntryLess(a, b ondisk.DirEntry) bool {
	if a.Name != b.Name {
		return a.Name < b.Name
	}

	return a.Version > b.Version
}

// directoryLastBlockFill and directoryHalfBlock are the marks at which a
// directory block is split when an entry that belongs in it doesn't fit
// (splitDirectoryBlockAt): three quarters of the block for the
// directory's last block, and half for any other.
//
// The rule is read from VMS 7.1's directories (govax's testdata/fil211b
// and testdata/fil211c: entries of 18 to 94 bytes made in the order of
// their names and in the opposite order, and a name given versions until
// its block was full). Files made in the order of their names fill the
// last block, and the entry that doesn't fit splits it at three quarters:
// each block is left a quarter empty, for the names that come between
// its own later, and the new block starts with the rest. A block that
// isn't the last has blocks on either side, and is split in half.
//
// VMS's blocks put the last block's mark above 380 bytes and at 384 or
// below. For the other blocks they show only that entries of one size
// are divided evenly; that the mark is half the block's bytes, as the
// last block's is three quarters, is a choice.
const (
	directoryLastBlockFill = ondisk.BlockSize * 3 / 4
	directoryHalfBlock     = ondisk.BlockSize / 2
)

// splitDirectoryBlockAt divides a directory block, whose entries are
// block, sorted, for entry, which belongs in it and doesn't fit. mark is
// directoryLastBlockFill or directoryHalfBlock.
//
// A name's versions are one record in the block. The split is beside the
// last record that starts below mark, counted in bytes of records from
// the block's start as it was before entry: after that record when entry
// goes after it, and before it when entry goes before it or is a new
// version of its name. The records from the split on move to a new
// block, and entry goes in the piece where it sorts. So an entry added
// at the block's end leaves the block filled just past the mark, and one
// added at its start leaves it, with the entry, filled the same.
//
// It returns nil when that would leave a piece empty or one that doesn't
// fit in a block (one name with versions enough to pass the mark), and
// the block is then split by splitDirectoryBlock.
//
// Not confirmed: a new name that sorts just before the record at the
// mark begins the second piece here. VMS's blocks show a name before
// every other, a name after every other, and a new version of the first
// record and of the one at the mark.
func splitDirectoryBlockAt(block []ondisk.DirEntry, entry ondisk.DirEntry, mark int) [][]ondisk.DirEntry {
	// at is the index of the first entry of the record at the mark, and
	// next the index of the first entry of the record after it.
	at, next, offset := -1, len(block), 0

	for i := 0; i < len(block); {
		j := i + 1
		for j < len(block) && block[j].Name == block[i].Name {
			j++
		}

		if offset >= mark {
			next = i

			break
		}

		at = i
		offset += ondisk.DirectoryRecordsSize(block[i:j])
		i = j
	}

	if at < 0 {
		return nil
	}

	// entry goes after the record at the mark when its name sorts after
	// that record's.
	cut := at
	if entry.Name > block[at].Name {
		cut = next
	}

	first := append([]ondisk.DirEntry{}, block[:cut]...)
	second := append([]ondisk.DirEntry{}, block[cut:]...)

	// entry is the first piece's when it is a version of that piece's
	// last name or sorts before it.
	if cut > 0 && entry.Name <= block[cut-1].Name {
		first = append(first, entry)
	} else {
		second = append(second, entry)
	}

	for _, piece := range [][]ondisk.DirEntry{first, second} {
		if len(piece) == 0 {
			return nil
		}

		sort.SliceStable(piece, func(i, j int) bool { return directoryEntryLess(piece[i], piece[j]) })

		if _, err := ondisk.EncodeDirectoryBlock(piece); err != nil {
			return nil
		}
	}

	return [][]ondisk.DirEntry{first, second}
}

// splitDirectoryBlock divides entries, sorted, which don't fit in one
// block, into blocks that each do; at is where the entry just added sits.
// It is the rule for a block that splitDirectoryBlockAt can't divide:
// the block splits into two halves by its number of entries, and an
// entry added at the end leaves the full block as it was and starts the
// next. When the halves don't fit, it takes as many full blocks as it
// needs (packDirectoryEntries' rule).
func splitDirectoryBlock(entries []ondisk.DirEntry, at int) ([][]ondisk.DirEntry, error) {
	mid := len(entries) / 2
	if at == len(entries)-1 {
		mid = at
	}

	if mid > 0 {
		_, errA := ondisk.EncodeDirectoryBlock(entries[:mid])
		_, errB := ondisk.EncodeDirectoryBlock(entries[mid:])

		if errA == nil && errB == nil {
			return [][]ondisk.DirEntry{
				append([]ondisk.DirEntry{}, entries[:mid]...),
				append([]ondisk.DirEntry{}, entries[mid:]...),
			}, nil
		}
	}

	return packDirectoryEntries(entries)
}

// writeBlocks encodes and writes the directory's blocks first to last
// (0-based indexes into blocks).
func (d *Directory) writeBlocks(container diskimage.WritableContainer, blocks [][]ondisk.DirEntry, first, last int) error {
	for i := first; i <= last; i++ {
		block, err := ondisk.EncodeDirectoryBlock(blocks[i])
		if err != nil {
			// Unreachable: every block was confirmed to fit when it was
			// laid out.
			return fmt.Errorf("internal error: directory block %d no longer encodes: %w", i+1, err)
		}

		vbn := uint32(i + 1)

		lbn, err := resolveExtentLBN(d.Extents, vbn)
		if err != nil {
			return fmt.Errorf("locating directory block %d: %w", vbn, err)
		}

		if err := container.WriteBlock(lbn, block); err != nil {
			return fmt.Errorf("writing directory block %d: %w", vbn, err)
		}
	}

	return nil
}

// SetNameVersionLimit sets the version limit in name's record in d, which
// every version of name shares; 0 means no limit, written as
// ondisk.NoVersionLimit. VMS reads a file's version limit from this
// record (DIRECTORY/FULL, BACKUP): a header's own RecordAttributes.
// VersionLimit, which this package enforces (SetVersionLimit), is 0 for a
// file on a VMS volume. A restore that gives a file its saved limit sets
// both. The limit is a fixed-size field, so the directory's blocks keep
// their layout.
func (d *Directory) SetNameVersionLimit(name string, limit uint16) error {
	container, ok := d.Device.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: setting %s's version limit: device is not open for write", name)
	}

	blocks, err := d.blockEntries()
	if err != nil {
		return fmt.Errorf("volume: setting %s's version limit: %w", name, err)
	}

	found := false

	for i, block := range blocks {
		changed := false

		for j := range block {
			if strings.EqualFold(block[j].Name, name) {
				block[j].VersionLimit = limit
				changed = true
			}
		}

		if changed {
			found = true

			if err := d.writeBlocks(container, blocks, i, i); err != nil {
				return fmt.Errorf("volume: setting %s's version limit: %w", name, err)
			}
		}
	}

	if !found {
		return fmt.Errorf("volume: setting %s's version limit: %w", name, ErrNotFound)
	}

	return nil
}

// relocate gives the directory a new, contiguous allocation of at least
// blocks blocks, and frees its old one. VMS keeps every directory in one
// contiguous run (a directory's header has FCH$V_CONTIG, and the file
// system maps its blocks as a single range), so a directory can't grow by
// adding extents the way Extend grows other files: VMS reported "bad
// directory file format" for an MFD this package had extended into three
// pieces, reading the blocks after its first extent in their place. Like
// VMS, relocate moves the directory instead. The caller (Insert) then
// writes every block of the directory's new content, so nothing is
// copied here, and flushes bm. The new blocks are zeroed first.
//
// The blocks the directory grows by are charged to its owner
// (quotacharge.go) as kind says: ChargeCreate for a new directory's
// first blocks, which the owner's quota may refuse, ChargeForced for a
// directory growing as entries are made in it, which nothing refuses
// (whether VMS refuses it is unconfirmed).
func (d *Directory) relocate(container diskimage.WritableContainer, bm *Bitmap, blocks uint32, kind ChargeKind) error {
	if d.Header.ExtensionFid.Number() != 0 {
		return fmt.Errorf("directory %v has extension headers, which a directory can't", d.Header.Fid)
	}

	clusters := (blocks + bm.clusterSize - 1) / bm.clusterSize

	old, err := d.Header.RetrievalPointers()
	if err != nil {
		return fmt.Errorf("decoding the directory's retrieval pointers: %w", err)
	}

	var had uint32
	for _, e := range old {
		had += e.Count
	}

	var charged uint32
	if grow := clusters * bm.clusterSize; grow > had {
		if charged, err = d.Device.charge(QuotaCharge{Kind: kind, Owner: d.Header.Owner, Blocks: grow - had, Requester: d.Requester, File: d.File}); err != nil {
			return err
		}
	}

	extent, err := bm.FindFree(clusters)
	if err != nil {
		d.Device.credit(d.Header.Owner, charged)

		return err
	}

	if err := bm.MarkAllocated(extent); err != nil {
		d.Device.credit(d.Header.Owner, charged)

		return err
	}

	areas, err := existingAreas(d.Header)
	if err != nil {
		return err
	}

	if areas.MapBytes, err = ondisk.EncodeRetrievalPointers([]ondisk.Extent{extent}); err != nil {
		return err
	}

	// The new blocks are zeroed, every one, and the high-water mark set
	// past them all, as VMS keeps a directory: a directory VMS 7.3 made
	// with /ALLOCATION=4 has its high-water mark at 5, with one block in
	// use. Nothing past the end of file is ever read as entries (List stops
	// at UsedBlocks), but zeros there are what VMS would find.
	zero := make([]byte, ondisk.BlockSize)
	for i := uint32(0); i < extent.Count; i++ {
		if err := container.WriteBlock(extent.StartLBN+i, zero); err != nil {
			return fmt.Errorf("zeroing the directory's new block %d: %w", i+1, err)
		}
	}

	h := d.Header
	h.RecordAttributes.HighestBlock = extent.Count
	h.FileCharacteristics |= ondisk.FchContig
	h.HighWaterMark = extent.Count + 1

	decoded, err := writeHeader(d.Device, container, h.Fid.Number(), h, areas)
	if err != nil {
		return fmt.Errorf("moving the directory to LBN %d: %w", extent.StartLBN, err)
	}

	for _, e := range old {
		if err := bm.MarkFree(e); err != nil {
			return fmt.Errorf("freeing the directory's old blocks: %w", err)
		}
	}

	d.Header = decoded
	d.Extents = []ExtentLocation{{Extent: extent, Rvn: d.Device.Rvn}}

	return nil
}

// Remove deletes one specific (name, version) entry from the directory --
// the mirror image of Insert. As VMS does, it takes the entry out of the
// one block that holds it and writes only that block; a block left with
// no entries is dropped, the blocks after it moving down one, and the
// end of file moves back. Blocks are not merged, so Remove never needs
// more space than the directory already has.
//
// Name matching is case-insensitive, matching every other lookup in this
// package (List/Lookup/NextVersion). Unlike Lookup, version 0 is never
// accepted here as a "highest version" convenience -- an exact version is
// always required, so a caller can never remove the wrong version by
// relying on an implicit default. (The DELETE command, docs/PHASE-03.md
// subtask 4, enforces the same rule one layer up: a bare "DELETE name"
// with no version at all is rejected before it ever reaches here.)
// Removing a (name, version) that isn't present is reported as an error,
// leaving the directory's on-disk content untouched.
//
// bm and ib are the volume's storage- and index-file bitmap caches (see
// OpenBitmap/OpenIndexBitmap) -- they're threaded through purely to keep
// this method's signature symmetric with Insert's (which does consult
// them, to Extend the directory when it needs to grow); Remove itself
// never needs to allocate anything, since removing entries never needs
// more space than the directory already has.
func (d *Directory) Remove(name string, version uint16, bm *Bitmap, ib *IndexBitmap) error {
	if version == 0 {
		return fmt.Errorf("volume: removing %s: a specific version is required (0 is not a valid version)", name)
	}

	container, ok := d.Device.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: removing %s;%d: device is not open for write", name, version)
	}

	blocks, err := d.blockEntries()
	if err != nil {
		return fmt.Errorf("volume: removing %s;%d: %w", name, version, err)
	}

	k, at := -1, -1

	for i, block := range blocks {
		for j, e := range block {
			if strings.EqualFold(e.Name, name) && e.Version == version {
				k, at = i, j

				break
			}
		}

		if k >= 0 {
			break
		}
	}

	if k < 0 {
		return fmt.Errorf("volume: removing %s;%d: not found", name, version)
	}

	blocks[k] = append(blocks[k][:at:at], blocks[k][at+1:]...)

	if len(blocks[k]) > 0 || len(blocks) == 1 {
		// The block keeps its place (an empty directory keeps one empty
		// block): only it changes.
		if err := d.writeBlocks(container, blocks, k, k); err != nil {
			return fmt.Errorf("volume: removing %s;%d: %w", name, version, err)
		}

		return nil
	}

	blocks = append(blocks[:k], blocks[k+1:]...)

	if err := d.writeBlocks(container, blocks, k, len(blocks)-1); err != nil {
		return fmt.Errorf("volume: removing %s;%d: %w", name, version, err)
	}

	// One block fewer is used now, so the end of file moves back; the
	// high-water mark doesn't (see recordUsedBlocks). The stale bytes left
	// in the block past the new end are harmless: List's walk stops at
	// UsedBlocks, so they are never read again unless a future Insert
	// overwrites them.
	if err := d.recordUsedBlocks(container, uint32(len(blocks))); err != nil {
		return fmt.Errorf("volume: removing %s;%d: %w", name, version, err)
	}

	return nil
}

// recordUsedBlocks rewrites the directory's own header so that
// File.UsedBlocks/File.isUnwritten correctly reflect that its first
// usedBlocks virtual blocks now hold real, freshly-written content: both
// RecordAttributes.EndOfFileBlock/FirstFreeByte (the logical-size fields
// UsedBlocks reads -- see its own doc comment) and HighWaterMark (the
// isUnwritten guard).
//
// This is the mirror image of Extend's own final header rewrite, which
// updates only HighestBlock and deliberately leaves HighWaterMark alone --
// Extend allocates space without writing anything into it, so leaving
// HighWaterMark behind is what keeps that new space reading back as zero.
// Insert is the opposite case: every block up to usedBlocks was just
// overwritten with real directory content, so HighWaterMark must advance to
// match, or a later Directory.List/File.ReadBlock would wrongly treat that
// freshly-written data as still-unwritten simulated-zero space -- List, in
// particular, would stop reading (or even fail to decode) real entries this
// call just wrote.
//
// Directory blocks are always written out at exactly ondisk.BlockSize bytes
// (see writeBlocks/ondisk.EncodeDirectoryBlock), so the directory's
// real content always ends precisely on a block boundary -- the
// FirstFreeByte-0, EndOfFileBlock-one-past-the-last-real-block convention
// File.UsedBlocks' own doc comment describes.
func (d *Directory) recordUsedBlocks(container diskimage.WritableContainer, usedBlocks uint32) error {
	h := d.Header
	h.RecordAttributes.EndOfFileBlock = usedBlocks + 1
	h.RecordAttributes.FirstFreeByte = 0
	// The high-water mark only ever rises: relocate already zeroed the
	// whole allocation and set it past the end, as VMS has it.
	if h.HighWaterMark < usedBlocks+1 {
		h.HighWaterMark = usedBlocks + 1
	}

	areas, err := existingAreas(h)
	if err != nil {
		return fmt.Errorf("reconstructing existing header content: %w", err)
	}

	decoded, err := writeHeader(d.Device, container, h.Fid.Number(), h, areas)
	if err != nil {
		return fmt.Errorf("recording directory's new logical size: %w", err)
	}

	d.Header = decoded

	return nil
}

// packDirectoryEntries lays entries out across as many 512-byte directory
// blocks as needed, returning each block's entries (one empty block for no
// entries), using ondisk.EncodeDirectoryBlock (subtask 5) as the
// sole authority on what fits in one block -- this function's only job is
// deciding WHICH entries go in which block, exactly the split
// EncodeDirectoryBlock's own doc comment describes ("volume [decides] which
// entries go in which block, and what to do when they don't fit").
//
// A name's versions go in one block while they fit, highest first. A name
// with more than a block can hold goes on in the next, under a name record
// of its own, as a VMS directory's does; DecodeDirectoryBlock and this
// package's List read the blocks back in order, so the versions stay
// highest first.
func packDirectoryEntries(entries []ondisk.DirEntry) ([][]ondisk.DirEntry, error) {
	byName := make(map[string][]ondisk.DirEntry, len(entries))
	names := make([]string, 0, len(entries))

	for _, e := range entries {
		if _, seen := byName[e.Name]; !seen {
			names = append(names, e.Name)
		}

		byName[e.Name] = append(byName[e.Name], e)
	}

	sort.Strings(names)

	var (
		blocks  [][]ondisk.DirEntry
		pending []ondisk.DirEntry
	)

	flush := func() error {
		if len(pending) > 0 {
			blocks = append(blocks, pending)
			pending = nil
		}

		return nil
	}

	for _, name := range names {
		group := byName[name]
		sort.SliceStable(group, func(i, j int) bool { return group[i].Version > group[j].Version })

		for len(group) > 0 {
			n := directoryEntriesFitting(pending, group)
			if n == 0 && len(pending) == 0 {
				return nil, fmt.Errorf("directory entries for %q don't fit in a single %d-byte block", name, ondisk.BlockSize)
			}

			pending = append(pending, group[:n]...)
			group = group[n:]

			if len(group) > 0 {
				if err := flush(); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := flush(); err != nil {
		return nil, err
	}

	if len(blocks) == 0 {
		// Only reachable if entries itself was empty: an empty directory
		// is still a well-formed one block of "no entries" rather than
		// zero blocks.
		blocks = [][]ondisk.DirEntry{nil}
	}

	return blocks, nil
}

// directoryEntriesFitting says how many of group's entries, from its start,
// fit in one block after pending's.
func directoryEntriesFitting(pending, group []ondisk.DirEntry) int {
	for n := len(group); n > 0; n-- {
		candidate := append(append([]ondisk.DirEntry{}, pending...), group[:n]...)
		if _, err := ondisk.EncodeDirectoryBlock(candidate); err == nil {
			return n
		}
	}

	return 0
}
