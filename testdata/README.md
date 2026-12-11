# Test fixtures

Small ODS-2 volume images used by the automated test suite, in both
supported container framings:

- a plain image (raw ODS-2 volume bytes, 512-byte-block-aligned)
- a raw CD-ROM sector dump (2352 bytes/sector: 12-byte sync + 4-byte header +
  2048 bytes user data + ECC/EDC)

The full-size sample images used for manual/local smoke testing
(`image.iso`, `image2.iso` from the reference C project) are not committed
here due to their size (~200MB each); point an environment variable or flag
at a local copy for those tests instead.

## quota/

`quota-pass1.bin`, `quota-pass2.bin`, and `quota-pass3.bin` are the
blocks of three real VMS 7.1 quota files (`[000000]QUOTA.SYS;1`), copied
byte for byte from volumes VMS made and managed with SYSMAN's DISKQUOTA
commands (govax's disk quota probe, `testdata/dq164` in the govax
repository). The first two are one block; the third is two, the file
having grown past 16 entries. They hold only quota records (owners,
usages, quotas), and are what `ondisk`'s and `volume`'s quota tests hold
this package's quota file to.
