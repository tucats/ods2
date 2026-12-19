package ondisk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// TestVolumeProfileINITIALIZE holds NewVolumeProfile to the bytes VMS
// INITIALIZE writes for a volume owned by [1,4] with protection
// S:RWCD,O:RWCD,G:RWCD,W:RWCD (mask 0), labeled TESTVOL: the layout read
// from volumes VMS initialized.
func TestVolumeProfileINITIALIZE(t *testing.T) {
	b, err := NewVolumeProfile(Uic{Group: 1, Member: 4}, 0, "TESTVOL").Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	want := []byte{
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, // check, zero, total length
		0x06, 0x00, 0x02, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0x0C, 0x00, 0x08, 0x00, 0x04, 0x00, 0x01, 0x00, // owner [1,4]
		0x02, 0x00, 0x06, 0x00, 0x02, 0x08,
		0x08, 0x00, 0x0C, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0x09, 0x00, 0x14, 0x00,
		0xE0, 0xFF, 0xFF, 0xFF, 0xE0, 0xFF, 0xFF, 0xFF,
		0xF0, 0xFF, 0xFF, 0xFF, 0xF0, 0xFF, 0xFF, 0xFF,
		0x17, 0x00, 0x08, 0x00, 0, 0, 0, 0,
		0x14, 0x00, 0x0B, 0x00, 'T', 'E', 'S', 'T', 'V', 'O', 'L',
	}
	binary.LittleEndian.PutUint32(want[8:], uint32(len(want)))
	binary.LittleEndian.PutUint32(want[0:], profileCheck(want))

	if !bytes.Equal(b[:len(want)], want) {
		t.Errorf("Encode =\n% x\nwant\n% x", b[:len(want)], want)
	}

	if len(b) != BlockSize || !bytes.Equal(b[len(want):], make([]byte, BlockSize-len(want))) {
		t.Errorf("Encode isn't a block padded with zeros")
	}
}

// TestVolumeProfileRoundTrip: what Encode writes, Decode reads, and the
// accessors change only their own items, an item of a type this package
// doesn't name kept.
func TestVolumeProfileRoundTrip(t *testing.T) {
	p := NewVolumeProfile(Uic{Group: 0o200, Member: 0o201}, 0xFA00, "LABEL")
	p.SetItem(0x33, []byte{1, 2, 3})

	b, err := p.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	q, err := DecodeVolumeProfile(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if owner, ok := q.Owner(); !ok || owner != (Uic{Group: 0o200, Member: 0o201}) {
		t.Errorf("Owner = %v, %v", owner, ok)
	}

	if prot, ok := q.Protection(); !ok || prot != 0xFA00 {
		t.Errorf("Protection = %#04x, %v", prot, ok)
	}

	if label, ok := q.Label(); !ok || label != "LABEL" {
		t.Errorf("Label = %q, %v", label, ok)
	}

	q.SetProtection(0xFF00)
	q.SetOwner(Uic{Group: 1, Member: 1})
	q.SetLabel("NEWLABEL    ")

	b2, err := q.Encode()
	if err != nil {
		t.Fatalf("Encode again: %v", err)
	}

	r, err := DecodeVolumeProfile(b2)
	if err != nil {
		t.Fatalf("Decode again: %v", err)
	}

	if prot, _ := r.Protection(); prot != 0xFF00 {
		t.Errorf("Protection after SetProtection = %#04x", prot)
	}

	// SetProtection keeps each longword's other bits: the system's and
	// the owner's control (bit 4 clear) stays as INITIALIZE wrote it.
	v, _ := r.Item(ProfileProtection)
	if got := binary.LittleEndian.Uint32(v[8:]); got != 0xFFFFFFFF {
		t.Errorf("group longword = %#08x, want 0xFFFFFFFF", got)
	}

	if got := binary.LittleEndian.Uint32(v[0:]); got != 0xFFFFFFE0 {
		t.Errorf("system longword = %#08x, want 0xFFFFFFE0", got)
	}

	if label, _ := r.Label(); label != "NEWLABEL" {
		t.Errorf("Label after SetLabel = %q", label)
	}

	if v, ok := r.Item(0x33); !ok || !bytes.Equal(v, []byte{1, 2, 3}) {
		t.Errorf("unnamed item = % x, %v", v, ok)
	}

	if len(r.Items) != 7 {
		t.Errorf("%d items, want 7", len(r.Items))
	}

	r.RemoveItem(0x33)

	if _, ok := r.Item(0x33); ok || len(r.Items) != 6 {
		t.Errorf("RemoveItem left %d items", len(r.Items))
	}
}

// TestVolumeProfileDamaged: every length is checked, so a damaged block
// is ErrVolumeProfile and never read past.
func TestVolumeProfileDamaged(t *testing.T) {
	good, err := NewVolumeProfile(Uic{Group: 1, Member: 4}, 0, "X").Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	damage := map[string]func(b []byte) []byte{
		"short": func(b []byte) []byte { return b[:10] },
		"check": func(b []byte) []byte { b[0] ^= 1; return b },
		"total past the block": func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[8:], BlockSize+4)
			return b
		},
		"total below the header": func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[8:], 8)
			return b
		},
		"item past the total": func(b []byte) []byte {
			binary.LittleEndian.PutUint16(b[26:], 0x400)
			binary.LittleEndian.PutUint32(b[0:], profileCheck(b[:binary.LittleEndian.Uint32(b[8:])]))
			return b
		},
		"item shorter than its header": func(b []byte) []byte {
			binary.LittleEndian.PutUint16(b[26:], 2)
			binary.LittleEndian.PutUint32(b[0:], profileCheck(b[:binary.LittleEndian.Uint32(b[8:])]))
			return b
		},
	}

	for name, f := range damage {
		t.Run(name, func(t *testing.T) {
			b := f(append([]byte(nil), good...))
			if _, err := DecodeVolumeProfile(b); !errors.Is(err, ErrVolumeProfile) {
				t.Errorf("Decode = %v, want ErrVolumeProfile", err)
			}
		})
	}
}

// TestVolumeProfileTooLarge: a profile past a block is refused.
func TestVolumeProfileTooLarge(t *testing.T) {
	p := NewVolumeProfile(Uic{Group: 1, Member: 4}, 0, "X")
	p.SetItem(0x40, make([]byte, BlockSize))

	if _, err := p.Encode(); err == nil {
		t.Error("Encode of a profile past a block succeeded")
	}
}
