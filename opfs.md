# OPFS Store

`OpfsStores` implements [Stores]/[Store] over a directory of the browser's
Origin Private File System, for a program compiled to `GOOS=js GOARCH=wasm`
that runs in a **dedicated worker** -- payday's sandbox server is one. It is
built only for `js && wasm`.

```go
stores, err := flob.NewOpfsStores(ctx, "payday/blobs") // below navigator.storage.getDirectory()
defer stores.Close()
```

It implements `Store`, `Linker`, `PoolLinker`, `Walker`, `Namespacer` and
`Reclaimer`. It does not stage uploads, fill, or presign: there is no URL to
hand out.

This document is the layout's specification: another implementation (a Rust
port is planned) reads and writes the same directory by it.

## Which API

The store uses **synchronous access handles**
(`FileSystemFileHandle.createSyncAccessHandle()`): `read`, `write`, `truncate`,
`flush`, `getSize` and `close` are synchronous calls, which fit Go's blocking
`io.Reader`/`io.Writer` and position every read and write (`{at: offset}`), so
a blob is copied through one buffer of a fixed size.

- **Where it runs.** Browsers offer these handles in dedicated workers only:
  not on a page's main thread, not in a shared or service worker. That is
  where payday's server runs. The async API (`createWritable`, `getFile`)
  would run elsewhere, but writes through a stream that is only visible at
  `close()`, and `createWritable` came late to Safari; nothing here needs it.
- **Browsers.** The synchronous form is in Chromium since 108 and Firefox
  since 111. Only Chromium (151, Playwright's build 1234) was tested; Safari's
  and Firefox's should be checked before relying on them.
- **Exclusive per file.** An access handle in the default (`readwrite`) mode
  is exclusive: while one is open on a file, no other handle, writable, or
  removal of the file succeeds, in any worker or tab of the origin. The store
  uses that as its lock (see [One owner](#one-owner)), shares one handle among
  the readers of a blob, and defers removing a blob's bytes until its last
  reader closes.
- **Promises.** Getting a directory, a file handle, an access handle, or
  removing an entry returns a promise even here. Go awaits one by blocking its
  goroutine on a channel that `then`/`catch` callbacks (each a `js.FuncOf`,
  released afterwards) send to; the JS event loop runs meanwhile. A store
  method must therefore be called from a goroutine, never synchronously from
  inside a `js.FuncOf` callback, which would block the event loop the promise
  needs. An OPFS call once started runs to its end; a canceled context is seen
  between calls.
- **No rename.** `FileSystemHandle.move()` exists in Chromium but not in every
  browser, and no specification makes it atomic. The layout does not need a
  rename: the bytes are written under a name of their own and a record under
  the digest, written after them, is what makes them a blob.

## Layout

Everything is under the directory the host names, `<root>`:

```
<root>/LOCK                         empty; the owner holds an access handle on it
<root>/data/<name>                  the bytes of one blob, or what an Add left
<root>/blob/<algo>/<hex>            blob record: which data file holds <algo>:<hex>, and its size
<root>/refs/<store>/<algo>/<hex>    reference marker: this store has <algo>:<hex>; size, added, labels
```

- `<algo>` is `sha256`, `sha384` or `sha512`; `<hex>` is the digest's
  lowercase hex encoding (64, 96 or 128 characters).
- `<name>` is 32 lowercase hex characters: 16 random bytes chosen by the Add
  that wrote the file. It says nothing about the content.
- `<store>` is the namespace ID encoded as one segment, by the rule of the OS
  and S3 stores (see [Namespace IDs](README.md#namespace-ids)): a nonempty
  ASCII name of letters, digits, `_`, `-` and `.` stays as it is, unless it
  ends in `.` or is a Windows device name; any other ID is `~` followed by
  unpadded URL-safe base64 of its bytes. `a/b` is `~YS9i`, the empty ID is `~`,
  `..` is `~Li4`. An encoded segment must decode and encode back to itself.
- Directories are created when first needed and never removed by the store.

### Record files

A blob record and a reference marker are **record files**: a sequence of
lines, each one JSON object (UTF-8, no raw newline inside, since JSON escapes
newlines in strings) followed by one `\n` (0x0A).

> The record a record file holds is its **last line that ends in `\n` and is a
> valid record** of its kind. Bytes after the last `\n` are a line whose
> writing was cut short and are ignored. A file with no such line holds no
> record, and is treated as absent.

A reader ignores members it does not know, and must not depend on the order
of members or on whitespace. A writer writes one object per line, as below.

**Blob record**, `blob/<algo>/<hex>`, one line:

```
{"size":7,"data":"8c1f6a0e3b2d4c5e6f708192a3b4c5d6"}\n
```

| member | type | valid when |
| --- | --- | --- |
| `size` | integer | `>= 0`; the length of the data file in bytes |
| `data` | string | 32 lowercase hex characters: the data file's `<name>` |

**Reference marker**, `refs/<store>/<algo>/<hex>`, one line per change:

```
{"added":"2026-12-12T08:09:10.123Z","size":7,"labels":{"Media-Type":["text/plain"]}}\n
{"added":"2026-12-12T08:15:00.5Z","size":7,"labels":{"Media-Type":["text/html"],"Version":["2"]}}\n
```

| member | type | valid when |
| --- | --- | --- |
| `added` | string | an RFC 3339 timestamp; this implementation writes UTC with up to nine fraction digits, trailing zeros dropped |
| `size` | integer | `>= 0`; the blob's size, equal to its record's |
| `labels` | object | optional: label key to an array of string values, keys exactly as given; absent when there are none |

`Info.Added` is the last record's `added`. Label values are strings; bytes
that are not UTF-8 are written as U+FFFD.

### Data files

`data/<name>` holds the bytes of a blob, nothing else -- no header -- or bytes
an Add wrote and did not publish. A data file is part of a blob **only** while
a blob record names it.

## Visibility

- A store **has** a blob `<algo>:<hex>` when `refs/<store>/<algo>/<hex>` holds
  a record. `Stat`, `Label`, `Link` (on both sides), `Walk` and an `Add`'s
  duplicate check read that file only.
- The **pool holds** a blob when `blob/<algo>/<hex>` holds a record.
  `LinkPool` reads that file; `Open` reads the marker, then the record, then
  opens the data file the record names and refuses one whose length is not the
  recorded size.
- A blob record's presence alone never makes a blob visible to a store; a
  marker does. A marker whose blob has no record is broken: `Open` answers
  `ErrNotExist`, and a sweep removes it.

## The invariant, and the order of writes

> **A blob record under a digest is written only after the data file it names
> is complete, flushed, and has been verified to have that digest and that
> size. A reference marker is written only after the record it relies on.**
> Removal is in the reverse order: the marker, then -- when it was the last
> one -- the record, then the data file.

So at every instant, whatever is cut short: a record names whole, verified
bytes; a half-written blob is a data file that no record names, which is never
taken for a blob, by this implementation or another that follows this
document. The worker can be terminated, or the tab closed, at any point.

**Add** (`Add(ctx, m, r)` in namespace `<store>`):

1. If `m.Digest` is given and this store's marker holds a record: answer
   `ErrAlreadyExists` without reading `r`.
2. Create `data/<name>` with a fresh random name, and write all of `r` to it
   through an access handle, hashing as it goes (the algorithm of `m.Digest`,
   or SHA-256). `flush()`, `close()`.
3. If the digest is not `m.Digest`: remove the data file, `ErrDigestMismatch`.
4. Under the store's lock: if this store's marker holds a record, remove the
   data file, `ErrAlreadyExists`. If the pool holds the blob already, remove
   the data file (the bytes are kept once). Otherwise write the blob record
   (create, write the line at 0, truncate to its length, `flush()`, `close()`).
5. Write the marker's first line the same way. Only now has the store the blob.

Writing a record file over one that holds no record (an unfinished one)
truncates it.

**Link** and **LinkPool** write a marker -- with the source marker's size and
labels, or with the record's size and the given labels -- after reading that
the source marker, or the blob record, holds a record. They never write a
blob record.

**Label** appends one line to the marker: it is written where the last
complete line ends (so a cut-short line before it is overwritten), the file is
truncated after it, and flushed. Cut short, the previous line stays the last
complete one, and the labels are the ones before. A marker grows by one line
per `Label`; it is not compacted.

**Erase** removes the store's marker. If no marker for the digest is left in
any namespace -- a file under the name counts, finished or not -- it removes
the blob record and then the data file. When a reader has the data file open,
its removal waits for the last reader to close; the record is gone already, so
the blob is absent meanwhile and the bytes are a data file no record names.

## What a reader ignores, what a sweeper removes

A reader **ignores**: bytes after the last `\n` of a record file; a record file
with no valid line; anything whose name is not of the layout (another `<algo>`,
a `<hex>` of the wrong length or with uppercase, a `<store>` segment that is
not canonical, a `data/` name that is not 32 lowercase hex characters, a
directory where a file is expected, or the reverse). It never takes a data file
for a blob by its name or its content.

A **sweep** runs as the store is opened and as `Reclaim` runs, by the owner
only, and removes in this order:

1. markers that hold no record, and markers whose blob record holds none;
2. blob records that hold no record, or that no remaining marker of any
   namespace references -- each record before the data file it names;
3. data files that no remaining record names, except those an `Add` of the
   current owner is writing or a reader has open.

It removes nothing whose name is not of the layout. After a sweep, every file
of the layout is part of a blob some store has.

## One owner

The owner holds an access handle on `<root>/LOCK` from opening until `Close`.
Since such a handle is exclusive per file across the origin, a second opener
-- in the same worker, another worker, or another tab -- fails to get one, and
`NewOpfsStores` answers **`ErrOpfsInUse`**; it changes nothing. Another
implementation must take the same lock the same way before it reads or writes
anything else, and must not open a directory without it.

The lock is released when the owner closes it or its worker ends. After
`Worker.terminate()`, Chromium released it a moment later (the next attempt,
~5 ms after, succeeded), so an opener following a terminated owner retries
`ErrOpfsInUse` for a short while.

Because one owner writes at a time, and it serializes every write of record
files under one lock in its process, erasing the last reference removes the
bytes **inline**: no other writer can reference the blob between seeing that
no marker is left and removing the record. That is the difference from S3,
which never deletes inline because it has no such owner. `Reclaim(ctx, grace)`
is the sweep above: it has only what a terminated owner left to take, and the
open sweep has taken that already, so it usually finds nothing. Since the owner
knows which data files its own Adds are writing, it skips those whatever
`grace` is; `grace` must still be positive, as for every `Reclaimer`. The count
is data files removed.

## Memory

Bytes cross between Go and JS 1 MiB at a time (`opfsChunk`): an `Add` holds
one 1 MiB Go buffer and one 1 MiB `Uint8Array`, a reader one `Uint8Array` of at
most 1 MiB, allocated on its first read. A blob is never held whole. Adding a
64 MiB blob and reading it back in ranges and in full allocated 3 MiB of Go
memory in all, and grew the wasm memory by under 5 MiB, in Chromium 151.

An `Add` of bytes the pool already holds writes them to a data file to verify
them, then removes it: the second copy takes space only while the `Add` runs.

Space is given back when a data file is removed: `navigator.storage.estimate()`
went from 16,780,140 bytes with a 16 MiB blob to 1,726 after its last `Erase`.

## Costs and limits

- Each operation is a few awaited OPFS calls: `Stat` reads one file, `Open`
  two and opens a third. `Erase` of a store's reference looks for a marker of
  the digest in every namespace the directory has. Opening the store reads
  every record file, to sweep.
- Every record file is read and written under one lock per pool, so record
  operations of one pool are serialized; reading a blob's bytes and writing an
  `Add`'s data file are not.
- OPFS names are case-sensitive in Chromium. Long namespace IDs are limited by
  the browser's name length, as by a filesystem's for the OS store.
- Quota is the host's: a write the browser refuses fails the `Add`, which
  removes its data file.

## Testing

The tests run in a real browser, in a worker: `opfstest/run.mjs` serves the
test binary compiled to js/wasm and the toolchain's own `wasm_exec.js`, starts
a dedicated worker in headless Chromium that runs it, streams its output, and
exits with its exit code. It works as a `go test -exec` wrapper:

```sh
(cd opfstest && npm ci)
GOOS=js GOARCH=wasm go test -exec "node $PWD/opfstest/run.mjs" -run Opfs -v .
```

The browser is the one of the pinned `playwright-core` (`npx playwright-core
install --only-shell chromium`), or `FLOB_CHROMIUM` names one. The contract of
`flobtest` runs against the store there; the tests that terminate a worker in
the middle of an `Add` start the same binary in a nested worker and terminate
it while it writes the bytes, after they are written, and after the record is.
