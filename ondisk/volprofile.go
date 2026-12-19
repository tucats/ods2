package ondisk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// A volume's security profile is kept in the first block of
// SECURITY.SYS (SecurityFileFid), which VMS reads when it mounts the
// volume: an object rights block in VMS's packed type-length-value form.
// Its layout was read from VMS-initialized volumes:
//
//	0:  longword  XOR check of bytes 4 to the last whole longword
//	4:  longword  0
//	8:  longword  total length, these 24 bytes and the items
//	12: word      the number of items (6 from INITIALIZE, 7 with an ACL)
//	14: 10 bytes  02 00, then zeros
//	24: items, each a word type, a word length (counting these four
//	    bytes), and the value
//
// The items INITIALIZE writes are the owner (ProfileOwner), a flags word
// (type 0x02, 02 08), eight zero bytes (0x08), the protection
// (ProfileProtection), four zero bytes (0x17), and the label
// (ProfileLabel). Items of other types are kept as they are.

// The item types this package names.
const (
	// ProfileOwner is the owner's UIC, a longword (EncodeUic's form).
	ProfileOwner uint16 = 0x0C

	// ProfileProtection is the protection: a longword for each of the
	// system, owner, group, and world categories, in that order, whose
	// low four bits are that category's field of the 16-bit protection
	// mask (a set bit denies: read, write, create, delete), its bit 4
	// set where the category is denied control (the group and the world),
	// and its other bits set.
	ProfileProtection uint16 = 0x09

	// ProfileLabel is the volume's label, its text without padding: the
	// label INITIALIZE gave the volume, which SET VOLUME/LABEL leaves.
	ProfileLabel uint16 = 0x14

	// ProfileACL is an entry of the volume's ACL: an ACE in VMS's form
	// (its length byte, type byte, flags word, access longword, and
	// identifier), placed before the label's item.
	ProfileACL uint16 = 0x0E
)

// volumeProfileHeader is the size of the profile's fixed header, before
// its items.
const volumeProfileHeader = 24

// ErrVolumeProfile is a SECURITY.SYS block that isn't a profile this
// package can read: too short, a total length outside the block, an item
// whose length runs past the total, or a check that doesn't match.
var ErrVolumeProfile = errors.New("ondisk: not a valid volume security profile")

// ProfileItem is one of a volume profile's items: its type and its value
// (the bytes after the item's four-byte type and length).
type ProfileItem struct {
	Type  uint16
	Value []byte
}

// VolumeProfile is a volume's security profile as SECURITY.SYS's first
// block holds it: its header's words, kept so that what this package
// doesn't interpret is written back as it was read, and its items in
// their order.
type VolumeProfile struct {
	// Header is the 24-byte header as read; Encode rewrites its check
	// (bytes 0 to 3) and its total length (bytes 8 to 11).
	Header [volumeProfileHeader]byte

	Items []ProfileItem
}

// NewVolumeProfile is the profile INITIALIZE writes for a volume owned
// by owner, with the protection mask protection, labeled label.
func NewVolumeProfile(owner Uic, protection uint16, label string) VolumeProfile {
	var p VolumeProfile

	binary.LittleEndian.PutUint16(p.Header[12:], 6)
	binary.LittleEndian.PutUint16(p.Header[14:], 2)

	p.Items = []ProfileItem{
		{Type: ProfileOwner, Value: EncodeUic(owner)},
		{Type: 0x02, Value: []byte{0x02, 0x08}},
		{Type: 0x08, Value: make([]byte, 8)},
		{Type: ProfileProtection, Value: protectionLongwords(protection)},
		{Type: 0x17, Value: make([]byte, 4)},
		{Type: ProfileLabel, Value: []byte(strings.TrimRight(label, " "))},
	}

	return p
}

// protectionLongwords is the protection item's value for the mask
// protection: each category's field in the low bits of a longword whose
// other bits are set, bit 4 (control) clear for the system and the
// owner, as INITIALIZE writes them.
func protectionLongwords(protection uint16) []byte {
	b := make([]byte, 16)

	for i := range 4 {
		field := uint32(protection>>(4*i)) & 0xF
		rest := uint32(0xFFFFFFF0)

		if i < 2 {
			rest = 0xFFFFFFE0
		}

		binary.LittleEndian.PutUint32(b[4*i:], field|rest)
	}

	return b
}

// DecodeVolumeProfile reads the profile at the start of b, SECURITY.SYS's
// first block. Every length is checked against the block, so a damaged
// block is ErrVolumeProfile, never a read past its end.
func DecodeVolumeProfile(b []byte) (VolumeProfile, error) {
	var p VolumeProfile

	if len(b) < volumeProfileHeader {
		return p, fmt.Errorf("%w: %d bytes", ErrVolumeProfile, len(b))
	}

	total := binary.LittleEndian.Uint32(b[8:])
	if total < volumeProfileHeader || total > uint32(len(b)) {
		return p, fmt.Errorf("%w: total length %d", ErrVolumeProfile, total)
	}

	if check := profileCheck(b[:total]); check != binary.LittleEndian.Uint32(b[0:]) {
		return p, fmt.Errorf("%w: check %#08x, computed %#08x", ErrVolumeProfile, binary.LittleEndian.Uint32(b[0:]), check)
	}

	copy(p.Header[:], b[:volumeProfileHeader])

	for off := uint32(volumeProfileHeader); off < total; {
		if total-off < 4 {
			return p, fmt.Errorf("%w: item header at %d past the total length", ErrVolumeProfile, off)
		}

		typ := binary.LittleEndian.Uint16(b[off:])
		length := uint32(binary.LittleEndian.Uint16(b[off+2:]))

		if length < 4 || length > total-off {
			return p, fmt.Errorf("%w: item %#04x at %d has length %d", ErrVolumeProfile, typ, off, length)
		}

		p.Items = append(p.Items, ProfileItem{Type: typ, Value: append([]byte(nil), b[off+4:off+length]...)})
		off += length
	}

	return p, nil
}

// profileCheck is the XOR of every whole longword of b after its first.
func profileCheck(b []byte) uint32 {
	var check uint32

	for off := 4; off+4 <= len(b); off += 4 {
		check ^= binary.LittleEndian.Uint32(b[off:])
	}

	return check
}

// Encode is the profile as SECURITY.SYS's first block holds it, padded
// with zeros to a block, its item count, total length, and check
// computed. A profile
// that doesn't fit a block, or an item longer than a length word can
// say, is an error.
func (p VolumeProfile) Encode() ([]byte, error) {
	b := make([]byte, volumeProfileHeader, BlockSize)
	copy(b, p.Header[:])

	for _, item := range p.Items {
		if len(item.Value) > 0xFFFF-4 {
			return nil, fmt.Errorf("ondisk: volume profile item %#04x is %d bytes long", item.Type, len(item.Value))
		}

		b = binary.LittleEndian.AppendUint16(b, item.Type)
		b = binary.LittleEndian.AppendUint16(b, uint16(4+len(item.Value)))
		b = append(b, item.Value...)
	}

	if len(b) > BlockSize {
		return nil, fmt.Errorf("ondisk: volume profile is %d bytes, more than a block", len(b))
	}

	if len(p.Items) > 0xFFFF {
		return nil, fmt.Errorf("ondisk: volume profile has %d items", len(p.Items))
	}

	binary.LittleEndian.PutUint16(b[12:], uint16(len(p.Items)))
	binary.LittleEndian.PutUint32(b[8:], uint32(len(b)))
	binary.LittleEndian.PutUint32(b[0:], profileCheck(b))

	return append(b, make([]byte, BlockSize-len(b))...), nil
}

// Item is the value of the profile's first item of type typ, and whether
// it has one.
func (p VolumeProfile) Item(typ uint16) ([]byte, bool) {
	for _, item := range p.Items {
		if item.Type == typ {
			return item.Value, true
		}
	}

	return nil, false
}

// SetItem gives the profile's first item of type typ the value value, or
// adds an item of that type at the end if it has none.
func (p *VolumeProfile) SetItem(typ uint16, value []byte) {
	value = append([]byte(nil), value...)

	for i := range p.Items {
		if p.Items[i].Type == typ {
			p.Items[i].Value = value

			return
		}
	}

	p.Items = append(p.Items, ProfileItem{Type: typ, Value: value})
}

// RemoveItem takes away every item of type typ.
func (p *VolumeProfile) RemoveItem(typ uint16) {
	kept := p.Items[:0]

	for _, item := range p.Items {
		if item.Type != typ {
			kept = append(kept, item)
		}
	}

	p.Items = kept
}

// Owner is the profile's owner, and whether it has one.
func (p VolumeProfile) Owner() (Uic, bool) {
	v, ok := p.Item(ProfileOwner)
	if !ok || len(v) != 4 {
		return Uic{}, false
	}

	u, err := DecodeUic(v)

	return u, err == nil
}

// SetOwner gives the profile the owner owner.
func (p *VolumeProfile) SetOwner(owner Uic) {
	p.SetItem(ProfileOwner, EncodeUic(owner))
}

// Protection is the profile's protection as a 16-bit mask, and whether
// it has one.
func (p VolumeProfile) Protection() (uint16, bool) {
	v, ok := p.Item(ProfileProtection)
	if !ok || len(v) != 16 {
		return 0, false
	}

	var mask uint16
	for i := range 4 {
		mask |= uint16(binary.LittleEndian.Uint32(v[4*i:])&0xF) << (4 * i)
	}

	return mask, true
}

// SetProtection gives the profile the protection mask protection. Each
// category's longword keeps its other bits as they were (control among
// them), or takes INITIALIZE's if the profile had no protection.
func (p *VolumeProfile) SetProtection(protection uint16) {
	v, ok := p.Item(ProfileProtection)
	if !ok || len(v) != 16 {
		p.SetItem(ProfileProtection, protectionLongwords(protection))

		return
	}

	v = append([]byte(nil), v...)
	for i := range 4 {
		word := binary.LittleEndian.Uint32(v[4*i:])&^0xF | uint32(protection>>(4*i))&0xF
		binary.LittleEndian.PutUint32(v[4*i:], word)
	}

	p.SetItem(ProfileProtection, v)
}

// Label is the profile's label, and whether it has one.
func (p VolumeProfile) Label() (string, bool) {
	v, ok := p.Item(ProfileLabel)

	return string(v), ok
}

// SetLabel gives the profile the label label, without its padding.
func (p *VolumeProfile) SetLabel(label string) {
	p.SetItem(ProfileLabel, []byte(strings.TrimRight(label, " ")))
}

// ACL is the volume's ACL: the values of its ProfileACL items, in order,
// one after another (each an ACE with its own length).
func (p VolumeProfile) ACL() []byte {
	var raw []byte

	for _, item := range p.Items {
		if item.Type == ProfileACL {
			raw = append(raw, item.Value...)
		}
	}

	return raw
}

// SetACL makes aces, each an ACE in VMS's form, the volume's ACL: an item
// for each, where VMS 7.1 put its one (before the label's item, or at
// the end without one), and none for an empty ACL. An item for each ACE
// is unconfirmed, VMS having been seen with one ACE only.
func (p *VolumeProfile) SetACL(aces [][]byte) {
	p.RemoveItem(ProfileACL)

	items := make([]ProfileItem, 0, len(aces))
	for _, ace := range aces {
		items = append(items, ProfileItem{Type: ProfileACL, Value: append([]byte(nil), ace...)})
	}

	at := len(p.Items)

	for i, item := range p.Items {
		if item.Type == ProfileLabel {
			at = i

			break
		}
	}

	p.Items = append(p.Items[:at], append(items, p.Items[at:]...)...)
}
