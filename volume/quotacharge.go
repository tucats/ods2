package volume

import (
	"errors"

	"github.com/tucats/ods2/ondisk"
)

// This file is how a volume with disk quotas (quota.go) charges each
// owner for the blocks its files take, as they are taken.
//
// # The keeper
//
// A Device whose Quotas field is set has its quotas on: every path in
// this package that gives a file blocks or a header, or takes them back,
// tells the keeper first. That is CreateHeader (a new header), Extend and
// a file growing by WriteBlock (blocks, and a header for each extension
// segment), a directory's first blocks and its growth, the quota file's
// own growth, Truncate, the deletion of a file (freeFileStorage, under
// DeleteFile, DeleteHeader, PurgeVersions, a version limit, and the last
// Deaccess of a file deleted while open), and UpdateHeader giving a file
// to another owner. No path allocates uncharged, whoever calls it.
//
// The keeper decides. It is told what is asked (a QuotaCharge: the kind
// of charge, the owner, the blocks, and who is asking) and grants all of
// it, some of it (an extend cut to what the owner has left), or none (an
// error, ErrDiskQuota or the keeper's own); what isn't granted isn't
// allocated. Who may exceed a quota, and when an open file may use its
// overdraft, are the keeper's: this package knows nothing of processes.
// Requester is whatever the caller tagged the operation with
// (NewFileHeader's, NewFileProfile's, DirectoryOptions', or the File's own
// Requester), passed through untouched.
//
// A Device with no keeper charges nothing, as before quotas.

// ChargeKind is what a charge is for, which says what the keeper may do
// with it.
type ChargeKind int

const (
	// ChargeCreate is a new file's header, or a new directory's first
	// blocks: all or nothing.
	ChargeCreate ChargeKind = iota + 1

	// ChargeExtend is more blocks for a file. The keeper may grant fewer
	// (whole clusters are allocated of what it grants).
	ChargeExtend

	// ChargeOwner is a whole file given to Owner by UpdateHeader. An error
	// refuses the change; granting none lets the owner change with nothing
	// charged (VMS's EXQUOTA, for an owner without room).
	ChargeOwner

	// ChargeForced can't be refused: an extension header for a file that
	// is growing, a directory's growth as entries are made in it, the
	// quota file's growth. The keeper records it and grants it all.
	ChargeForced
)

// ErrDiskQuota is the error for blocks an owner's quota doesn't allow
// (VMS's SS$_EXDISKQUOTA). A keeper's refusal should wrap it; this package
// wraps it itself when a write lands past what an extend was granted.
var ErrDiskQuota = errors.New("disk quota exceeded")

// QuotaCharge is a request for blocks for an owner.
type QuotaCharge struct {
	Kind   ChargeKind
	Owner  ondisk.Uic
	Blocks uint32

	// Requester is the operation's tag (see above); nil if the caller gave
	// none.
	Requester any

	// File is the file extended or given a new owner; nil for a create.
	File *File
}

// QuotaKeeper keeps a volume's quotas: Device.Quotas, while they're on.
type QuotaKeeper interface {
	// Charge grants c's blocks, or some of them (ChargeExtend), or
	// refuses them with an error; the blocks granted are charged.
	Charge(c QuotaCharge) (granted uint32, err error)

	// Credit gives blocks back to owner.
	Credit(owner ondisk.Uic, blocks uint32)
}

// charge asks dev's keeper for c, granting everything when quotas are
// off. A keeper can't grant more than was asked.
func (dev *Device) charge(c QuotaCharge) (uint32, error) {
	if dev.Quotas == nil || c.Blocks == 0 {
		return c.Blocks, nil
	}

	granted, err := dev.Quotas.Charge(c)
	if err != nil {
		return 0, err
	}

	return min(granted, c.Blocks), nil
}

// credit gives blocks back to owner, when quotas are on.
func (dev *Device) credit(owner ondisk.Uic, blocks uint32) {
	if dev.Quotas != nil && blocks > 0 {
		dev.Quotas.Credit(owner, blocks)
	}
}

// fileCharge is what a file is charged: the blocks of every header
// segment, and one block for each header.
func fileCharge(dev *Device, primary ondisk.FileHeader) (uint32, error) {
	chain, err := fileHeaderChain(dev, primary)
	if err != nil {
		return 0, err
	}

	var blocks uint32

	for _, segment := range chain {
		extents, err := segment.RetrievalPointers()
		if err != nil {
			return 0, err
		}

		for _, e := range extents {
			blocks += e.Count
		}

		blocks++
	}

	return blocks, nil
}
