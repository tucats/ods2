package volume

import (
	"bytes"
	"testing"

	"github.com/tucats/ods2/ondisk"
)

// TestEraseOnDelete: a file's blocks are zeroed when it's deleted from a
// volume whose erase characteristic is set, or when the file's own is;
// an ordinary file's are left as they were. Truncating such a file
// erases the blocks it gives back.
func TestEraseOnDelete(t *testing.T) {
	cases := []struct {
		name      string
		volume    bool // the volume's erase characteristic
		file      bool // the file's
		wantErase bool
	}{
		{"ordinary", false, false, false},
		{"volume", true, false, true},
		{"file", false, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vol, c := newHomeTestVolume(t, 1)
			dev := vol.Devices[0]

			if tc.volume {
				if err := dev.UpdateHome(func(h *ondisk.HomeBlock) { h.VolumeCharacteristics |= ondisk.VchErase }); err != nil {
					t.Fatalf("UpdateHome: %v", err)
				}
			}

			bm, err := dev.Bitmap()
			if err != nil {
				t.Fatal(err)
			}

			ib, err := dev.IndexBitmap()
			if err != nil {
				t.Fatal(err)
			}

			dir, err := vol.OpenDirectory(ondisk.MasterFileDirectoryFid)
			if err != nil {
				t.Fatal(err)
			}

			f, err := vol.CreateFile(dir, "SECRET.DAT", ondisk.RecAttr{Format: ondisk.RecordFormatFixed}, bm, ib)
			if err != nil {
				t.Fatalf("CreateFile: %v", err)
			}

			for vbn := uint32(1); vbn <= 4; vbn++ {
				if err := f.WriteBlock(vbn, blockOf(0xA5)); err != nil {
					t.Fatalf("WriteBlock(%d): %v", vbn, err)
				}
			}

			if err := f.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if tc.file {
				if err := UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) {
					h.FileCharacteristics |= ondisk.FchErase
				}); err != nil {
					t.Fatalf("UpdateHeader: %v", err)
				}
			}

			var lbns []uint32

			for vbn := uint32(1); vbn <= 4; vbn++ {
				lbn, err := resolveExtentLBN(f.Extents, vbn)
				if err != nil {
					t.Fatal(err)
				}

				lbns = append(lbns, lbn)
			}

			// Truncating to two blocks gives back the last two.
			if err := Truncate(f, bm, 2); err != nil {
				t.Fatalf("Truncate: %v", err)
			}

			buf := make([]byte, ondisk.BlockSize)

			check := func(when string, lbn uint32) {
				t.Helper()

				if err := c.ReadBlock(lbn, buf); err != nil {
					t.Fatal(err)
				}

				erased := bytes.Equal(buf, make([]byte, ondisk.BlockSize))
				if erased != tc.wantErase {
					t.Errorf("%s: LBN %d erased %v, want %v", when, lbn, erased, tc.wantErase)
				}
			}

			for _, lbn := range lbns[2:] {
				check("after Truncate", lbn)
			}

			if err := DeleteFile(dir, "SECRET.DAT", 1, bm, ib); err != nil {
				t.Fatalf("DeleteFile: %v", err)
			}

			for _, lbn := range lbns[:2] {
				check("after DeleteFile", lbn)
			}
		})
	}
}
