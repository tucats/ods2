package ondisk

import (
	"encoding/binary"
	"fmt"
)

// A volume with disk quotas has a quota file, [000000]QUOTA.SYS;1, which
// says how many blocks of the volume each owner may have and how many it
// has. It is an ordinary sequential file of fixed-length records (not one
// of the volume's reserved file numbers), one record per owner: the
// "quota file transfer block" of the ACP-QIO interface (the I/O User's
// Reference Manual, section 1.6.8.4, Figure 1-7), which a program reads
// and writes through IO$_ACPCONTROL, has the same layout as the record.
//
// A record is eight little-endian longwords, 32 bytes, so a 512-byte
// block holds 16:
//
//	offset  field (VMS's name)   contents
//	0       DQF$L_FLAGS          bit 0 (DQF$V_ACTIVE) set for an entry in use
//	4       DQF$L_UIC            the owner: a UIC, or a rights identifier's value
//	8       DQF$L_USAGE          blocks the owner has now
//	12      DQF$L_PERMQUOTA      the permanent quota, in blocks
//	16      DQF$L_OVERDRAFT      the overdraft beyond it, in blocks
//	20-31   (reserved)           zero
//
// A free slot is all zero: VMS zeroes the whole record when an entry is
// removed, and the next entry added takes the first free slot (a real
// VMS 7.1 quota file, govax's testdata/dq164). The owner field holds a
// UIC as a header's owner field does (member in the low word, group in
// the high), so [1,4] is %X00010004; an identifier's value (bit 31 set,
// %X80010005) fills the same longword.

// QuotaRecordSize is the size of one quota file record, and
// QuotaRecordsPerBlock how many fit in a block.
const (
	QuotaRecordSize      = 32
	QuotaRecordsPerBlock = BlockSize / QuotaRecordSize
)

// QuotaActive is DQF$V_ACTIVE as a mask: the flag bit that marks a
// record as an entry in use rather than a free slot.
const QuotaActive uint32 = 1

// The [0,0] entry's quotas when a quota file is created: VMS's DISKQUOTA
// CREATE writes [0,0] with a permanent quota of 1000 and an overdraft of
// 100 (testdata/dq164). [0,0]'s entry is the template for the quotas a
// new entry gets when none are given.
const (
	DefaultPermQuota = 1000
	DefaultOverdraft = 100
)

// QuotaRecord is one quota file record, decoded.
type QuotaRecord struct {
	// Flags is DQF$L_FLAGS; QuotaActive marks an entry in use.
	Flags uint32

	// Owner is the UIC (or identifier) the entry is for.
	Owner Uic

	// Usage, PermQuota, and Overdraft are blocks: what the owner has,
	// what it may have, and how far an open file may take it past that.
	Usage     uint32
	PermQuota uint32
	Overdraft uint32

	// Reserved is the record's last twelve bytes, kept as they were read
	// so that a record decoded and encoded again is the same bytes. VMS
	// writes them zero.
	Reserved [12]byte
}

// Active reports whether r is an entry in use, not a free slot.
func (r QuotaRecord) Active() bool {
	return r.Flags&QuotaActive != 0
}

// DecodeQuotaRecord decodes a record from the first QuotaRecordSize bytes
// of b.
func DecodeQuotaRecord(b []byte) (QuotaRecord, error) {
	if len(b) < QuotaRecordSize {
		return QuotaRecord{}, fmt.Errorf("ondisk: quota record requires %d bytes, got %d", QuotaRecordSize, len(b))
	}

	r := QuotaRecord{
		Flags:     binary.LittleEndian.Uint32(b[0:4]),
		Owner:     UicFromValue(binary.LittleEndian.Uint32(b[4:8])),
		Usage:     binary.LittleEndian.Uint32(b[8:12]),
		PermQuota: binary.LittleEndian.Uint32(b[12:16]),
		Overdraft: binary.LittleEndian.Uint32(b[16:20]),
	}

	copy(r.Reserved[:], b[20:32])

	return r, nil
}

// EncodeQuotaRecord encodes r as its QuotaRecordSize bytes, the inverse
// of DecodeQuotaRecord.
func EncodeQuotaRecord(r QuotaRecord) []byte {
	b := make([]byte, QuotaRecordSize)
	binary.LittleEndian.PutUint32(b[0:4], r.Flags)
	binary.LittleEndian.PutUint32(b[4:8], r.Owner.Value())
	binary.LittleEndian.PutUint32(b[8:12], r.Usage)
	binary.LittleEndian.PutUint32(b[12:16], r.PermQuota)
	binary.LittleEndian.PutUint32(b[16:20], r.Overdraft)
	copy(b[20:32], r.Reserved[:])

	return b
}

// DecodeQuotaBlock decodes the 16 records of one quota file block, free
// slots included.
func DecodeQuotaBlock(b []byte) ([]QuotaRecord, error) {
	if len(b) < BlockSize {
		return nil, fmt.Errorf("ondisk: quota block requires %d bytes, got %d", BlockSize, len(b))
	}

	records := make([]QuotaRecord, QuotaRecordsPerBlock)

	for i := range records {
		r, err := DecodeQuotaRecord(b[i*QuotaRecordSize:])
		if err != nil {
			return nil, err
		}

		records[i] = r
	}

	return records, nil
}

// Value is u as the longword a header's owner field or a quota record
// holds: the group in the high word, the member in the low.
func (u Uic) Value() uint32 {
	return uint32(u.Group)<<16 | uint32(u.Member)
}

// UicFromValue is the Uic whose Value is v.
func UicFromValue(v uint32) Uic {
	return Uic{Group: uint16(v >> 16), Member: uint16(v)}
}

// IsIdentifier reports whether u is a rights identifier's value rather
// than a UIC: an identifier has bit 31 set (so its "group" is %X8000 or
// above, past any UIC group). A general identifier with the Resource
// attribute may own files, and then has a quota entry of its own.
func (u Uic) IsIdentifier() bool {
	return u.Group&0x8000 != 0
}
