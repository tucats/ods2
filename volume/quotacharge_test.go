package volume

import (
	"errors"
	"testing"

	"github.com/tucats/ods2/ondisk"
)

// bookKeeper is a QuotaKeeper for tests: it keeps each owner's usage,
// refuses whatever decide says to, and records each charge.
type bookKeeper struct {
	usage   map[ondisk.Uic]int64
	charges []QuotaCharge

	// decide grants a charge (all of it if nil).
	decide func(c QuotaCharge, usage int64) (uint32, error)
}

func (k *bookKeeper) Charge(c QuotaCharge) (uint32, error) {
	k.charges = append(k.charges, c)

	granted := c.Blocks
	if k.decide != nil {
		var err error
		if granted, err = k.decide(c, k.usage[c.Owner]); err != nil {
			return 0, err
		}
	}

	k.usage[c.Owner] += int64(granted)

	return granted, nil
}

func (k *bookKeeper) Credit(owner ondisk.Uic, blocks uint32) {
	k.usage[owner] -= int64(blocks)
}

// startBooks turns quotas on for tv's volume with a keeper whose books
// start from what the volume's files take now (a rebuild).
func startBooks(t *testing.T, tv *quotaTestVolume) *bookKeeper {
	t.Helper()

	k := &bookKeeper{usage: map[ondisk.Uic]int64{}}

	usage, err := CountOwnerUsage(tv.vol.Devices[0])
	if err != nil {
		t.Fatal(err)
	}

	for _, u := range usage {
		k.usage[u.Owner] = int64(u.Blocks)
	}

	tv.vol.Devices[0].Quotas = k

	return k
}

// checkBooks holds the keeper's books to what the files take.
func checkBooks(t *testing.T, tv *quotaTestVolume, k *bookKeeper) {
	t.Helper()

	usage, err := CountOwnerUsage(tv.vol.Devices[0])
	if err != nil {
		t.Fatal(err)
	}

	counted := map[ondisk.Uic]int64{}
	for _, u := range usage {
		counted[u.Owner] = int64(u.Blocks)
	}

	for owner, n := range k.usage {
		if counted[owner] != n {
			t.Errorf("%v: charged %d, its files take %d", owner, n, counted[owner])
		}
	}

	for owner, n := range counted {
		if _, ok := k.usage[owner]; !ok {
			t.Errorf("%v: its files take %d, never charged", owner, n)
		}
	}
}

// TestEveryPathCharges does a bit of everything that allocates or frees
// on a volume with a keeper, and checks that what the keeper was charged
// is what the files take: no path allocates or frees uncharged.
func TestEveryPathCharges(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)
	k := startBooks(t, tv)
	user := uic(0o200, 0o201)
	other := uic(0o300, 1)

	// Files made, extended, and written past their end.
	a := tv.file("A.DAT", user, 10)
	b := tv.file("B.DAT", user, 0)

	if err := b.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	b.ExtendQuantity = 4

	for vbn := uint32(1); vbn <= 9; vbn++ {
		if err := b.WriteBlock(vbn, make([]byte, ondisk.BlockSize)); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	// A file of several headers, then deleted.
	frag := tv.file("FRAG.DAT", user, 0)

	if err := frag.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	var gaps []ondisk.Extent
	for frag.Header.ExtensionFid.IsZero() {
		if err := Extend(frag, tv.bm, tv.ib, 1); err != nil {
			t.Fatal(err)
		}

		gaps = append(gaps, fragment(t, tv.bm))
	}

	if err := frag.Close(); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	if err := DeleteFile(tv.mfd, "FRAG.DAT", 1, tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	unfragment(t, tv.bm, gaps)
	checkBooks(t, tv, k)

	// Truncated.
	if err := Truncate(a, tv.bm, 3); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	// Given to another owner.
	if err := UpdateHeader(a, func(h *ondisk.FileHeader, _ *ondisk.Ident) { h.Owner = other }); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	// A directory, of 3 blocks, and enough entries in it to make it grow.
	d, err := tv.vol.CreateDirectory(tv.mfd, "SUB.DIR", DirectoryOptions{Owner: &other, Allocation: 3}, tv.bm, tv.ib)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 120; i++ {
		f, err := tv.vol.CreateFileVersionWith(d, "A_RATHER_LONG_FILE_NAME_TO_FILL_BLOCKS_"+string(rune('A'+i%26))+string(rune('A'+i/26))+".DAT", 0,
			ondisk.RecAttr{}, &NewFileProfile{Owner: &user}, tv.bm, tv.ib)
		if err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if d.Blocks() <= 3 {
		t.Fatalf("the directory has %d blocks; the test meant it to grow", d.Blocks())
	}

	checkBooks(t, tv, k)

	// Versions beyond a limit purged; a file deleted while open, freed at
	// its last deaccess.
	for i := 0; i < 3; i++ {
		tv.file("V.DAT", user, 2)
	}

	if err := PurgeVersions(tv.mfd, "V.DAT", 1, tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	acc, err := tv.vol.Access(b.Header.Fid, AccessMode{})
	if err != nil {
		t.Fatal(err)
	}

	if err := DeleteFile(tv.mfd, "B.DAT", 1, tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	if err := acc.Deaccess(); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	// The quota file, grown past its first block.
	q, err := CreateQuotaFile(tv.vol, system, QuotaFileProtection)
	if err != nil {
		t.Fatal(err)
	}

	for member := uint16(1); member <= 20; member++ {
		if _, err := q.Add(uic(0o500, member), 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}

	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)

	// Every charge carried the tag of who asked: the File's or the
	// profile's (none here but the quota file's and the files'), and an
	// extend its file.
	for _, c := range k.charges {
		if c.Kind == ChargeExtend && c.File == nil {
			t.Errorf("an extend charge without its file: %+v", c)
		}
	}
}

// TestChargeRefused: what the keeper refuses isn't allocated.
func TestChargeRefused(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)
	k := startBooks(t, tv)
	user := uic(0o200, 0o201)
	refuse := errors.New("refused")

	free := tv.bm.FreeClusters()

	// A create.
	k.decide = func(QuotaCharge, int64) (uint32, error) { return 0, refuse }

	if _, err := tv.vol.CreateFileVersionWith(tv.mfd, "NO.DAT", 0, ondisk.RecAttr{}, &NewFileProfile{Owner: &user, Requester: "me"}, tv.bm, tv.ib); !errors.Is(err, refuse) {
		t.Errorf("create: %v, want the keeper's refusal", err)
	}

	if _, err := tv.mfd.Lookup("NO.DAT", 0); !errors.Is(err, ErrNotFound) {
		t.Error("the refused file is in the directory")
	}

	if c := k.charges[len(k.charges)-1]; c.Kind != ChargeCreate || c.Requester != "me" || c.Blocks != 1 || c.Owner != user {
		t.Errorf("the charge = %+v", c)
	}

	// A directory: its header allowed, its first blocks refused.
	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeCreate && c.Blocks > 1 {
			return 0, refuse
		}

		return c.Blocks, nil
	}

	if _, err := tv.vol.CreateDirectory(tv.mfd, "NODIR.DIR", DirectoryOptions{Owner: &user, Allocation: 2}, tv.bm, tv.ib); !errors.Is(err, refuse) {
		t.Errorf("directory: %v, want the keeper's refusal", err)
	}

	checkBooks(t, tv, k)

	// An extend.
	k.decide = nil
	f := tv.file("F.DAT", user, 1)
	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeExtend {
			return 0, refuse
		}

		return c.Blocks, nil
	}

	if err := Extend(f, tv.bm, tv.ib, 5); !errors.Is(err, refuse) || f.Blocks() != 1 {
		t.Errorf("extend: %v, %d blocks; want the refusal and 1 block", err, f.Blocks())
	}

	// An owner change.
	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeOwner {
			return 0, refuse
		}

		return c.Blocks, nil
	}

	other := uic(0o300, 1)
	if err := UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) { h.Owner = other }); !errors.Is(err, refuse) || f.Header.Owner != user {
		t.Errorf("owner change: %v, owner %v; want the refusal and %v", err, f.Header.Owner, user)
	}

	// Granted none: the owner changes, nothing charged to it, the old
	// owner credited.
	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeOwner {
			return 0, nil
		}

		return c.Blocks, nil
	}

	before := k.usage[user]

	if err := UpdateHeader(f, func(h *ondisk.FileHeader, _ *ondisk.Ident) { h.Owner = other }); err != nil || f.Header.Owner != other {
		t.Errorf("owner change granted none: %v, owner %v", err, f.Header.Owner)
	}

	if k.usage[other] != 0 || k.usage[user] != before-2 {
		t.Errorf("after an uncharged change: %v has %d, %v %d; want 0 and %d", other, k.usage[other], user, k.usage[user], before-2)
	}

	k.decide = nil
	// Only F.DAT's one block was taken (its header is in the index file):
	// nothing refused left space behind.
	if got := tv.bm.FreeClusters(); got != free-1 {
		t.Errorf("free clusters %d, want %d", got, free-1)
	}
}

// TestChargeCut: an extend granted less allocates what was granted, and
// a write past it is ErrDiskQuota, as VMS's last extend into the
// overdraft was cut.
func TestChargeCut(t *testing.T) {
	tv := newQuotaTestVolume(t, 1)
	k := startBooks(t, tv)
	user := uic(0o200, 0o201)

	f := tv.file("CUT.DAT", user, 0)
	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeExtend {
			return 2, nil
		}

		return c.Blocks, nil
	}

	if err := f.OpenForWrite(tv.bm, tv.ib); err != nil {
		t.Fatal(err)
	}

	f.ExtendQuantity = 5

	for vbn := uint32(1); vbn <= 2; vbn++ {
		if err := f.WriteBlock(vbn, make([]byte, ondisk.BlockSize)); err != nil {
			t.Fatalf("write %d: %v", vbn, err)
		}
	}

	if f.Blocks() != 2 {
		t.Errorf("%d blocks, want the 2 granted", f.Blocks())
	}

	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeExtend {
			return 0, ErrDiskQuota
		}

		return c.Blocks, nil
	}

	if err := f.WriteBlock(3, make([]byte, ondisk.BlockSize)); !errors.Is(err, ErrDiskQuota) {
		t.Errorf("write past the grant: %v, want ErrDiskQuota", err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	checkBooks(t, tv, k)
}

// TestClusterCharge: on a volume of 3-block clusters, an extend is
// charged whole clusters, and a grant of part of one is given back.
func TestClusterCharge(t *testing.T) {
	tv := newQuotaTestVolume(t, 3)
	k := startBooks(t, tv)
	user := uic(0o200, 0o201)

	f := tv.file("C.DAT", user, 1)
	if f.Blocks() != 3 || k.usage[user] != 4 {
		t.Errorf("%d blocks, %d charged; want 3 and 4", f.Blocks(), k.usage[user])
	}

	k.decide = func(c QuotaCharge, _ int64) (uint32, error) {
		if c.Kind == ChargeExtend {
			return 4, nil // a cluster and a bit
		}

		return c.Blocks, nil
	}

	if err := Extend(f, tv.bm, tv.ib, 7); err != nil {
		t.Fatal(err)
	}

	if f.Blocks() != 6 || k.usage[user] != 7 {
		t.Errorf("%d blocks, %d charged; want 6 and 7", f.Blocks(), k.usage[user])
	}

	checkBooks(t, tv, k)
}
