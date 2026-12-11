package flob

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
)

var (
	_ Stores     = (*SqlStores)(nil)
	_ Store      = (*SqlStore)(nil)
	_ Linker     = (*SqlStore)(nil)
	_ PoolLinker = (*SqlStore)(nil)
	_ Walker     = (*SqlStore)(nil)
	_ Namespacer = (*SqlStores)(nil)
	_ Reclaimer  = (*SqlStores)(nil)
)

// SqlDialect is the database a [SqlStores] speaks to.
type SqlDialect int

const (
	SqlPostgres SqlDialect = iota + 1
	SqlSqlite
)

// SqlConfig configures [NewSqlStores].
type SqlConfig struct {
	// DB is the database, required. It is the caller's: flob never closes it,
	// and leaves the pool's size, SQLite's busy timeout and journal mode to
	// whoever opened it.
	DB *sql.DB
	// Dialect is the database DB speaks to, required.
	Dialect SqlDialect
	// TablePrefix is put before the name of every table, so that several pools
	// can share one database. Empty is "flob_". It may hold only a-z, 0-9 and
	// '_', may not begin with a digit, and is at most 48 bytes long.
	TablePrefix string
	// ChunkSize is how many bytes of a blob one row holds. Zero is 256 KiB. A
	// blob keeps the chunk size it was added with.
	ChunkSize int
	// MaxBlobSize is the largest blob Add takes; a larger one is
	// [ErrBlobTooLarge]. Zero is 64 MiB; a negative size takes any.
	MaxBlobSize int64
}

const (
	sqlDefaultPrefix      = "flob_"
	sqlDefaultChunkSize   = 256 << 10
	sqlDefaultMaxBlobSize = 64 << 20

	// sqlSchema is the layout Init makes, kept in the meta table so that a
	// later layout can tell.
	sqlSchema = "1"
	// sqlPage is how many rows an enumeration or a reclaim reads at once.
	sqlPage = 256
	// sqlPublishAttempts is how often a publish runs before its error is
	// returned: two publishers of one digest collide on its unique index, and
	// the one that loses finds the other's blob when it runs again.
	sqlPublishAttempts = 3
)

// SqlStores is a content-addressable [Stores] kept in the tables of a SQL
// database, PostgreSQL or SQLite, through database/sql alone: the caller opens
// the database with the driver of its choice. See sql.md.
//
// It implements [Linker], [PoolLinker] and [Walker] on its stores, and [Namespacer] and
// [Reclaimer]. It does not implement [Stager], [Filler] or [Presigner].
type SqlStores struct {
	db          *sql.DB
	dialect     SqlDialect
	prefix      string
	chunkSize   int
	maxBlobSize int64 // negative: no limit
	q           sqlQueries
}

// NewSqlStores builds a [SqlStores] from cfg. It does not touch the database:
// [SqlStores.Init] makes the tables.
func NewSqlStores(cfg SqlConfig) (*SqlStores, error) {
	if cfg.DB == nil {
		return nil, errors.New("sql: database is required")
	}
	switch cfg.Dialect {
	case SqlPostgres, SqlSqlite:
	default:
		return nil, fmt.Errorf("sql: invalid dialect %d", cfg.Dialect)
	}
	prefix := cfg.TablePrefix
	if prefix == "" {
		prefix = sqlDefaultPrefix
	}
	if !validSqlPrefix(prefix) {
		return nil, fmt.Errorf("sql: invalid table prefix %q", prefix)
	}
	chunkSize := cfg.ChunkSize
	if chunkSize == 0 {
		chunkSize = sqlDefaultChunkSize
	}
	if chunkSize < 0 || chunkSize > 1<<30 {
		return nil, fmt.Errorf("sql: chunk size must be between 1 byte and 1GiB")
	}
	maxBlobSize := cfg.MaxBlobSize
	if maxBlobSize == 0 {
		maxBlobSize = sqlDefaultMaxBlobSize
	}

	s := &SqlStores{
		db:          cfg.DB,
		dialect:     cfg.Dialect,
		prefix:      prefix,
		chunkSize:   chunkSize,
		maxBlobSize: maxBlobSize,
	}
	s.q = newSqlQueries(s.bind, s.bytesType())
	return s, nil
}

// validSqlPrefix keeps a prefix a plain identifier, which needs no quoting,
// and short enough that PostgreSQL does not cut the longest name made of it.
func validSqlPrefix(p string) bool {
	if p == "" || len(p) > 48 || p[0] >= '0' && p[0] <= '9' {
		return false
	}
	for _, c := range []byte(p) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// bind puts the table prefix where a statement says {p}, and, on PostgreSQL,
// numbers its placeholders. No statement here has a '?' of its own.
func (s *SqlStores) bind(q string) string {
	q = strings.ReplaceAll(q, "{p}", s.prefix)
	if s.dialect != SqlPostgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c != '?' {
			b.WriteRune(c)
			continue
		}
		n++
		b.WriteString("$" + strconv.Itoa(n))
	}
	return b.String()
}

type sqlQueries struct {
	refExists, refStat, refLabels, refOpen, refSource      string
	refInsert, refLabel, refDelete, refPage, namespacePage string
	blobStage, blobTouchDigest, blobByDigest, blobPublish  string
	blobSizeByDigest                                       string
	blobTouchRef, blobDropStaged, blobExists               string
	blobCandidates, blobReclaim                            string
	chunkInsert, chunkRead, chunkDelete                    string
}

func newSqlQueries(bind func(string) string, bytesType string) sqlQueries {
	page := strconv.Itoa(sqlPage)
	return sqlQueries{
		refExists:     bind(`SELECT 1 FROM {p}ref WHERE ns = ? AND digest = ?`),
		refStat:       bind(`SELECT size, added FROM {p}ref WHERE ns = ? AND digest = ?`),
		refLabels:     bind(`SELECT labels FROM {p}ref WHERE ns = ? AND digest = ?`),
		refOpen:       bind(`SELECT r.size, r.added, r.blob_id, b.chunk_size FROM {p}ref r JOIN {p}blob b ON b.id = r.blob_id WHERE r.ns = ? AND r.digest = ?`),
		refSource:     bind(`SELECT blob_id, size, labels FROM {p}ref WHERE ns = ? AND digest = ?`),
		refInsert:     bind(`INSERT INTO {p}ref (ns, digest, blob_id, size, labels, added) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`),
		refLabel:      bind(`UPDATE {p}ref SET labels = ?, added = ? WHERE ns = ? AND digest = ?`),
		refDelete:     bind(`DELETE FROM {p}ref WHERE ns = ? AND digest = ?`),
		refPage:       bind(`SELECT digest, size, added FROM {p}ref WHERE ns = ? AND digest > ? ORDER BY digest LIMIT ` + page),
		namespacePage: bind(`SELECT DISTINCT ns FROM {p}ref WHERE ns > ? ORDER BY ns LIMIT ` + page),

		blobStage:        bind(`INSERT INTO {p}blob (id, digest, size, chunk_size, touched) VALUES (?, NULL, 0, ?, ?)`),
		blobTouchDigest:  bind(`UPDATE {p}blob SET touched = ? WHERE digest = ?`),
		blobByDigest:     bind(`SELECT id FROM {p}blob WHERE digest = ?`),
		blobSizeByDigest: bind(`SELECT id, size FROM {p}blob WHERE digest = ?`),
		blobPublish:      bind(`UPDATE {p}blob SET digest = ?, size = ?, touched = ? WHERE id = ? AND digest IS NULL`),
		blobTouchRef:     bind(`UPDATE {p}blob SET touched = ? WHERE id = (SELECT blob_id FROM {p}ref WHERE ns = ? AND digest = ?)`),
		blobDropStaged:   bind(`DELETE FROM {p}blob WHERE id = ? AND digest IS NULL`),
		blobExists:       bind(`SELECT 1 FROM {p}blob WHERE id = ?`),
		blobCandidates:   bind(`SELECT b.id, b.touched FROM {p}blob b WHERE b.touched < ? AND b.id > ? AND NOT EXISTS (SELECT 1 FROM {p}ref r WHERE r.blob_id = b.id) ORDER BY b.id LIMIT ` + page),
		blobReclaim:      bind(`DELETE FROM {p}blob WHERE id = ? AND touched < ? AND touched = ? AND NOT EXISTS (SELECT 1 FROM {p}ref WHERE blob_id = ?)`),

		// Only while the blob is still staged: a reclaim that took its row
		// stops the upload at its next chunk. A parameter in a SELECT list
		// has no column to take its type from, so it is cast.
		chunkInsert: bind(`INSERT INTO {p}chunk (blob_id, seq, data) SELECT CAST(? AS TEXT), CAST(? AS INTEGER), CAST(? AS ` + bytesType + `) WHERE EXISTS (SELECT 1 FROM {p}blob WHERE id = ? AND digest IS NULL)`),
		chunkRead:   bind(`SELECT data FROM {p}chunk WHERE blob_id = ? AND seq = ?`),
		chunkDelete: bind(`DELETE FROM {p}chunk WHERE blob_id = ?`),
	}
}

// bytesType is the column type of bytes.
func (s *SqlStores) bytesType() string {
	if s.dialect == SqlPostgres {
		return "BYTEA"
	}
	return "BLOB"
}

// Init makes the tables if they are not there, and checks that tables which
// are there are of the layout this version knows. It may run any number of
// times, from any number of processes at once.
func (s *SqlStores) Init(ctx context.Context) error {
	bytesType := s.bytesType()
	tables := []string{
		`CREATE TABLE IF NOT EXISTS {p}blob (id TEXT PRIMARY KEY, digest TEXT UNIQUE, size BIGINT NOT NULL, chunk_size INTEGER NOT NULL, touched BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS {p}chunk (blob_id TEXT NOT NULL, seq INTEGER NOT NULL, data ` + bytesType + ` NOT NULL, PRIMARY KEY (blob_id, seq))`,
		`CREATE TABLE IF NOT EXISTS {p}ref (ns TEXT NOT NULL, digest TEXT NOT NULL, blob_id TEXT NOT NULL, size BIGINT NOT NULL, labels ` + bytesType + `, added BIGINT NOT NULL, PRIMARY KEY (ns, digest))`,
		`CREATE INDEX IF NOT EXISTS {p}ref_blob_id ON {p}ref (blob_id)`,
		`CREATE TABLE IF NOT EXISTS {p}meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
		`INSERT INTO {p}meta (k, v) VALUES ('schema', '` + sqlSchema + `') ON CONFLICT DO NOTHING`,
	}

	if s.dialect == SqlSqlite {
		// Each statement commits on its own and none undoes another, so a
		// process that stops halfway leaves what the next Init finishes.
		for _, q := range tables {
			if _, err := s.db.ExecContext(ctx, s.bind(q)); err != nil {
				return fmt.Errorf("sql: init: %w", err)
			}
		}
		return s.checkSchema(ctx, s.db)
	}

	// PostgreSQL: replicas that start together would race on the catalog
	// with CREATE ... IF NOT EXISTS, so one at a time, in one transaction.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sql: init: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "flob:"+s.prefix); err != nil {
		return fmt.Errorf("sql: init: %w", err)
	}
	var fresh bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL`, s.prefix+"chunk").Scan(&fresh); err != nil {
		return fmt.Errorf("sql: init: %w", err)
	}
	for _, q := range tables {
		if _, err := tx.ExecContext(ctx, s.bind(q)); err != nil {
			return fmt.Errorf("sql: init: %w", err)
		}
	}
	if fresh {
		// The bytes are mostly compressed already: keep them out of line,
		// without an attempt to compress them again.
		if _, err := tx.ExecContext(ctx, s.bind(`ALTER TABLE {p}chunk ALTER COLUMN data SET STORAGE EXTERNAL`)); err != nil {
			return fmt.Errorf("sql: init: %w", err)
		}
	}
	if err := s.checkSchema(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sql: init: %w", err)
	}
	return nil
}

// sqlTables are the tables Init makes, by the name after the prefix.
var sqlTables = []string{"blob", "chunk", "ref", "meta"}

// Check answers whether the tables are there and of the layout this version
// knows, without writing: no DDL, no lock, nothing a process without the right
// to create tables could not do. It is for a process that does not migrate, to
// refuse to start on a database nobody ran [SqlStores.Init] on, rather than
// fail at its first Add.
//
// A missing table or an unknown layout is [ErrSqlNotInitialized], with every
// missing table named or both layouts given; an error of the database or of
// ctx is returned wrapped, and is not.
//
// Tables are looked up in the catalog where unqualified names resolve: on
// PostgreSQL through the connection's search_path, as Init creates them; on
// SQLite in the main schema, where Init creates them, not in TEMP or attached
// ones.
func (s *SqlStores) Check(ctx context.Context) error {
	var missing []string
	for _, table := range sqlTables {
		ok, err := s.tableExists(ctx, s.prefix+table)
		if err != nil {
			return fmt.Errorf("sql: check: %w", err)
		}
		if !ok {
			missing = append(missing, s.prefix+table)
		}
	}
	if len(missing) > 0 {
		what := "table " + missing[0] + " is"
		if len(missing) > 1 {
			what = "tables " + strings.Join(missing, ", ") + " are"
		}
		return fmt.Errorf("%w: %s missing; Init makes them", ErrSqlNotInitialized, what)
	}
	return s.checkSchema(ctx, s.db)
}

func (s *SqlStores) tableExists(ctx context.Context, name string) (bool, error) {
	var found bool
	var err error
	if s.dialect == SqlPostgres {
		err = s.db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&found)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, name).Scan(&found)
	}
	return found, err
}

// checkSchema answers whether the meta table holds the schema this version
// knows; Init and Check both ask it.
func (s *SqlStores) checkSchema(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var v string
	err := q.QueryRowContext(ctx, s.bind(`SELECT v FROM {p}meta WHERE k = 'schema'`)).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %smeta holds no schema; Init writes it", ErrSqlNotInitialized, s.prefix)
	}
	if err != nil {
		return fmt.Errorf("sql: read schema: %w", err)
	}
	if v != sqlSchema {
		return fmt.Errorf("%w: tables under %q are of schema %q and this version knows schema %q", ErrSqlNotInitialized, s.prefix, v, sqlSchema)
	}
	return nil
}

// Use answers the store of namespace id. It writes nothing: a namespace is in
// the tables once it holds a reference.
func (s *SqlStores) Use(id string) Store {
	return &SqlStore{g: s, id: id, ns: namespaceSegment(id)}
}

// SqlStore is one namespace of a [SqlStores].
type SqlStore struct {
	g  *SqlStores
	id string
	ns string // id as namespaceSegment encodes it: a TEXT column holds any
}

func sqlNow() int64 { return time.Now().UnixNano() }

func sqlBlobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// sqlLabels is the column value of labels: NULL for none.
func sqlLabels(l Labels) (any, error) {
	if len(l) == 0 {
		return nil, nil
	}
	var b bytes.Buffer
	if err := writeLabels(&b, l); err != nil {
		return nil, err
	}
	if b.Len() == 0 {
		return nil, nil
	}
	return b.Bytes(), nil
}

func sqlReadLabels(b []byte) (Labels, error) {
	if len(b) == 0 {
		return nil, nil
	}
	return readLabels(bytes.NewReader(b))
}

func rowsAffected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Add implements [Store]. The bytes are written a chunk at a time, each in
// its own statement, under a blob row without a digest; one short transaction
// then gives the row its digest, or finds the bytes already there and uses
// those, and writes the reference.
func (s *SqlStore) Add(ctx context.Context, m Meta, r io.Reader) (Meta, error) {
	algo := Canonical
	if m.Digest != "" {
		d, err := m.Digest.Sanitize()
		if err != nil {
			return m, err
		}
		m.Digest = d
		algo = d.Algorithm()

		var one int
		err = s.g.db.QueryRowContext(ctx, s.g.q.refExists, s.ns, string(d)).Scan(&one)
		if err == nil {
			return m, ErrAlreadyExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
	}

	id, err := sqlBlobID()
	if err != nil {
		return m, err
	}
	if _, err := s.g.db.ExecContext(ctx, s.g.q.blobStage, id, s.g.chunkSize, sqlNow()); err != nil {
		return m, fmt.Errorf("stage blob: %w", err)
	}
	staged := true
	defer func() {
		if staged {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			s.g.dropStaged(ctx, id)
		}
	}()

	h := algo.Hash()
	buf := make([]byte, s.g.chunkSize)
	size := int64(0)
	for seq := 0; ; seq++ {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			size += int64(n)
			if s.g.maxBlobSize >= 0 && size > s.g.maxBlobSize {
				return m, fmt.Errorf("%w: over %d bytes", ErrBlobTooLarge, s.g.maxBlobSize)
			}
			h.Write(buf[:n])
			written, err := rowsAffected(s.g.db.ExecContext(ctx, s.g.q.chunkInsert, id, seq, buf[:n], id))
			if err != nil {
				return m, fmt.Errorf("stage chunk %d: %w", seq, err)
			}
			if written == 0 {
				return m, errSqlStagedGone
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return m, fmt.Errorf("read: %w", err)
		}
	}

	d := Digest(digest.NewDigest(algo, h))
	m.Size = size
	if m.Digest == "" {
		m.Digest = d
	} else if m.Digest != d {
		return m, ErrDigestMismatch
	}

	labels, err := sqlLabels(m.Labels)
	if err != nil {
		return m, fmt.Errorf("labels: %w", err)
	}
	for attempt := 1; ; attempt++ {
		var used string
		used, err = s.publish(ctx, id, m, labels)
		if err == nil {
			staged = used != id
			return m.Clone(), nil
		}
		if errors.Is(err, ErrAlreadyExists) || errors.Is(err, errSqlStagedGone) || ctx.Err() != nil || attempt == sqlPublishAttempts {
			return m, err
		}
	}
}

// errSqlStagedGone is a staged blob a reclaim took: the Add took longer than
// the grace.
var errSqlStagedGone = errors.New("staged blob was reclaimed before it was published; the reclaim's grace is shorter than this Add took")

// publish writes the reference to m.Digest in one transaction, onto the blob
// already there if there is one and onto the staged one if not, and answers
// the blob it used.
//
// Touching the blob there is in the same transaction that writes its reference
// is what keeps a reclaim from taking it: the reclaim's delete asks that the
// touch be the one it listed, and that no reference name the blob.
func (s *SqlStore) publish(ctx context.Context, staged string, m Meta, labels any) (string, error) {
	q := &s.g.q
	now := sqlNow()
	tx, err := s.g.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	blob := staged
	n, err := rowsAffected(tx.ExecContext(ctx, q.blobTouchDigest, now, string(m.Digest)))
	if err != nil {
		return "", err
	}
	if n > 0 {
		if err := tx.QueryRowContext(ctx, q.blobByDigest, string(m.Digest)).Scan(&blob); err != nil {
			return "", err
		}
	} else {
		n, err := rowsAffected(tx.ExecContext(ctx, q.blobPublish, string(m.Digest), m.Size, now, staged))
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "", errSqlStagedGone
		}
	}

	n, err = rowsAffected(tx.ExecContext(ctx, q.refInsert, s.ns, string(m.Digest), blob, m.Size, labels, now))
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrAlreadyExists
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return blob, nil
}

// dropStaged removes what an Add staged and did not publish. Its chunks go
// with its row, or, if a reclaim took the row first, on their own; a row that
// was published after all keeps them.
func (s *SqlStores) dropStaged(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := rowsAffected(tx.ExecContext(ctx, s.q.blobDropStaged, id))
	if err != nil {
		return err
	}
	if n == 0 {
		var one int
		err := tx.QueryRowContext(ctx, s.q.blobExists, id).Scan(&one)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.q.chunkDelete, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SqlStore) labelsLoader(d Digest) func(context.Context) (Labels, error) {
	return func(ctx context.Context) (Labels, error) {
		var b []byte
		err := s.g.db.QueryRowContext(ctx, s.g.q.refLabels, s.ns, string(d)).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotExist
		}
		if err != nil {
			return nil, err
		}
		return sqlReadLabels(b)
	}
}

// Stat implements [Store]: size and time come from the reference, and labels
// are read when they are asked for.
func (s *SqlStore) Stat(ctx context.Context, d Digest) (Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, ErrNotExist
	}
	var size, added int64
	err = s.g.db.QueryRowContext(ctx, s.g.q.refStat, s.ns, string(d)).Scan(&size, &added)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return NewInfo(d, size, time.Unix(0, added), s.labelsLoader(d)), nil
}

// Open implements [Store]. The reader reads one chunk at a time, with ctx,
// and holds no connection between calls.
func (s *SqlStore) Open(ctx context.Context, d Digest) (io.ReadSeekCloser, Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, nil, ErrNotExist
	}
	var (
		size, added, chunkSize int64
		blob                   string
	)
	err = s.g.db.QueryRowContext(ctx, s.g.q.refOpen, s.ns, string(d)).Scan(&size, &added, &blob, &chunkSize)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotExist
	}
	if err != nil {
		return nil, nil, err
	}
	if chunkSize <= 0 {
		return nil, nil, fmt.Errorf("blob %s has a chunk size of %d", blob, chunkSize)
	}
	r := &sqlReader{ctx: ctx, g: s.g, blob: blob, size: size, chunkSize: chunkSize, seq: -1}
	return r, NewInfo(d, size, time.Unix(0, added), s.labelsLoader(d)), nil
}

// sqlReader reads a blob a chunk at a time, keeping only the chunk under its
// offset.
type sqlReader struct {
	ctx       context.Context
	g         *SqlStores
	blob      string
	size      int64
	chunkSize int64

	off    int64
	seq    int64 // of data; -1 for none
	data   []byte
	closed bool
}

func (r *sqlReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, fs.ErrClosed
	}
	if r.off >= r.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	seq := r.off / r.chunkSize
	if seq != r.seq {
		data, err := r.load(seq)
		if err != nil {
			return 0, err
		}
		r.seq, r.data = seq, data
	}
	n := copy(p, r.data[r.off-seq*r.chunkSize:])
	r.off += int64(n)
	return n, nil
}

// load reads chunk seq. One that is gone, because the reference was erased and
// a reclaim took the bytes, is an error rather than a short read.
func (r *sqlReader) load(seq int64) ([]byte, error) {
	var data []byte
	err := r.g.db.QueryRowContext(r.ctx, r.g.q.chunkRead, r.blob, seq).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("chunk %d of blob %s: %w", seq, r.blob, ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("chunk %d of blob %s: %w", seq, r.blob, err)
	}
	if want := min(r.chunkSize, r.size-seq*r.chunkSize); int64(len(data)) != want {
		return nil, fmt.Errorf("chunk %d of blob %s holds %d bytes; want %d", seq, r.blob, len(data), want)
	}
	return data, nil
}

func (r *sqlReader) Seek(offset int64, whence int) (int64, error) {
	if r.closed {
		return 0, fs.ErrClosed
	}
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.off + offset
	case io.SeekEnd:
		abs = r.size + offset
	default:
		return 0, fmt.Errorf("seek: invalid whence %d", whence)
	}
	if abs < 0 {
		return 0, errors.New("seek: negative position")
	}
	r.off = abs
	return abs, nil
}

func (r *sqlReader) Close() error {
	r.closed = true
	r.data = nil
	return nil
}

// Label implements [Store]: it replaces the labels and moves the time the
// reference was added or changed.
func (s *SqlStore) Label(ctx context.Context, d Digest, labels Labels) error {
	d, err := d.Sanitize()
	if err != nil {
		return ErrNotExist
	}
	value, err := sqlLabels(labels)
	if err != nil {
		return fmt.Errorf("labels: %w", err)
	}
	n, err := rowsAffected(s.g.db.ExecContext(ctx, s.g.q.refLabel, value, sqlNow(), s.ns, string(d)))
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotExist
	}
	return nil
}

// Erase implements [Store]: it removes the reference and touches the blob, in
// one transaction. The bytes stay until [SqlStores.Reclaim] finds nothing
// references them: deleting them here would race an Add that is about to
// reference them.
func (s *SqlStore) Erase(ctx context.Context, d Digest) error {
	d, err := d.Sanitize()
	if err != nil {
		return nil
	}
	tx, err := s.g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := rowsAffected(tx.ExecContext(ctx, s.g.q.blobTouchRef, sqlNow(), s.ns, string(d)))
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.g.q.refDelete, s.ns, string(d)); err != nil {
		return err
	}
	return tx.Commit()
}

// Link implements [Linker] for a source of the same database and table prefix.
// It touches the source's blob, then writes the reference with a copy of the
// source's labels, in one transaction.
func (s *SqlStore) Link(ctx context.Context, d Digest, from Store) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := d.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	m := Meta{Digest: d}
	source, ok := unwrapLinkSource(from).(*SqlStore)
	if !ok || source == nil || source.g.db != s.g.db || source.g.prefix != s.g.prefix {
		return m, ErrIncompatibleStore
	}

	q := &s.g.q
	now := sqlNow()
	tx, err := s.g.db.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	n, err := rowsAffected(tx.ExecContext(ctx, q.blobTouchRef, now, source.ns, string(d)))
	if err != nil {
		return m, err
	}
	if n == 0 {
		return m, ErrNotExist
	}
	var (
		blob   string
		labels []byte
	)
	err = tx.QueryRowContext(ctx, q.refSource, source.ns, string(d)).Scan(&blob, &m.Size, &labels)
	if errors.Is(err, sql.ErrNoRows) {
		return Meta{Digest: d}, ErrNotExist
	}
	if err != nil {
		return Meta{Digest: d}, err
	}
	var value any
	if len(labels) > 0 {
		value = labels
	}
	n, err = rowsAffected(tx.ExecContext(ctx, q.refInsert, s.ns, string(d), blob, m.Size, value, now))
	if err != nil {
		return Meta{Digest: d}, err
	}
	if n == 0 {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if m.Labels, err = sqlReadLabels(labels); err != nil {
		return Meta{Digest: d}, fmt.Errorf("labels: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Meta{Digest: d}, err
	}
	return m, nil
}

// LinkPool implements [PoolLinker]: in one transaction it touches the blob of
// m.Digest, as publish does, so that a reclaim does not take it, and writes the
// reference to it. A blob is in the pool until a reclaim takes it, after its
// last reference is erased.
//
// This gives a store a reference to any blob in the pool whose digest it knows,
// which [SqlStore.Add] does not: see [PoolLinker].
func (s *SqlStore) LinkPool(ctx context.Context, m Meta) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := m.Digest.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	labels, err := sqlLabels(m.Labels)
	if err != nil {
		return Meta{Digest: d}, fmt.Errorf("labels: %w", err)
	}

	q := &s.g.q
	now := sqlNow()
	tx, err := s.g.db.BeginTx(ctx, nil)
	if err != nil {
		return Meta{Digest: d}, err
	}
	defer tx.Rollback()
	// The write first, as every transaction here begins (see sql.md). A store
	// that references the blob is one whose blob is there to touch.
	n, err := rowsAffected(tx.ExecContext(ctx, q.blobTouchDigest, now, string(d)))
	if err != nil {
		return Meta{Digest: d}, err
	}
	if n == 0 {
		return Meta{Digest: d}, ErrNotExist
	}
	var one int
	err = tx.QueryRowContext(ctx, q.refExists, s.ns, string(d)).Scan(&one)
	if err == nil {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Meta{Digest: d}, err
	}
	var (
		blob string
		size int64
	)
	if err := tx.QueryRowContext(ctx, q.blobSizeByDigest, string(d)).Scan(&blob, &size); err != nil {
		return Meta{Digest: d}, err
	}
	if m.Size > 0 && m.Size != size {
		return Meta{Digest: d}, ErrDigestMismatch
	}
	n, err = rowsAffected(tx.ExecContext(ctx, q.refInsert, s.ns, string(d), blob, size, labels, now))
	if err != nil {
		return Meta{Digest: d}, err
	}
	if n == 0 {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if err := tx.Commit(); err != nil {
		return Meta{Digest: d}, err
	}
	return Meta{Digest: d, Labels: cloneLabels(m.Labels), Size: size}, nil
}

type sqlRef struct {
	digest      string
	size, added int64
}

// Walk implements [Walker]. It reads the namespace's references a page at a
// time, and yields a page only once its rows are closed.
func (s *SqlStore) Walk(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return
			}
			page, err := s.refPage(ctx, after)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				yield(nil, err)
				return
			}
			for _, ref := range page {
				d := Digest(ref.digest)
				if clean, err := d.Sanitize(); err != nil || clean != d {
					continue
				}
				if !yield(NewInfo(d, ref.size, time.Unix(0, ref.added), s.labelsLoader(d)), nil) {
					return
				}
				if err := ctx.Err(); err != nil {
					yield(nil, err)
					return
				}
			}
			if len(page) < sqlPage {
				return
			}
			after = page[len(page)-1].digest
		}
	}
}

func (s *SqlStore) refPage(ctx context.Context, after string) ([]sqlRef, error) {
	rows, err := s.g.db.QueryContext(ctx, s.g.q.refPage, s.ns, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]sqlRef, 0, sqlPage)
	for rows.Next() {
		var ref sqlRef
		if err := rows.Scan(&ref.digest, &ref.size, &ref.added); err != nil {
			return nil, err
		}
		page = append(page, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}

// Namespaces implements [Namespacer]: the namespaces that hold a reference,
// read a page at a time like [SqlStore.Walk].
func (s *SqlStores) Namespaces(ctx context.Context) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				yield("", err)
				return
			}
			page, err := s.page(ctx, s.q.namespacePage, after)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				yield("", err)
				return
			}
			for _, segment := range page {
				id, ok := refNamespace(segment)
				if !ok {
					continue
				}
				if !yield(id, nil) {
					return
				}
				if err := ctx.Err(); err != nil {
					yield("", err)
					return
				}
			}
			if len(page) < sqlPage {
				return
			}
			after = page[len(page)-1]
		}
	}
}

// page reads one column of up to sqlPage rows.
func (s *SqlStores) page(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]string, 0, sqlPage)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		page = append(page, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}

// Reclaim implements [Reclaimer]: it removes every blob no reference names
// whose last touch is older than grace -- what an Erase left, and what an Add
// staged and never published -- each in a transaction of its own that deletes
// the blob's row only if that still holds, and its chunks only then. Every
// removed blob is counted, staged or published.
//
// An Add or a Link that uses a blob touches it in the transaction that writes
// its reference, and the delete asks that the touch be the one the reclaim
// listed. So it cannot take a blob from under one: a touch committed before
// the delete makes it miss the row, and one still uncommitted makes it wait
// and then miss the row; one after it finds no blob and stages its own. The
// touch is compared for equality, not only against the grace, because a touch
// is a time the process took before it waited for the row, and PostgreSQL
// re-checks a waiting delete against the row alone, not against references
// written since the delete began.
func (s *SqlStores) Reclaim(ctx context.Context, grace time.Duration) (int, error) {
	if grace <= 0 {
		return 0, errNoGrace
	}
	before := time.Now().Add(-grace).UnixNano()

	n := 0
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		page, err := s.candidates(ctx, before, after)
		if err != nil {
			return n, err
		}
		for _, c := range page {
			removed, err := s.reclaim(ctx, c, before)
			if err != nil {
				return n, err
			}
			if removed {
				n++
			}
		}
		if len(page) < sqlPage {
			return n, nil
		}
		after = page[len(page)-1].id
	}
}

type sqlCandidate struct {
	id      string
	touched int64
}

func (s *SqlStores) candidates(ctx context.Context, before int64, after string) ([]sqlCandidate, error) {
	rows, err := s.db.QueryContext(ctx, s.q.blobCandidates, before, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]sqlCandidate, 0, sqlPage)
	for rows.Next() {
		var c sqlCandidate
		if err := rows.Scan(&c.id, &c.touched); err != nil {
			return nil, err
		}
		page = append(page, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}

func (s *SqlStores) reclaim(ctx context.Context, c sqlCandidate, before int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	n, err := rowsAffected(tx.ExecContext(ctx, s.q.blobReclaim, c.id, before, c.touched, c.id))
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, s.q.chunkDelete, c.id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
