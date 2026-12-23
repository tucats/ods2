package volume

import (
	"time"

	"github.com/tucats/ods2/vmstime"
)

// Clock gives the time a volume's writers record in the file headers
// they write: a new file's creation and revision dates, a rename's
// revision date, and INITIALIZE's volume and reserved-file dates.
//
// VMS dates a file by its system time, which is not always the host
// computer's: an operator may SET TIME, and an emulator may run its VAX
// at a date of its own (a test replaying a session recorded on another
// day, for instance). A caller that keeps such a time gives the volume
// its Clock (Volume.SetClock, InitializeOptions.Clock); without one, the
// host's time is used.
type Clock func() vmstime.VMSTime

// HostClock is the host computer's time, the Clock used when none is
// given.
func HostClock() vmstime.VMSTime { return vmstime.FromTime(time.Now()) }

// SetClock makes clock the time every member device of the volume dates
// its file headers by. A nil clock goes back to the host's time.
func (vol *Volume) SetClock(clock Clock) {
	for _, dev := range vol.Devices {
		dev.Clock = clock
	}
}

// Now is the device's time (its Clock, else the host's): the date a
// header written on it now records.
func (d *Device) Now() vmstime.VMSTime {
	if d != nil && d.Clock != nil {
		return d.Clock()
	}

	return HostClock()
}

// now is the time of the clock given, else the host's.
func (c Clock) now() vmstime.VMSTime {
	if c != nil {
		return c()
	}

	return HostClock()
}
