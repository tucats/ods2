package volume

import (
	"errors"
	"fmt"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// ErrNotWritable is a change asked of a device whose container wasn't
// opened for writing (a volume mounted read-only).
var ErrNotWritable = errors.New("device is not open for write")

// homeCopy is where one copy of a device's home block lives: its
// virtual block number in INDEXF.SYS and the logical block that is.
type homeCopy struct {
	vbn uint16
	lbn uint32
}

// homeCopies is where every copy of the home block lives on a volume
// whose cluster factor is cluster, INDEXF.SYS's data being at extents.
// INITIALIZE writes the home block into INDEXF.SYS's virtual blocks 2
// through 3×cluster: the rest of the boot block's cluster, then the
// primary home block's cluster, then the secondary's. Each copy records
// its own place (HomeLBN, HomeVBN), so the copies differ only there and
// in their checksums.
func homeCopies(extents []ExtentLocation, cluster uint32) ([]homeCopy, error) {
	if cluster == 0 {
		return nil, fmt.Errorf("volume: home block copies: cluster factor 0")
	}

	last := 3 * cluster
	if last > 0xFFFF {
		return nil, fmt.Errorf("volume: home block copies: cluster factor %d is too large", cluster)
	}

	copies := make([]homeCopy, 0, last-1)

	for vbn := uint32(2); vbn <= last; vbn++ {
		lbn, err := resolveExtentLBN(extents, vbn)
		if err != nil {
			return nil, fmt.Errorf("volume: home block copy at VBN %d: %w", vbn, err)
		}

		copies = append(copies, homeCopy{vbn: uint16(vbn), lbn: lbn})
	}

	return copies, nil
}

// UpdateHome changes the device's home block, as VMS's SET VOLUME does:
// the primary home block is read from the volume, change is applied to
// it, and the result is written to every copy of the home block (see
// homeCopies), each keeping its own location fields and whatever bytes
// HomeBlock has no field for. A copy that isn't a valid home block where
// it lies (a bad checksum, or a HomeLBN that isn't its own) is left as it
// is: it can't be found as a home block, and writing over it would hide
// what damaged it from ANALYZE/DISK_STRUCTURE.
//
// After every copy is written, change is applied to d.Home too, so the
// mounted device sees the new values; d.Home's other fields (which a
// caller may have set for the life of a mount) are left alone. change is
// therefore called twice, and should set fields rather than toggle them.
// It mustn't change the home block's location fields (HomeLBN, HomeVBN,
// the alternates, the index bitmap's place and size), the structure
// level, or the format: those describe the volume's layout, not its
// settings.
//
// A device not open for write is ErrNotWritable.
func (d *Device) UpdateHome(change func(h *ondisk.HomeBlock)) error {
	container, ok := d.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: updating the home block: %w", ErrNotWritable)
	}

	if d.IndexFile == nil {
		return fmt.Errorf("volume: updating the home block: the device's index file isn't open")
	}

	// The primary is reread rather than taken from d.Home, so a change
	// starts from what the volume holds, not from a mount's view of it.
	buf := make([]byte, ondisk.BlockSize)
	if err := container.ReadBlock(d.Home.HomeLBN, buf); err != nil {
		return fmt.Errorf("volume: reading the home block at LBN %d: %w", d.Home.HomeLBN, err)
	}

	primary, err := ondisk.DecodeHomeBlock(buf)
	if err != nil || primary.HomeLBN != d.Home.HomeLBN {
		return fmt.Errorf("volume: the home block at LBN %d is no longer valid", d.Home.HomeLBN)
	}

	changed := primary
	change(&changed)

	if err := checkLayoutUnchanged(primary, changed); err != nil {
		return err
	}

	copies, err := homeCopies(d.IndexFile.Extents, uint32(primary.ClusterSize))
	if err != nil {
		return err
	}

	// The primary is written even if INDEXF.SYS's map somehow doesn't
	// list it, since it's the copy MOUNT finds first.
	listed := false

	for _, c := range copies {
		if c.lbn == primary.HomeLBN {
			listed = true
		}
	}

	if !listed {
		copies = append([]homeCopy{{vbn: primary.HomeVBN, lbn: primary.HomeLBN}}, copies...)
	}

	for _, c := range copies {
		raw := make([]byte, ondisk.BlockSize)
		if err := container.ReadBlock(c.lbn, raw); err != nil {
			return fmt.Errorf("volume: reading the home block copy at LBN %d: %w", c.lbn, err)
		}

		d.CountOperation(1)

		old, err := ondisk.DecodeHomeBlock(raw)
		if err != nil || old.HomeLBN != c.lbn {
			continue
		}

		next := changed
		next.HomeLBN = old.HomeLBN
		next.HomeVBN = old.HomeVBN

		b, err := ondisk.EncodeHomeBlockOver(raw, next)
		if err != nil {
			return fmt.Errorf("volume: encoding the home block copy at LBN %d: %w", c.lbn, err)
		}

		if err := container.WriteBlock(c.lbn, b); err != nil {
			return fmt.Errorf("volume: writing the home block copy at LBN %d: %w", c.lbn, err)
		}

		d.CountOperation(1)
	}

	change(&d.Home)

	return nil
}

// checkLayoutUnchanged refuses a home block change that touched the
// fields describing the volume's layout rather than its settings.
func checkLayoutUnchanged(before, after ondisk.HomeBlock) error {
	same := before.HomeLBN == after.HomeLBN &&
		before.AlternateHomeLBN == after.AlternateHomeLBN &&
		before.AlternateIndexLBN == after.AlternateIndexLBN &&
		before.StructureLevel == after.StructureLevel &&
		before.ClusterSize == after.ClusterSize &&
		before.HomeVBN == after.HomeVBN &&
		before.AlternateHomeVBN == after.AlternateHomeVBN &&
		before.AlternateIndexVBN == after.AlternateIndexVBN &&
		before.IndexBitmapVBN == after.IndexBitmapVBN &&
		before.IndexBitmapLBN == after.IndexBitmapLBN &&
		before.MaxFiles == after.MaxFiles &&
		before.IndexBitmapSize == after.IndexBitmapSize &&
		before.ReservedFiles == after.ReservedFiles &&
		before.RelativeVolumeNumber == after.RelativeVolumeNumber &&
		before.VolumeSetCount == after.VolumeSetCount &&
		before.Format == after.Format

	if !same {
		return fmt.Errorf("volume: updating the home block: the change touches the volume's layout")
	}

	return nil
}

// Profile is the volume's security profile, read from the first block
// of SECURITY.SYS on its first device (ondisk.VolumeProfile describes the
// block).
func (vol *Volume) Profile() (ondisk.VolumeProfile, error) {
	f, err := vol.OpenFID(ondisk.SecurityFileFid)
	if err != nil {
		return ondisk.VolumeProfile{}, fmt.Errorf("volume: opening SECURITY.SYS: %w", err)
	}

	buf := make([]byte, ondisk.BlockSize)
	if err := f.ReadBlock(1, buf); err != nil {
		return ondisk.VolumeProfile{}, fmt.Errorf("volume: reading SECURITY.SYS: %w", err)
	}

	p, err := ondisk.DecodeVolumeProfile(buf)
	if err != nil {
		return ondisk.VolumeProfile{}, fmt.Errorf("volume: SECURITY.SYS: %w", err)
	}

	return p, nil
}

// SetProfile writes p as the volume's security profile, the first block
// of SECURITY.SYS. The file's high-water mark is raised past the block if
// it wasn't already, so the profile reads back. A volume not open for
// write is ErrNotWritable.
func (vol *Volume) SetProfile(p ondisk.VolumeProfile) error {
	b, err := p.Encode()
	if err != nil {
		return err
	}

	f, err := vol.OpenFID(ondisk.SecurityFileFid)
	if err != nil {
		return fmt.Errorf("volume: opening SECURITY.SYS: %w", err)
	}

	container, ok := f.Device.Container.(diskimage.WritableContainer)
	if !ok {
		return fmt.Errorf("volume: writing SECURITY.SYS: %w", ErrNotWritable)
	}

	lbn, err := resolveExtentLBN(f.Extents, 1)
	if err != nil {
		return fmt.Errorf("volume: SECURITY.SYS has no first block: %w", err)
	}

	if err := container.WriteBlock(lbn, b); err != nil {
		return fmt.Errorf("volume: writing SECURITY.SYS: %w", err)
	}

	f.Device.CountOperation(1)

	if f.isUnwritten(1) {
		return UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) {
			h.HighWaterMark = 2
		})
	}

	return nil
}
