# Media Series

How Media written one after another protect each other with erasure-coded parity: what each member
carries, what YATM keeps locally until later members are written, what the Library records, and how
Archive, Restore and Media Scan use it. The [glossary](../../CONTEXT.md) defines the words;
[Tape formats](tape-formats.md#framed-pax-tar) owns the container every member uses and
[Media and file I/O](media-io.md#transfer-layer) the transfer layer that writes it.

A Media series is an optional protection chosen for each new Media; Media outside a series take part in
nothing described here. A series does not protect against losing every Media at once, which needs an
offsite copy.

## Layout

- A series fixes its parameters when it is created: k data shards and m parity shards per parity
  group, the shard size S and the code, Cauchy Reed–Solomon over GF(2^8). k ≥ 1, m ≥ 1 and
  k + m ≤ 256. S is the user's estimated Media capacity divided by k + m, rounded down to a whole
  MiB so shard boundaries align with tar blocks and Tape records. The default is 4+2.
- The code is fixed in [the parity package](../../internal/parity/coder.go), not taken from a library:
  parity r of a group is the sum over data positions q of C[r][q] · d_q, with
  C[r][q] = 1 / ((k + r − 1) XOR (q − 1)) in GF(2^8) under the polynomial x^8 + x^4 + x^3 + x^2 + 1,
  and a golden test pins its output.
- Each member holds, in order, its Media header, a parity area of at most m parity shards and a data
  area of k data shards.
- Parity group g is numbered by the member whose sealing completes it: it has one data shard on each
  of the members g−k+1 … g, data position q on member g−k+q, and parity shard r on member g+r for
  r = 1 … m. Member i's data shard j belongs to group i+j−1. A member's k data shards therefore
  belong to k different groups, and its parity area protects earlier members.
- Member i carries min(m, i−1) parity shards, parity r of group i−r, in ascending group order. Data
  positions that would fall before member 1 count as zeros.
- Any window of k+m consecutive members survives the loss of up to m of them.
- The data area corresponds byte for byte to the Media, without filtering. Each write appends one
  tar object, a data Tape file on Tape and one file under `.yatm/data/` on other Media, and the data
  area is those objects in write order, with end blocks, padding, voided files and a truncated last
  file included. A write that publishes nothing adds no object: its Tape file stays in place and is
  never overwritten, and on other Media its file is removed. The Library records each member's data
  objects and their lengths, which map a data-area offset to a place on the Media.
- Data shard j is bytes (j−1)S to jS of the data area. Bytes a member never received, such as the
  unused end of a member that was not filled, count as zeros and are never written.
- Recovery uses the relations recorded when the members were written, never the layout or matrix
  formula: each parity shard records every data shard it covers together with that shard's
  coefficient, so the parity shard is a recorded linear equation over GF(2^8). A later layout, or
  another linear code such as one with local parity shards, therefore needs no change to how earlier
  members are read or rebuilt.

## Library Records

Following [Persistence](persistence.md), only values queried on their own are columns, the rest are
typed fields, and derivable facts are not stored.

- The series table holds the ID, name, k, m, S, code, and the creation and closing times. Creating a
  series in the write dialog creates its row.
- The parity shard table holds one row per parity shard written to Media: its series, group and
  index; the holding Media and the shard's place there (a Tape file number, or a path under
  `.yatm/parity/`); the payload length and SHA-256; its health with check time and Job, which Media
  Scan records separately from Position health; and, in a typed field, the group's data shards with
  their Media, series numbers, shard indexes, valid lengths and coefficients; those without data are left
  out. Parity shards are not Positions,
  because they are no File's copy.
- The Media table has series and series-number columns. Its typed profile holds the write state
  (writing or sealed), whether it is a closing Media, whether it is lost, the data object list, and
  each data shard's group and valid length.
- A Position on a member locates its copy by tar object and offset: the Tape file number, or
  the object path under `.yatm/data/`.
- Which bytes of the data area a data shard holds follows from the data object list and S, and
  scratch state from the files present and the parity shard table; neither is stored.
- Library JSONL backups and imports carry these tables, columns and profile facts.

## Later Work

These follow Media series and are tracked in [TODO](../../TODO.md):

- Recovery after a lost Library from Media headers and parity shards.
- Recovery after lost scratch, and repair of a local data shard from Media.
- A shortcut that restores a failed member's files and archives them again.
- Replacing a failed member by rebuilding it onto a new Media in its place.
