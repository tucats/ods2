package rms

import (
	"bytes"
	"errors"
	"testing"

	"github.com/tucats/ods2/ondisk"
	"github.com/tucats/ods2/volume"
)

// gateKeeper is a volume.QuotaKeeper that refuses every extend while
// closed.
type gateKeeper struct{ closed bool }

func (k *gateKeeper) Charge(c volume.QuotaCharge) (uint32, error) {
	if k.closed && c.Kind == volume.ChargeExtend {
		return 0, volume.ErrDiskQuota
	}

	return c.Blocks, nil
}

func (k *gateKeeper) Credit(ondisk.Uic, uint32) {}

// TestWriterRefusedRecordUnwritten: a record whose block a disk quota
// refuses isn't written, and the next Put starts it again in the same
// place, as VMS's RMS did (govax's testdata/dq164, pass 3: the record of
// a refused WRITE was lost, the next one written).
func TestWriterRefusedRecordUnwritten(t *testing.T) {
	vol := newWritableTestVolume(t)
	k := &gateKeeper{}
	vol.Devices[0].Quotas = k

	f := newWritableTestFile(t, vol, "REFUSED.DAT", ondisk.RecAttr{Format: ondisk.RecordFormatVariable, MaxRecordSize: 300})

	w, err := NewWriter(f)
	if err != nil {
		t.Fatal(err)
	}

	record := func(b byte) []byte { return bytes.Repeat([]byte{b}, 250) }

	// Two records fit in the first block; the third needs a second.
	for _, b := range []byte{'A', 'B'} {
		if err := w.Put(record(b)); err != nil {
			t.Fatal(err)
		}
	}

	k.closed = true

	if err := w.Put(record('X')); !errors.Is(err, volume.ErrDiskQuota) {
		t.Fatalf("Put past the quota: %v, want ErrDiskQuota", err)
	}

	k.closed = false

	if err := w.Put(record('C')); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := NewReader(reopenTestFile(t, vol, f.Header.Fid))
	if err != nil {
		t.Fatal(err)
	}

	got := readAllRecords(t, r)

	want := [][]byte{record('A'), record('B'), record('C')}
	if len(got) != len(want) {
		t.Fatalf("%d records, want 3 (A, B, C: the refused X not written)", len(got))
	}

	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("record %d = %q..., want %q...", i, got[i][:4], want[i][:4])
		}
	}
}
