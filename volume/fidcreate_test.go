package volume

import (
	"errors"
	"testing"

	"github.com/tucats/ods2/ondisk"
)

// TestCreateHeaderAtFid: NewFileHeader.Fid puts the new header in the
// slot it names, with its sequence number, the index file grown to hold
// it; a slot in use is ErrHeaderInUse, and one past the maximum files
// ErrIndexFileFull. GrowIndexFileFor grows the index file once, and
// reports it.
func TestCreateHeaderAtFid(t *testing.T) {
	vol := newInitializedTestVolume(t, "FIDS")
	dev := vol.Devices[0]

	ib, err := dev.IndexBitmap()
	if err != nil {
		t.Fatal(err)
	}

	grew, err := GrowIndexFileFor(dev, 40)
	if err != nil || !grew {
		t.Fatalf("GrowIndexFileFor(40) = %v, %v; want true", grew, err)
	}

	if grew, err := GrowIndexFileFor(dev, 40); err != nil || grew {
		t.Fatalf("GrowIndexFileFor(40) again = %v, %v; want false", grew, err)
	}

	f, err := CreateHeader(dev, ib, NewFileHeader{Name: "AT.FID", Version: 1, Fid: ondisk.Fid{Num: 40, Seq: 7}})
	if err != nil {
		t.Fatal(err)
	}

	if got := f.Header.Fid; got.Number() != 40 || got.Seq != 7 {
		t.Errorf("Fid = (%d,%d), want (40,7)", got.Number(), got.Seq)
	}

	if used, err := ib.InUse(40); err != nil || !used {
		t.Errorf("InUse(40) = %v, %v; want true", used, err)
	}

	again, err := vol.OpenFID(ondisk.Fid{Num: 40, Seq: 7})
	if err != nil {
		t.Fatalf("OpenFID: %v", err)
	}

	if again.Header.Fid.Seq != 7 {
		t.Errorf("reopened Seq = %d, want 7", again.Header.Fid.Seq)
	}

	if _, err := CreateHeader(dev, ib, NewFileHeader{Name: "AGAIN.FID", Fid: ondisk.Fid{Num: 40, Seq: 8}}); !errors.Is(err, ErrHeaderInUse) {
		t.Errorf("CreateHeader in a used slot: %v, want ErrHeaderInUse", err)
	}

	past := ondisk.Fid{Num: uint16(dev.Home.MaxFiles + 1), Seq: 1}
	if _, err := CreateHeader(dev, ib, NewFileHeader{Name: "PAST.FID", Fid: past}); !errors.Is(err, ErrIndexFileFull) {
		t.Errorf("CreateHeader past the maximum: %v, want ErrIndexFileFull", err)
	}

}
