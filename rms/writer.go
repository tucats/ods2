package rms

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/tucats/ods2/ondisk"
	"github.com/tucats/ods2/volume"
)

// Writer writes successive records to an open, writable volume.File — the
// write-side counterpart to Reader, dispatching on the file's record
// format (ondisk.RecordFormat) the same way Reader.Next() does: Fixed
// records are written as constant-size chunks with no framing; Variable
// and VFC records are prefixed with a 2-byte length; the Stream formats
// have no length prefix and are instead delimited by appending a
// line-ending byte sequence after each record, matching how nextStream
// reads them back.
//
// A Writer only ever appends: it has no notion of overwriting an existing
// record. One from NewWriter starts at the file's first byte (writing a
// brand-new file, or replacing an existing file's content from its very
// first byte); one from NewAppender starts at the file's end of file.
// SetShared makes it follow other writers' appends (see SetShared).
type Writer struct {
	file   *volume.File
	format ondisk.RecordFormat

	fixedSize int // for RecordFormatFixed/Undefined: the required size of every record

	// noSpan is set when records don't cross blocks (ondisk.AttrNoSpan).
	noSpan bool

	// buf holds bytes that have been framed (length-prefixed, delimited,
	// ...) but not yet written to disk -- always fewer than
	// ondisk.BlockSize bytes, since append flushes a full block out to the
	// underlying File as soon as one accumulates.
	buf []byte

	// vbn is the next virtual block Writer will hand to volume.File.
	// WriteBlock once buf next fills a whole block.
	vbn uint32

	closed bool

	// shared is set by SetShared: the file has other writers or readers
	// (volume.Access), so every Put goes at the file's end of file as it
	// is then, and is on the disk, with the end of file moved past it,
	// before Put returns.
	shared bool

	// recordOffset is where the record Put last wrote starts.
	recordOffset int64
}

// RecordOffset is the byte offset in the file at which the record Put
// last wrote starts (see Reader.RecordOffset): for a shared Writer, where
// the file's end of file was when it was put.
func (w *Writer) RecordOffset() int64 {
	return w.recordOffset
}

// NewWriter creates a Writer that appends records to f, starting at f's
// first virtual block. f must already be armed for writing (via
// volume.File.OpenForWrite or volume.Volume.CreateFile) — Writer itself
// never arms a File, matching how volume.File.WriteBlock reports a clear
// error rather than panicking if that step was skipped.
func NewWriter(f *volume.File) (*Writer, error) {
	attr := f.Header.RecordAttributes

	if attr.Format.Organization() != ondisk.OrganizationSequential {
		return nil, ErrNotSequential
	}

	switch attr.Format {
	case ondisk.RecordFormatFixed, ondisk.RecordFormatUndefined,
		ondisk.RecordFormatVariable, ondisk.RecordFormatVFC,
		ondisk.RecordFormatStreamCRLF, ondisk.RecordFormatStreamLF, ondisk.RecordFormatStreamCR:
		// recognized

	default:
		return nil, fmt.Errorf("rms: unsupported record format %v", attr.Format)
	}

	return &Writer{
		file:      f,
		format:    attr.Format,
		fixedSize: int(attr.MaxRecordSize),
		noSpan:    attr.Attributes&ondisk.AttrNoSpan != 0,
		vbn:       1,
	}, nil
}

// NewAppender is NewWriter for adding records to the end of a file that
// already has some: the Writer starts at f's end of file, with the
// partly used last block's data read back in, so the first record goes
// right after the last one (what RMS does for a stream connected with
// RAB$V_EOF).
func NewAppender(f *volume.File) (*Writer, error) {
	w, err := NewWriter(f)
	if err != nil {
		return nil, err
	}

	if err := w.seek(FileByteLength(f.Header.RecordAttributes)); err != nil {
		return nil, err
	}

	return w, nil
}

// SetShared turns sharing on or off. A shared Writer puts each record at
// the file's end of file as it is when Put is called, which another
// Writer of the same (shared) file may have moved, and writes the record
// through before returning: its block is on the disk and the file's end
// of file is past it (volume.File.SetEndOfFile), so other readers and
// writers see it at once. That is how RMS lets several processes append
// to one sequential file without overwriting each other's records.
func (w *Writer) SetShared(shared bool) {
	w.shared = shared
}

// offset is the byte offset in the file at which the next record goes.
func (w *Writer) offset() int64 {
	return int64(w.vbn-1)*ondisk.BlockSize + int64(len(w.buf))
}

// seek moves the Writer to byte offset in the file, reading back the
// data before it in that offset's block, so the block can be rewritten
// whole.
func (w *Writer) seek(offset int64) error {
	w.vbn = uint32(offset/ondisk.BlockSize) + 1
	w.buf = w.buf[:0]

	if partial := offset % ondisk.BlockSize; partial > 0 {
		block := make([]byte, ondisk.BlockSize)
		if err := w.file.ReadBlock(w.vbn, block); err != nil {
			return fmt.Errorf("rms: reading virtual block %d: %w", w.vbn, err)
		}

		w.buf = append(w.buf, block[:partial]...)
	}

	return nil
}

// Reload reads again from the disk the bytes of the partly filled block the
// Writer holds, keeping its place: what a caller does after writing in place
// over records the Writer had already written (RMS's $UPDATE), which the
// Writer's copy would otherwise put back at its next Flush or Close. Records
// the Writer holds that aren't on the disk yet are lost, so Flush first.
func (w *Writer) Reload() error {
	if w.closed {
		return fmt.Errorf("rms: Reload after Close")
	}

	return w.seek(w.offset())
}

// Flush writes the partly filled last block, if there is one, and sets
// the file's end of file (in memory: volume.File.SetEndOfFile) to just
// past the last record, without closing the Writer. RMS's $FLUSH, and
// what a shared Writer does after every Put; the file's header reaches
// the disk with volume.File.WriteAttributes or the last deaccess.
func (w *Writer) Flush() error {
	if w.closed {
		return fmt.Errorf("rms: Flush after Close")
	}

	// A shared Writer's records are on the disk already (Put wrote them
	// through); if another writer has appended since, this one's buffered
	// block is out of date, and writing it would undo that append.
	if w.shared && FileByteLength(w.file.Header.RecordAttributes) != w.offset() {
		return nil
	}

	return w.flush()
}

// flush is Flush's work: the partial block written, the end of file set
// to the Writer's position.
func (w *Writer) flush() error {

	if len(w.buf) > 0 {
		if err := w.file.WriteBlock(w.vbn, w.finalBlock()); err != nil {
			return fmt.Errorf("rms: writing virtual block %d: %w", w.vbn, err)
		}
	}

	offset := w.offset()
	w.file.SetEndOfFile(uint32(offset/ondisk.BlockSize)+1, uint16(offset%ondisk.BlockSize))

	return nil
}

// Put writes one record. Its framing (or lack of it) depends entirely on
// the file's record format, exactly mirroring how Reader.Next() would read
// the same bytes back: for RecordFormatVFC, record must include its
// leading carriage-control bytes (see FormatVFCRecord), the same
// convention Reader.Next() documents for what it returns.
//
// Put returns an error, and leaves the file's on-disk content unspecified
// for records already written by earlier successful Put calls in this
// Writer, if called after Close.
func (w *Writer) Put(record []byte) error {
	if w.closed {
		return fmt.Errorf("rms: Put called on a Writer that has already been Closed")
	}

	if w.shared {
		// Another writer may have moved the end of file, or changed the
		// bytes of the last, partial block in place, since this Writer
		// last wrote: start again from the file as it is now.
		if err := w.seek(FileByteLength(w.file.Header.RecordAttributes)); err != nil {
			return err
		}
	}

	// A record that can't be written (its block refused by a disk quota,
	// or by a full volume) isn't written at all, as VMS's RMS leaves it:
	// the Writer goes back to where it was, so the next Put starts the
	// record again in the same place. Blocks written past that point
	// meanwhile lie beyond the end of file.
	savedVBN, savedBuf := w.vbn, append([]byte(nil), w.buf...)

	undo := func(err error) error {
		w.vbn, w.buf = savedVBN, append(w.buf[:0], savedBuf...)

		return err
	}

	if err := w.startRecord(record); err != nil {
		return undo(err)
	}

	start := w.offset()

	if err := w.put(record); err != nil {
		return undo(err)
	}

	w.recordOffset = start

	if w.shared {
		return w.flush()
	}

	return nil
}

// ErrSpansBlock is what Put returns for a record that doesn't fit in a block,
// in a file whose records don't cross blocks.
var ErrSpansBlock = errors.New("rms: record longer than a block in a file whose records don't span blocks")

// startRecord moves a no-span Writer to the next block if record won't fit in
// this one. A fixed-length file's size was its create's business, and a record
// longer than a block starts where it is. The rest of the block is what
// finalBlock leaves there.
func (w *Writer) startRecord(record []byte) error {
	var need int

	switch w.format {
	case ondisk.RecordFormatVariable, ondisk.RecordFormatVFC:
		need = 2 + FixedRecordSpace(len(record))
		if w.noSpan && need > ondisk.BlockSize {
			return ErrSpansBlock
		}
	case ondisk.RecordFormatFixed:
		if need = FixedRecordSpace(len(record)); need > ondisk.BlockSize {
			return nil
		}
	default:
		return nil
	}

	if !w.noSpan || len(w.buf) == 0 || len(w.buf)+need <= ondisk.BlockSize {
		return nil
	}

	if err := w.file.WriteBlock(w.vbn, w.finalBlock()); err != nil {
		return fmt.Errorf("rms: writing virtual block %d: %w", w.vbn, err)
	}

	w.vbn++
	w.buf = w.buf[:0]

	return nil
}

// put frames and appends one record (Put's work, without sharing).
func (w *Writer) put(record []byte) error {
	switch w.format {
	case ondisk.RecordFormatFixed, ondisk.RecordFormatUndefined:
		return w.putFixed(record)
	case ondisk.RecordFormatVariable, ondisk.RecordFormatVFC:
		return w.putVariable(record)
	case ondisk.RecordFormatStreamLF:
		return w.putStream(record, streamDelimLF)
	case ondisk.RecordFormatStreamCR:
		return w.putStream(record, streamDelimCR)
	case ondisk.RecordFormatStreamCRLF:
		return w.putStream(record, streamDelimCRLF)
	default:
		// Unreachable: NewWriter already rejected any other format.
		return fmt.Errorf("rms: unsupported record format %v", w.format)
	}
}

// endOfRecords is the record length VMS's RMS writes after a block's last
// variable-length record when the block has room for it: 0xFFFF, which
// no record can have (RMS's longest is 32767 bytes), says there are no
// more records in this block. Reader.nextVariable skips to the next
// block when it reads one.
const endOfRecords = 0xFFFF

// finalBlock is the partly filled block buf holds, padded with zeros to
// a whole block. For a Variable or VFC file, the two bytes after the
// last record, if the block has them, are endOfRecords, as VMS's RMS
// leaves them (VMS 7.3's DUMP/BLOCK of a file DCL's OPEN/WRITE made). The
// file's end of file stays before them, so a reader stops there anyway,
// and the next record appended goes over them.
func (w *Writer) finalBlock() []byte {
	block := make([]byte, ondisk.BlockSize)
	copy(block, w.buf)

	variable := w.format == ondisk.RecordFormatVariable || w.format == ondisk.RecordFormatVFC
	if variable && len(w.buf) <= ondisk.BlockSize-2 {
		binary.LittleEndian.PutUint16(block[len(w.buf):], endOfRecords)
	}

	return block
}

// putFixed writes one Fixed/Undefined-format record: exactly fixedSize
// bytes, and for Fixed a pad byte after an odd number of them, as
// Reader.nextFixed reads a record back.
func (w *Writer) putFixed(record []byte) error {
	if w.fixedSize <= 0 {
		return fmt.Errorf("rms: file's record attributes don't define a usable fixed record size (MaxRecordSize %d)", w.fixedSize)
	}

	if len(record) != w.fixedSize {
		return fmt.Errorf("rms: fixed-format record must be exactly %d bytes, got %d", w.fixedSize, len(record))
	}

	if err := w.append(record); err != nil {
		return err
	}

	if w.format == ondisk.RecordFormatFixed && len(record)%2 != 0 {
		return w.append([]byte{0})
	}

	return nil
}

// putVariable writes one Variable or VFC record: a 2-byte little-endian
// length, the record's bytes, and — if the length is odd — one filler byte
// to keep the next record's length prefix on an even offset, exactly the
// framing Reader.nextVariable expects. VFC's leading carriage-control
// bytes are simply part of record's length here, matching how
// Reader.Next() documents them as part of what it returns for that
// format.
func (w *Writer) putVariable(record []byte) error {
	if len(record) > 0xFFFF {
		return fmt.Errorf("rms: variable-format record too long: %d bytes exceeds the 2-byte length prefix's 65535-byte limit", len(record))
	}

	length := make([]byte, 2)
	binary.LittleEndian.PutUint16(length, uint16(len(record)))

	if err := w.append(length); err != nil {
		return err
	}

	if err := w.append(record); err != nil {
		return err
	}

	if len(record)%2 != 0 {
		return w.append([]byte{0})
	}

	return nil
}

// putStream writes one Stream-format record: record's bytes followed by
// kind's delimiter, with no length prefix — the same shape
// Reader.nextStream scans for. A delimiter is appended after every record,
// including the last one Put is ever called with; Reader.nextStream
// doesn't require a trailing delimiter on a file's last record, so this is
// simply the plainest way to write one, not something a reader depends on.
func (w *Writer) putStream(record []byte, kind streamDelim) error {
	if err := w.append(record); err != nil {
		return err
	}

	return w.append(streamDelimBytes(kind))
}

// streamDelimBytes is the byte sequence putStream appends after a Stream-
// format record, the write-side mirror of the byte(s) nextStream scans
// for.
func streamDelimBytes(kind streamDelim) []byte {
	switch kind {
	case streamDelimLF:
		return []byte{'\n'}
	case streamDelimCR:
		return []byte{'\r'}
	case streamDelimCRLF:
		return []byte{'\r', '\n'}
	default:
		// Unreachable: kind is always one of the three constants above,
		// all handled.
		return nil
	}
}

// append accumulates data into buf, flushing every full ondisk.BlockSize
// chunk out to the underlying File via WriteBlock as soon as one is
// available — the same "write straight through, no caching for file data"
// policy volume.File.WriteBlock itself documents. Any leftover partial
// block stays buffered until either a later append fills it out or Close
// pads and flushes it.
func (w *Writer) append(data []byte) error {
	w.buf = append(w.buf, data...)

	for len(w.buf) >= ondisk.BlockSize {
		if err := w.file.WriteBlock(w.vbn, w.buf[:ondisk.BlockSize]); err != nil {
			return fmt.Errorf("rms: writing virtual block %d: %w", w.vbn, err)
		}

		w.vbn++

		remaining := len(w.buf) - ondisk.BlockSize
		copy(w.buf, w.buf[ondisk.BlockSize:])
		w.buf = w.buf[:remaining]
	}

	return nil
}

// Close flushes any buffered-but-not-yet-written partial final block (zero-
// padded out to ondisk.BlockSize, the same padding a slack block anywhere
// else in this project's files carries) and finalizes the underlying
// File's RecordAttributes.EndOfFileBlock/FirstFreeByte to the Writer's
// exact byte length — via volume.File.CloseWithFinalByte, not File.Close's
// own whole-block convention, since a record's framing routinely ends
// partway through a block.
//
// Close is idempotent — calling it again after it has already run is a
// no-op — so callers can defer Close unconditionally.
//
// A shared Writer's Close is its Flush: the file's end of file belongs to
// all its writers, and its header is written by its last deaccess
// (volume.Access.Deaccess), not by one Writer.
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}

	if w.shared {
		err := w.Flush()
		w.closed = true

		return err
	}

	w.closed = true

	finalByte := len(w.buf)
	if finalByte > 0 {
		if err := w.file.WriteBlock(w.vbn, w.finalBlock()); err != nil {
			return fmt.Errorf("rms: writing final virtual block %d: %w", w.vbn, err)
		}
	}

	if err := w.file.CloseWithFinalByte(uint16(finalByte)); err != nil {
		return fmt.Errorf("rms: closing file %v: %w", w.file.Header.Fid, err)
	}

	return nil
}
