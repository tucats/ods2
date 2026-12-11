package ondisk

import (
	"bytes"
	"os"
	"testing"
)

// TestQuotaRecordsFromVMS decodes a real VMS 7.1 quota file's block and
// checks the entries the probe's DISKQUOTA SHOW listed for it.
func TestQuotaRecordsFromVMS(t *testing.T) {
	block, err := os.ReadFile("../testdata/quota/quota-pass2.bin")
	if err != nil {
		t.Fatal(err)
	}

	records, err := DecodeQuotaBlock(block)
	if err != nil {
		t.Fatal(err)
	}

	want := []struct {
		slot                   int
		owner                  Uic
		usage, perm, overdraft uint32
	}{
		{0, Uic{Group: 0, Member: 0}, 0, 1000, 100},
		{1, Uic{Group: 1, Member: 4}, 35, 1000, 100},
		{2, Uic{Group: 0o200, Member: 0o201}, 2, 200, 50},
		{7, Uic{Group: 0x8001, Member: 5}, 6, 44, 4},
	}

	for _, w := range want {
		r := records[w.slot]
		if !r.Active() || r.Owner != w.owner || r.Usage != w.usage || r.PermQuota != w.perm || r.Overdraft != w.overdraft {
			t.Errorf("slot %d = %+v, want %v %d/%d/%d", w.slot, r, w.owner, w.usage, w.perm, w.overdraft)
		}
	}

	if !records[7].Owner.IsIdentifier() || records[1].Owner.IsIdentifier() {
		t.Error("IsIdentifier: want the 80010005 entry an identifier and [1,4] not")
	}

	for slot := 10; slot < QuotaRecordsPerBlock; slot++ {
		if records[slot].Active() || records[slot] != (QuotaRecord{}) {
			t.Errorf("slot %d = %+v, want a free (zero) slot", slot, records[slot])
		}
	}

	// Every record encodes back to VMS's bytes.
	var again []byte
	for _, r := range records {
		again = append(again, EncodeQuotaRecord(r)...)
	}

	if !bytes.Equal(again, block) {
		t.Error("re-encoded block differs from VMS's")
	}
}

func TestQuotaRecordShortBuffer(t *testing.T) {
	if _, err := DecodeQuotaRecord(make([]byte, 31)); err == nil {
		t.Error("DecodeQuotaRecord of 31 bytes: want an error")
	}

	if _, err := DecodeQuotaBlock(make([]byte, 100)); err == nil {
		t.Error("DecodeQuotaBlock of 100 bytes: want an error")
	}
}

func TestUicValue(t *testing.T) {
	u := Uic{Group: 1, Member: 4}
	if u.Value() != 0x00010004 {
		t.Errorf("[1,4].Value() = %#x, want 0x10004", u.Value())
	}

	if UicFromValue(0x80010005) != (Uic{Group: 0x8001, Member: 5}) {
		t.Error("UicFromValue(0x80010005) wrong")
	}
}
