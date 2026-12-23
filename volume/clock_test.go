package volume

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
	"github.com/tucats/ods2/vmstime"
)

// fixedClock is a Clock that always reads when, a date well away from
// the host's, so a header dated by the host's time can't pass for one
// dated by the clock.
func fixedClock(when time.Time) Clock {
	t := vmstime.FromTime(when)

	return func() vmstime.VMSTime { return t }
}

// TestInitializeDatesByItsClock: INITIALIZE given a Clock dates the home
// block and the reserved files' headers by it.
func TestInitializeDatesByItsClock(t *testing.T) {
	when := time.Date(1999, 3, 4, 5, 6, 7, 0, time.UTC)

	c, err := diskimage.Create(filepath.Join(t.TempDir(), "CLOCK.dsk"), 2000)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })

	if err := Initialize(c, InitializeOptions{Label: "CLOCK", Clock: fixedClock(when)}); err != nil {
		t.Fatal(err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatal(err)
	}

	want := vmstime.FromTime(when)
	if got := vol.Devices[0].Home.CreationDate; got != want {
		t.Errorf("home block's creation date = %v, want %v", got, want)
	}

	f, err := vol.OpenFID(ondisk.MasterFileDirectoryFid)
	if err != nil {
		t.Fatal(err)
	}

	id, err := f.Header.Ident()
	if err != nil {
		t.Fatal(err)
	}

	if id.CreationDate != want || id.RevisionDate != want {
		t.Errorf("000000.DIR dated %v, revised %v, want %v", id.CreationDate, id.RevisionDate, want)
	}
}

// TestHeadersDateByTheVolumesClock: once SetClock is called, a new file's
// creation and revision dates, and a rename's revision date, come from
// the volume's clock, not the host's.
func TestHeadersDateByTheVolumesClock(t *testing.T) {
	fx := newRenameFixture(t)

	created := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	fx.vol.SetClock(fixedClock(created))

	fid := fx.create(t, fx.sub1, "OLD.TXT", 0)

	_, id := fx.header(t, fid)
	if want := vmstime.FromTime(created); id.CreationDate != want || id.RevisionDate != want {
		t.Errorf("new file dated %v, revised %v, want %v", id.CreationDate, id.RevisionDate, want)
	}

	renamed := created.Add(48 * time.Hour)
	fx.vol.SetClock(fixedClock(renamed))

	if _, err := fx.vol.Rename(fx.sub1, "OLD.TXT", 0, fx.sub1, "NEW.TXT", 0, fx.bm, fx.ib); err != nil {
		t.Fatal(err)
	}

	_, id = fx.header(t, fid)
	if want := vmstime.FromTime(renamed); id.RevisionDate != want {
		t.Errorf("renamed file revised %v, want %v", id.RevisionDate, want)
	}

	if want := vmstime.FromTime(created); id.CreationDate != want {
		t.Errorf("rename changed the creation date to %v, want %v", id.CreationDate, want)
	}
}

// TestDeviceNowWithoutAClock: a device with no Clock reads the host's
// time, and SetClock(nil) goes back to it.
func TestDeviceNowWithoutAClock(t *testing.T) {
	vol := newInitializedTestVolume(t, "HOST")
	vol.SetClock(fixedClock(time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)))
	vol.SetClock(nil)

	before := vmstime.FromTime(time.Now())
	got := vol.Devices[0].Now()
	after := vmstime.FromTime(time.Now())

	if got < before || got > after {
		t.Errorf("Now() = %v, want the host's time, between %v and %v", got, before, after)
	}
}
