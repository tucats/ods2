package rms

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/tucats/ods2/ondisk"
	"github.com/tucats/ods2/volume"
)

// ErrCorruptRecord is returned by Reader.Next when a record's on-disk
// framing is self-inconsistent — e.g. a VAR/VFC record's length prefix
// claims more bytes than the file actually has left, or a STREAM (CRLF)
// file has a lone '\r' with no following '\n'. This means the file's data
// is truncated or corrupted, which is a different situation from a
// successful read simply running out of records: that case returns
// io.EOF instead, with no error wrapped in it.
//
// Callers that want to recover as much of a corrupt file as possible
// (mirroring the reference implementation's own "switch to raw/binary
// mode and keep going" behavior) can catch this with errors.Is and fall
// back to reading the file's remaining data directly via volume.File.
// ReadBlock; Reader itself doesn't do this automatically, since that
// recovery policy — and how to report it to a user — belongs with the
// caller (ultimately, the `copy` command), not with this package.
var ErrCorruptRecord = errors.New("rms: corrupt record")

// ErrRecordTooBig is what Next returns, with the record's first bytes, for
// a stream record longer than the Reader's MaxRecord (SetMaxRecord): the
// record is cut there, and the rest of it, up to its delimiter, is passed
// over without being kept, so the next call reads the record after it.
// RMS's $GET can't return a record longer than its buffer either
// (RMS$_RTB); the caller says what that means for it.
var ErrRecordTooBig = errors.New("rms: record too large")

// ErrNotSequential is what NewReader, NewReaderFrom, and NewWriter return
// for a file whose organization isn't sequential. A relative or indexed
// file's blocks aren't a sequence of records: its buckets, cells, and
// control bytes are for RMS's own code to read, by block.
var ErrNotSequential = errors.New("rms: not a sequential file")

// Reader reads successive records from an open volume.File, dispatching
// on the file's record format (ondisk.RecordFormat) the way VMS's RMS
// $GET service would: Fixed records are constant-size chunks with no
// framing at all; Variable and VFC records are prefixed with a 2-byte
// length; the Stream formats have no length prefix and are instead
// delimited by scanning for a line-ending byte sequence, like an ordinary
// Unix or Windows text file.
type Reader struct {
	stream *blockStream
	format ondisk.RecordFormat

	fixedSize int // for RecordFormatFixed/Undefined: the size of every record

	// noSpan is set for a fixed-length record file whose records don't
	// cross blocks (ondisk.AttrNoSpan).
	noSpan bool

	// recordOffset is where the record Next last returned starts.
	recordOffset int64

	// maxRecord is the longest stream record Next returns whole, 0 for no
	// limit (SetMaxRecord).
	maxRecord int
}

// SetMaxRecord sets the longest stream record Next returns whole: n bytes,
// or no limit for 0 (a new Reader's). A stream record has no length of its
// own, only a delimiter, so without a limit one with no delimiter is the
// whole rest of the file, held in memory at once: a file of 500 MB with no
// line feed is one record of 500 MB (govax's SECURITY.md, survey 2, S2-9).
// A longer record is cut at n bytes, with ErrRecordTooBig. Variable,
// VFC, and fixed records carry their sizes, words, and aren't affected.
func (r *Reader) SetMaxRecord(n int) {
	r.maxRecord = max(n, 0)
}

// RecordOffset is the byte offset in the file at which the record Next
// last returned starts: its framing (a length word, for Variable and
// VFC records) included. RMS names a sequential file's record by it, as
// its record's file address (RFA): the virtual block holding that byte
// (offset/512+1) and the byte's offset in it.
func (r *Reader) RecordOffset() int64 {
	return r.recordOffset
}

// Offset is the byte offset in the file at which the next record Next
// reads starts.
func (r *Reader) Offset() int64 {
	return r.stream.offset()
}

// SeekTo moves the Reader so the next record Next reads starts at byte
// offset off: a record's RecordOffset, to read it again, or one past
// it. Whatever the Reader had read ahead is dropped, so Next reads the
// file's blocks afresh (another writer may have changed them). It
// doesn't check that a record starts at off (not io.Seeker's Seek, which
// takes a whence and returns an error).
func (r *Reader) SeekTo(off int64) {
	r.stream.seek(off)
}

// NewReader creates a Reader over f's contents, starting at its first
// record.
func NewReader(f *volume.File) (*Reader, error) {
	return newReader(f, f.Header.RecordAttributes, func() int64 { return FileByteLength(f.Header.RecordAttributes) })
}

// NewReaderFrom creates a Reader over the data in src, a file whose record
// attributes are attr, starting at its first record: the records of a
// file no volume holds, such as one saved in a BACKUP save set
// (BytesSource). attr's end of file (FileByteLength) is where the data
// ends.
func NewReaderFrom(src BlockSource, attr ondisk.RecAttr) (*Reader, error) {
	length := FileByteLength(attr)

	return newReader(src, attr, func() int64 { return length })
}

// newReader is NewReader and NewReaderFrom: a Reader of src, whose data
// is attr's format and ends where limit says, read again each time the
// Reader reaches it.
func newReader(src BlockSource, attr ondisk.RecAttr, limit func() int64) (*Reader, error) {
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

	return &Reader{
		stream:    newBlockStream(src, limit),
		format:    attr.Format,
		fixedSize: int(attr.MaxRecordSize),
		noSpan:    attr.Attributes&ondisk.AttrNoSpan != 0,
	}, nil
}

// FixedRecordSpace is how many bytes a fixed-length record of size bytes
// takes in a sequential file: its size, rounded up to a word. VMS 7.1's RMS
// wrote records of 5 bytes at offsets 0, 6, and 12, its end of file after
// the last one's pad byte (testdata/for81 in govax).
func FixedRecordSpace(size int) int {
	return (size + 1) &^ 1
}

// FixedRecordOffset is the byte offset of record number (the first is 1) in
// a sequential file of fixed-length records with attributes attr: laid end to
// end, or with ondisk.AttrNoSpan each block holding as many as fit whole.
func FixedRecordOffset(attr ondisk.RecAttr, number uint32) int64 {
	space := int64(FixedRecordSpace(int(attr.MaxRecordSize)))
	index := int64(number) - 1

	if attr.Attributes&ondisk.AttrNoSpan != 0 && space <= ondisk.BlockSize {
		perBlock := ondisk.BlockSize / space

		return index/perBlock*ondisk.BlockSize + index%perBlock*space
	}

	return index * space
}

// FileByteLength computes a file's exact valid length in bytes from its
// record attributes. EndOfFileBlock is the (1-based) virtual block number
// of the last block containing real data, and FirstFreeByte is how far
// into that block the real data extends; a file with EndOfFileBlock 0 has
// no data at all. This is generally shorter than the file's full
// allocated size in whole blocks (volume.File.Blocks()), since the last
// allocated block is typically only partly used.
//
// Exported for callers that need a file's exact byte length without
// going through per-format record parsing at all — a raw/binary copy
// mode, for instance, which reads a file's bytes directly via
// volume.File.ReadBlock rather than via this package's Reader.
func FileByteLength(attr ondisk.RecAttr) int64 {
	if attr.EndOfFileBlock == 0 {
		return 0
	}

	return int64(attr.EndOfFileBlock-1)*ondisk.BlockSize + int64(attr.FirstFreeByte)
}

// Next reads and returns the next record's raw bytes. For VFC records,
// this includes the record's leading carriage-control bytes (see
// FormatVFCRecord to interpret them) — the number of such bytes is given
// by the file's RecordAttributes.VfcSize.
//
// Next returns io.EOF, with no other error, once every record has been
// read; see ErrCorruptRecord for how a truncated or corrupt trailing
// record is reported instead.
func (r *Reader) Next() ([]byte, error) {
	switch {
	case r.format == ondisk.RecordFormatVariable || r.format == ondisk.RecordFormatVFC:
		r.skipEndOfRecords()
	case r.format == ondisk.RecordFormatFixed && r.noSpan:
		r.skipUnusedSpace()
	}

	start := r.stream.offset()

	rec, err := r.next()
	if err == nil || errors.Is(err, ErrRecordTooBig) {
		r.recordOffset = start
	}

	return rec, err
}

// next is Next's work, by record format.
func (r *Reader) next() ([]byte, error) {
	switch r.format {
	case ondisk.RecordFormatFixed, ondisk.RecordFormatUndefined:
		return r.nextFixed()
	case ondisk.RecordFormatVariable, ondisk.RecordFormatVFC:
		return r.nextVariable()
	case ondisk.RecordFormatStreamLF:
		return r.nextStream(streamDelimLF)
	case ondisk.RecordFormatStreamCR:
		return r.nextStream(streamDelimCR)
	case ondisk.RecordFormatStreamCRLF:
		return r.nextStream(streamDelimCRLF)
	default:
		// Unreachable: NewReader already rejected any other format.
		return nil, fmt.Errorf("rms: unsupported record format %v", r.format)
	}
}

func (r *Reader) nextFixed() ([]byte, error) {
	if r.fixedSize <= 0 {
		// A zero (or nonsensical negative) fixed record size can never
		// be satisfied by a real record, but blockStream.ReadFull(0)
		// trivially "succeeds" with an empty read every time — with no
		// way to ever detect end of file, that would make Next() loop
		// forever producing empty records instead of terminating. This
		// happens in practice for a file whose header was never fully
		// populated (RecordAttributes.MaxRecordSize left at its zero
		// value), which in turn means it has no data to read anyway.
		return nil, io.EOF
	}

	data, err := r.stream.ReadFull(r.fixedSize)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// The end of file falls inside the last record, as VMS's own
		// FORRTL.EXE's does (FIX 512, its end of file mid-block). VMS
		// 7.1's $GET returns the whole record, the bytes past the end of
		// file as the blocks hold them (govax's testdata/for81, round 3:
		// FIX 24, one block, a 22nd record of 8 bytes and 16 zeros).
		return r.stream.readPastEnd(r.fixedSize), nil
	}

	if err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}

		return nil, fmt.Errorf("%w: fixed-length record: %v", ErrCorruptRecord, err)
	}

	// A record of odd length has a pad byte, so the next starts on a word.
	if r.format == ondisk.RecordFormatFixed && r.fixedSize%2 != 0 {
		if _, err := r.stream.ReadFull(1); err != nil && err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: alignment padding byte: %v", ErrCorruptRecord, err)
		}
	}

	return data, nil
}

// skipUnusedSpace moves past what's left of a block too small for a
// fixed-length record, when records don't cross blocks. A record longer
// than a block can't be helped: it starts where it is.
func (r *Reader) skipUnusedSpace() {
	space := FixedRecordSpace(r.fixedSize)
	offset := r.stream.offset()
	used := int(offset % ondisk.BlockSize)

	if space <= ondisk.BlockSize && used != 0 && used+space > ondisk.BlockSize {
		r.stream.seek(offset - int64(used) + ondisk.BlockSize)
	}
}

// nextVariable reads one Variable or VFC record: a 2-byte little-endian
// length, that many bytes of data, and — if the length is odd — one
// filler byte to keep the next record's length prefix on an even offset
// (the same padding-to-even convention ondisk's directory records use).
// VFC's leading carriage-control bytes are simply part of the record's
// declared length, from this function's point of view; splitting them
// out is left to the caller.
// skipEndOfRecords passes over each endOfRecords length word ahead: it
// says the block holds no more records, so the next one starts at the
// next block (a file written with FAB$M_BLK, whose records don't span
// blocks, or the end of a block RMS stopped writing in). Anything else
// is left to be read.
func (r *Reader) skipEndOfRecords() {
	for {
		word := r.stream.peek(2)
		if word == nil || binary.LittleEndian.Uint16(word) != endOfRecords {
			return
		}

		r.stream.seek((r.stream.offset()/ondisk.BlockSize + 1) * ondisk.BlockSize)
	}
}

func (r *Reader) nextVariable() ([]byte, error) {
	lengthBytes, err := r.stream.ReadFull(2)
	if err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}

		return nil, fmt.Errorf("%w: record length prefix: %v", ErrCorruptRecord, err)
	}

	length := int(binary.LittleEndian.Uint16(lengthBytes))

	data, err := r.stream.ReadFull(length)
	if err != nil {
		return nil, fmt.Errorf("%w: record body (declared length %d): %v", ErrCorruptRecord, length, err)
	}

	if length%2 != 0 {
		if _, err := r.stream.ReadFull(1); err != nil {
			return nil, fmt.Errorf("%w: alignment padding byte: %v", ErrCorruptRecord, err)
		}
	}

	return data, nil
}

// streamDelim identifies which byte sequence terminates a record in one
// of the three Stream record formats.
type streamDelim int

const (
	streamDelimLF   streamDelim = iota // RecordFormatStreamLF: '\n'
	streamDelimCR                      // RecordFormatStreamCR: '\r'
	streamDelimCRLF                    // RecordFormatStreamCRLF ("STREAM"): '\r' '\n'
)

// nextStream reads one record from a Stream-format file: bytes up to (but
// not including) the next delimiter. Unlike Variable/VFC, there is no
// length prefix at all — a stream file is just ordinary delimited text,
// the same shape as a Unix or Windows text file.
//
// STREAM (CR LF) follows the OpenVMS RMS Reference Manual (FAB$C_STM,
// and $GET's "Input from Stream Format Files"): a record ends at CR LF,
// LF, VT, or FF, and null bytes before a record are ignored. CR LF isn't
// part of the record; any of the others is, as the record's last byte
// (VMS 7.3 returns a lone LF as a one-byte record). A CR not followed by
// LF is data.
func (r *Reader) nextStream(kind streamDelim) ([]byte, error) {
	var record []byte

	// over is set once the record has passed the Reader's limit: its bytes
	// after that are read to find its end, not kept (SetMaxRecord).
	over := false

	done := func(rec []byte) ([]byte, error) {
		if over {
			return rec, ErrRecordTooBig
		}

		return rec, nil
	}

	for {
		b, err := r.stream.ReadByte()
		if err != nil {
			if err == io.EOF {
				if len(record) == 0 {
					return nil, io.EOF
				}
				// The file's last record has no trailing delimiter.
				// That's normal for a stream file — nothing requires a
				// final line ending — not corruption.
				return done(record)
			}

			return nil, fmt.Errorf("%w: %v", ErrCorruptRecord, err)
		}

		switch kind {
		case streamDelimLF:
			if b == '\n' {
				return done(record)
			}
		case streamDelimCR:
			if b == '\r' {
				return done(record)
			}
		case streamDelimCRLF:
			switch b {
			case 0:
				if len(record) == 0 {
					continue // a leading null
				}
			case '\r':
				next, err := r.stream.ReadByte()
				if err == nil && next == '\n' {
					return done(record)
				}

				if err == nil {
					r.stream.seek(r.stream.offset() - 1) // data: look at it again
				}
			case '\n', '\v', '\f':
				if over {
					return done(record)
				}

				return append(record, b), nil
			}
		}

		if r.maxRecord > 0 && len(record) >= r.maxRecord {
			over = true

			continue
		}

		record = append(record, b)
	}
}
