# SQL Store

`SqlStores` implements [Stores]/[Store] in the tables of a SQL database,
PostgreSQL or SQLite. It is for an app that already runs a database and keeps
small files: they live where the rest of its data lives, so there is one thing
to deploy and one to back up, and every replica of the app sees the same blobs.

It is written against `database/sql` alone. flob imports no driver: the caller
opens the database with the driver of its choice and hands flob the `*sql.DB`.

Like every `flob` backend it preserves the two invariants of the design: content
is **deduplicated** across stores, while a blob is **visible only to the store
that added it**.

## Construction

```go
import (
	"database/sql"

	"github.com/lesomnus/flob"
	_ "github.com/jackc/pgx/v5/stdlib" // or a SQLite driver
)

db, err := sql.Open("pgx", "postgres://...")
if err != nil {
	return err
}
stores, err := flob.NewSqlStores(flob.SqlConfig{
	DB:      db,
	Dialect: flob.SqlPostgres, // or flob.SqlSqlite
})
if err != nil {
	return err
}
// Makes the tables if they are not there; run it at every start.
if err := stores.Init(ctx); err != nil {
	return err
}
store := stores.Use("my-store")
```

| Field         | Default   | Meaning                                                                 |
|---------------|-----------|-------------------------------------------------------------------------|
| `DB`          | required  | The database. It is the caller's: flob never closes it.                 |
| `Dialect`     | required  | `SqlPostgres` or `SqlSqlite`.                                           |
| `TablePrefix` | `flob_`   | Put before every table's name, so that pools can share one database. `a-z`, `0-9` and `_`, not beginning with a digit, at most 48 bytes. |
| `ChunkSize`   | 256 KiB   | How many bytes of a blob one row holds. A blob keeps the size it was added with. |
| `MaxBlobSize` | 64 MiB    | The largest blob `Add` takes; a larger one is `ErrBlobTooLarge`. Negative takes any. |

`Init` is idempotent and safe to run from several processes at once: on
PostgreSQL it takes an advisory lock for the length of its transaction, on
SQLite each statement stands on its own. It records the layout in the meta
table and refuses tables of a layout it does not know.

### Init or Check

`Init` creates, so it needs the right to. The process that migrates the
database calls `Init`. Every other process -- one that serves without the right
to create tables, say -- may call `Check` at start instead: it only reads the
catalog and the meta table, takes no lock, and may run at any time, also while
another process runs `Init`. It answers nil when every table is there and of
the layout this build knows, and otherwise `ErrSqlNotInitialized`, naming every
missing table or both layouts, so the process can refuse to start rather than
fail at its first `Add`. A failure of the database or of the context is
returned as it is, and is not `ErrSqlNotInitialized`.

`Check` looks tables up where unqualified names resolve and `Init` creates
them: on PostgreSQL through the connection's `search_path` (`to_regclass`), on
SQLite in the main schema (`sqlite_master`), not in TEMP or attached schemas.

## Tables

With the default prefix:

```
flob_blob   (id, digest, size, chunk_size, touched)   one row per stored blob
flob_chunk  (blob_id, seq, data)                       its bytes, chunk_size at a time
flob_ref    (ns, digest, blob_id, size, labels, added) one row per store's reference
flob_meta   (k, v)                                     schema = 1
```

- `blob.id` is random. `blob.digest` is unique, and empty (NULL) while the blob
  is being written: a blob is visible to nothing until it has one. `touched` is
  the last time an `Add`, `Link` or `Erase` used the blob.
- `chunk` holds the bytes; an empty blob has no chunk rows. On PostgreSQL
  `data` is `BYTEA` stored out of line without compression (`STORAGE
  EXTERNAL`), since the bytes are usually compressed already; on SQLite it is a
  `BLOB`.
- `ref` is a store's reference: its namespace, the digest, the blob, the size,
  the labels in the same `Key: value` form the OS backend writes, and when the
  store added or last changed it. The namespace is kept in the encoding of
  [Namespace IDs](README.md#namespace-ids), since a `TEXT` column of PostgreSQL
  cannot hold every Go string (a NUL byte, invalid UTF-8); `Namespaces` answers
  the original IDs.
- Times are Unix nanoseconds from the clock of the process that wrote them.

Nothing relies on foreign keys: SQLite enforces them only where a connection
asks it to.

## Operations

- **`Add`** writes the bytes a chunk at a time, one statement each, under a blob
  row that has no digest yet: no transaction is held while it reads the
  caller's reader, and SQLite's one writer is not held for the length of an
  upload. Then one short transaction publishes it: it touches the blob already
  there with that digest and uses that one, or gives the new row its digest,
  and writes the reference. A digest that does not match, a blob over
  `MaxBlobSize`, or a reader that fails, removes what was written. A chunk is
  written only while its blob is still unpublished and there: an upload whose
  blob a reclaim took stops at its next chunk, without reading the rest. With a digest
  given, a store that already holds it answers `ErrAlreadyExists` without
  reading.
- **`Open`** answers a reader that reads one chunk at a time, under `Open`'s
  context, keeps only the chunk under its offset, and seeks by arithmetic. It
  holds no connection between calls. A chunk that is gone while the blob is
  read -- the reference was erased and a reclaim took the bytes -- is an error
  wrapping `ErrNotExist`, not a short read.
- **`Stat`** reads the reference; labels are read when `Labels` asks for them.
- **`Label`** replaces the labels and moves the time the reference was added.
- **`Link`** writes a reference to a blob another store of the same database
  and table prefix references, with a copy of its labels, in one transaction.
- **`LinkPool`** (`PoolLinker`) writes a reference to a blob the pool holds,
  whichever store added it, touching the blob in the same transaction as `Add`
  does. A blob is held until a reclaim takes it after its last reference is
  erased. It gives a store a reference by **knowing a digest**, without its
  bytes, which `Add` never does: weaker isolation, for a host that asks for it
  (see the [README](README.md#upload-straight-to-the-bucket)).
- **`Walk`** and **`Namespaces`** read a page of 256 rows at a time and yield it
  only once the page's rows are closed, so a loop body may call the store, even
  on a pool of one connection.

Every transaction begins with a write. SQLite starts a transaction as a reader,
and one that reads first and then writes cannot become the writer while
another connection writes; `database/sql` has no portable way to ask for
`BEGIN IMMEDIATE`.

## Erase and Reclaim

`Erase` removes the store's reference and touches the blob, in one transaction.
It does **not** remove the bytes, even when that was the last reference:
another `Add` may at that moment be about to reference the same blob, and
deleting it inline would race it.

`Reclaim(ctx, grace)` removes them -- see
[`Reclaimer`](README.md#reclaiming-erased-bytes). It removes every blob no
reference names whose last touch is older than `grace`: what an `Erase` left,
and what an `Add` wrote and never published, after a crash or a failure. Each
goes in a transaction of its own, whose delete of the blob's row asks again that
nothing references it and that its touch is the one the sweep listed, and the
chunks go only if the row did. An `Add` or `Link` that uses a blob touches it in
the transaction that writes its reference, so a sweep cannot take a blob from
under one. The count is every blob removed, published or not.

`grace` is the longest an `Add` may take, from writing its first chunk to
writing its reference; an `Add` slower than that may find its unpublished blob
gone and fail. Since `Erase` touches the blob, a sweep within `grace` of the
last `Erase` leaves it; the first one after removes it, and then no copy of its
bytes remains in the tables.

## Limits

- **Chunking.** A blob is `ChunkSize` bytes a row. Reading costs one query a
  chunk, and the last chunk read is held in memory.
- **`MaxBlobSize`.** A database is not where large files are best kept; the
  limit says so, 64 MiB unless set.
- **No staged uploads, fills, or presigned URLs.** `SqlStore` implements none of
  `Stager`, `Filler` and `Presigner`. A read-through cache with a SQL primary
  streams from its origin and writes with `Add`.
- **Chunks a stopped process leaves.** A reclaim that takes an unpublished
  blob while its `Add` is writing a chunk can leave that one chunk, which the
  `Add` removes when it fails, at its next chunk or at publishing. A process
  that stops in exactly that window leaves chunk rows no blob row names, and
  nothing here removes them. It is a leak of space, invisible to every read,
  like the ones the README
  [tolerates](README.md#deliberate-tolerance-of-leaks-under-concurrency); they
  are seen with `SELECT DISTINCT blob_id FROM flob_chunk c WHERE NOT EXISTS
  (SELECT 1 FROM flob_blob b WHERE b.id = c.blob_id)`.
- **The process clock.** `added` and `touched` come from the clock of the
  process that wrote them, so the processes sharing a database should agree on
  the time to within a small part of `grace`. A reclaim whose clock runs ahead
  takes leftovers sooner, and may take the unpublished blob of an `Add` still
  writing, which then fails; it never takes a referenced blob, which the
  comparison of touches guards, not the clock.

## What is the caller's

The `*sql.DB` is the caller's, and so is everything about it flob does not need
to decide:

- **SQLite.** Set a busy timeout (`PRAGMA busy_timeout`), or concurrent writers
  fail with "database is locked" rather than wait. WAL (`PRAGMA journal_mode =
  wal`) lets readers go on while one writes. A pool of one connection works:
  nothing in flob holds a connection while it waits on its caller.
- **PostgreSQL.** The pool's size, statement timeouts, and what removed rows
  leave behind: a reclaim deletes chunk rows, and their space comes back through
  (auto)vacuum.
- **Backups and replication.** The bytes are now in the database, so they are in
  its backups, its WAL, and its replicas, and they count toward their size.
  After a reclaim no copy remains in the tables; copies in backups are the
  operator's, as with every backend.
