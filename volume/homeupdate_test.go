package volume

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tucats/ods2/diskimage"
	"github.com/tucats/ods2/ondisk"
)

// newHomeTestVolume initializes and mounts a scratch volume with
// cluster factor cluster, returning it with its container.
func newHomeTestVolume(t *testing.T, cluster uint16) (*Volume, diskimage.WritableContainer) {
	t.Helper()

	c, err := diskimage.Create(filepath.Join(t.TempDir(), "home.dsk"), 2000)
	if err != nil {
		t.Fatalf("diskimage.Create: %v", err)
	}

	t.Cleanup(func() { _ = c.Close() })

	if err := Initialize(c, InitializeOptions{Label: "HOMETEST", ClusterSize: cluster}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	return vol, c
}

// homeBlocksOnDisk is every valid home block in the volume's first
// blocks, by the LBN it lies at.
func homeBlocksOnDisk(t *testing.T, c diskimage.Container, limit uint32) map[uint32]ondisk.HomeBlock {
	t.Helper()

	found := map[uint32]ondisk.HomeBlock{}
	buf := make([]byte, ondisk.BlockSize)

	for lbn := range limit {
		if err := c.ReadBlock(lbn, buf); err != nil {
			t.Fatalf("ReadBlock(%d): %v", lbn, err)
		}

		h, err := ondisk.DecodeHomeBlock(buf)
		if err == nil && h.HomeLBN == lbn {
			found[lbn] = h
		}
	}

	return found
}

// TestUpdateHomeEveryCopy: UpdateHome writes every copy of the home
// block, each keeping its own place, and the mounted device and a later
// mount both see the change.
func TestUpdateHomeEveryCopy(t *testing.T) {
	for _, cluster := range []uint16{1, 3, 4} {
		vol, c := newHomeTestVolume(t, cluster)
		dev := vol.Devices[0]

		before := homeBlocksOnDisk(t, c, 1000)
		if want := 3*int(cluster) - 1; len(before) != want {
			t.Fatalf("cluster %d: %d home blocks before, want %d", cluster, len(before), want)
		}

		err := dev.UpdateHome(func(h *ondisk.HomeBlock) {
			h.VolumeCharacteristics |= 0x0008
			h.DefaultExtendSize = 25
			h.OwnerName = "SOMEONE"
		})
		if err != nil {
			t.Fatalf("cluster %d: UpdateHome: %v", cluster, err)
		}

		after := homeBlocksOnDisk(t, c, 1000)
		if len(after) != len(before) {
			t.Fatalf("cluster %d: %d home blocks after, want %d", cluster, len(after), len(before))
		}

		for lbn, h := range after {
			if h.DefaultExtendSize != 25 || h.OwnerName != "SOMEONE" || h.VolumeCharacteristics&0x0008 == 0 {
				t.Errorf("cluster %d: copy at LBN %d unchanged: extend %d, owner name %q", cluster, lbn, h.DefaultExtendSize, h.OwnerName)
			}

			if h.HomeVBN != before[lbn].HomeVBN {
				t.Errorf("cluster %d: copy at LBN %d has VBN %d, was %d", cluster, lbn, h.HomeVBN, before[lbn].HomeVBN)
			}
		}

		if dev.Home.DefaultExtendSize != 25 || dev.Home.OwnerName != "SOMEONE" {
			t.Errorf("cluster %d: Device.Home not changed", cluster)
		}

		again, err := Mount(c)
		if err != nil {
			t.Fatalf("cluster %d: Mount again: %v", cluster, err)
		}

		if h := again.Devices[0].Home; h.DefaultExtendSize != 25 || h.OwnerName != "SOMEONE" {
			t.Errorf("cluster %d: a new mount sees extend %d, owner name %q", cluster, h.DefaultExtendSize, h.OwnerName)
		}
	}
}

// TestUpdateHomeKeepsUnnamedBytes: the bytes HomeBlock has no field for
// survive the rewrite (a VMS volume's fields this package doesn't
// decode), and a damaged copy is left alone.
func TestUpdateHomeKeepsUnnamedBytes(t *testing.T) {
	vol, c := newHomeTestVolume(t, 3)
	dev := vol.Devices[0]

	copies, err := homeCopies(dev.IndexFile.Extents, 3)
	if err != nil {
		t.Fatalf("homeCopies: %v", err)
	}

	// Byte 200 lies in the area after the security classes; give every
	// copy a mark there, rechecksummed so each stays valid.
	buf := make([]byte, ondisk.BlockSize)

	for _, hc := range copies {
		if err := c.ReadBlock(hc.lbn, buf); err != nil {
			t.Fatal(err)
		}

		h, err := ondisk.DecodeHomeBlock(buf)
		if err != nil {
			t.Fatal(err)
		}

		buf[200] = 0x5A

		b, err := ondisk.EncodeHomeBlockOver(buf, h)
		if err != nil {
			t.Fatal(err)
		}

		if err := c.WriteBlock(hc.lbn, b); err != nil {
			t.Fatal(err)
		}
	}

	// Damage the last copy's checksum.
	last := copies[len(copies)-1].lbn
	if err := c.ReadBlock(last, buf); err != nil {
		t.Fatal(err)
	}

	buf[510] ^= 0xFF
	if err := c.WriteBlock(last, buf); err != nil {
		t.Fatal(err)
	}

	damaged := append([]byte(nil), buf...)

	if err := dev.UpdateHome(func(h *ondisk.HomeBlock) { h.WindowSize = 9 }); err != nil {
		t.Fatalf("UpdateHome: %v", err)
	}

	for _, hc := range copies[:len(copies)-1] {
		if err := c.ReadBlock(hc.lbn, buf); err != nil {
			t.Fatal(err)
		}

		h, err := ondisk.DecodeHomeBlock(buf)
		if err != nil {
			t.Fatalf("copy at LBN %d: %v", hc.lbn, err)
		}

		if buf[200] != 0x5A || h.WindowSize != 9 {
			t.Errorf("copy at LBN %d: byte 200 %#02x, window %d", hc.lbn, buf[200], h.WindowSize)
		}
	}

	if err := c.ReadBlock(last, buf); err != nil {
		t.Fatal(err)
	}

	if string(buf) != string(damaged) {
		t.Error("the damaged copy was written")
	}
}

// TestUpdateHomeRefusals: a change to the volume's layout, and a device
// not open for write, are refused, nothing written.
func TestUpdateHomeRefusals(t *testing.T) {
	vol, c := newHomeTestVolume(t, 3)
	dev := vol.Devices[0]

	if err := dev.UpdateHome(func(h *ondisk.HomeBlock) { h.MaxFiles++ }); err == nil {
		t.Error("UpdateHome changing MaxFiles succeeded")
	}

	if err := dev.UpdateHome(func(h *ondisk.HomeBlock) { h.HomeLBN++ }); err == nil {
		t.Error("UpdateHome changing HomeLBN succeeded")
	}

	before := homeBlocksOnDisk(t, c, 1000)
	for lbn, h := range before {
		if h.MaxFiles != dev.Home.MaxFiles {
			t.Errorf("copy at LBN %d was written", lbn)
		}
	}

	ro := &Device{Container: readOnly{c}, Home: dev.Home, IndexFile: dev.IndexFile}
	if err := ro.UpdateHome(func(h *ondisk.HomeBlock) { h.WindowSize = 1 }); !errors.Is(err, ErrNotWritable) {
		t.Errorf("UpdateHome on a read-only device = %v, want ErrNotWritable", err)
	}
}

// readOnly hides a container's WriteBlock.
type readOnly struct{ c diskimage.Container }

func (r readOnly) ReadBlock(lbn uint32, buf []byte) error { return r.c.ReadBlock(lbn, buf) }
func (r readOnly) Blocks() uint32                         { return r.c.Blocks() }
func (r readOnly) Close() error                           { return nil }

// TestVolumeProfileReadWrite: the profile Initialize writes reads back,
// SetProfile's change survives a new mount, and a read-only volume's
// is refused.
func TestVolumeProfileReadWrite(t *testing.T) {
	vol, c := newHomeTestVolume(t, 3)

	p, err := vol.Profile()
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}

	if label, _ := p.Label(); label != "HOMETEST" {
		t.Errorf("Label = %q", label)
	}

	if owner, ok := p.Owner(); !ok || owner != vol.Devices[0].Home.VolumeOwner {
		t.Errorf("Owner = %v, %v; home block's %v", owner, ok, vol.Devices[0].Home.VolumeOwner)
	}

	if prot, ok := p.Protection(); !ok || prot != vol.Devices[0].Home.Protection {
		t.Errorf("Protection = %#04x, %v; home block's %#04x", prot, ok, vol.Devices[0].Home.Protection)
	}

	p.SetProtection(0xF000)
	p.SetOwner(ondisk.Uic{Group: 0o300, Member: 0o3})

	if err := vol.SetProfile(p); err != nil {
		t.Fatalf("SetProfile: %v", err)
	}

	again, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount again: %v", err)
	}

	q, err := again.Profile()
	if err != nil {
		t.Fatalf("Profile after SetProfile: %v", err)
	}

	if prot, _ := q.Protection(); prot != 0xF000 {
		t.Errorf("Protection after SetProfile = %#04x", prot)
	}

	if owner, _ := q.Owner(); owner != (ondisk.Uic{Group: 0o300, Member: 0o3}) {
		t.Errorf("Owner after SetProfile = %v", owner)
	}

	ro, err := Mount(readOnly{c})
	if err != nil {
		t.Fatalf("Mount read-only: %v", err)
	}

	if err := ro.SetProfile(q); !errors.Is(err, ErrNotWritable) {
		t.Errorf("SetProfile on a read-only volume = %v, want ErrNotWritable", err)
	}
}

// TestVolumeProfileVMS reads the profile of a volume VMS initialized,
// testdata/rq0-ra92.dsk, a local-only image (see testdata/README.md);
// skipped where it isn't.
func TestVolumeProfileVMS(t *testing.T) {
	path := filepath.Join("..", "testdata", "rq0-ra92.dsk")
	if _, err := os.Stat(path); err != nil {
		t.Skip("testdata/rq0-ra92.dsk isn't here")
	}

	c, err := diskimage.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer func() { _ = c.Close() }()

	vol, err := Mount(c)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}

	p, err := vol.Profile()
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}

	home := vol.Devices[0].Home

	// The profile's label needn't be the home block's: this volume's
	// SECURITY.SYS still holds the label it was initialized with,
	// VAXVMSV71, its home block another, OPENVMS071.
	if label, ok := p.Label(); !ok || label == "" {
		t.Errorf("Label = %q, %v", label, ok)
	}

	if owner, ok := p.Owner(); !ok || owner != home.VolumeOwner {
		t.Errorf("Owner = %v, %v; home block's %v", owner, ok, home.VolumeOwner)
	}

	if prot, ok := p.Protection(); !ok || prot != home.Protection {
		t.Errorf("Protection = %#04x, %v; home block's %#04x", prot, ok, home.Protection)
	}

	// What Decode read, Encode writes back byte for byte.
	f, err := vol.OpenFID(ondisk.SecurityFileFid)
	if err != nil {
		t.Fatal(err)
	}

	raw := make([]byte, ondisk.BlockSize)
	if err := f.ReadBlock(1, raw); err != nil {
		t.Fatal(err)
	}

	b, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if string(b) != string(raw) {
		t.Errorf("Encode of VMS's profile differs:\n% x\nwas\n% x", b[:96], raw[:96])
	}
}
