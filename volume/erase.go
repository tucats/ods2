package volume

import (
	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// erases reports whether the blocks h's file gives back are to be
// erased before they're freed: the file's own erase characteristic
// (DELETE/ERASE and SET FILE/ERASE_ON_DELETE set it), or the volume's
// (INITIALIZE/ERASE and SET VOLUME/ERASE_ON_DELETE). Erasing writes
// zeros over each block, so whatever file is given them next can't read
// what this one held.
func (d *Device) erases(h ondisk.FileHeader) bool {
	return h.FileCharacteristics&ondisk.FchErase != 0 ||
		d.Home.VolumeCharacteristics&ondisk.VchErase != 0
}

// eraseExtent writes zeros over every block of e on dev.
func eraseExtent(dev *Device, container diskimage.WritableContainer, e ondisk.Extent) error {
	zeros := make([]byte, ondisk.BlockSize)

	for i := range e.Count {
		if err := container.WriteBlock(e.StartLBN+i, zeros); err != nil {
			return err
		}

		dev.CountOperation(1)
	}

	return nil
}
