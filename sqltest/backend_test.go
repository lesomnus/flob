// Package sqltest holds flob's SQL stores to the backend contract, and to
// what is their own, on SQLite and PostgreSQL. It is a module of its own so
// that flob itself imports no driver.
package sqltest

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lesomnus/flob"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/ncruces/go-sqlite3/driver"
)

// postgresEnv names the PostgreSQL to test against, as a DSN pgx reads. The
// tests that need it skip when it is not set.
const postgresEnv = "FLOB_TEST_POSTGRES"

// backend is a database the stores are tested on.
type backend struct {
	name    string
	dialect flob.SqlDialect
	// open answers a database for one test.
	open func(t *testing.T) *sql.DB
	// shared is whether tests share one database, told apart by table prefix.
	shared bool
}

func sqliteBackend(name string, conns int) backend {
	return backend{
		name:    name,
		dialect: flob.SqlSqlite,
		open: func(t *testing.T) *sql.DB {
			t.Helper()
			path := filepath.Join(t.TempDir(), "flob.db")
			db, err := sql.Open("sqlite3", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(wal)")
			if err != nil {
				t.Fatal(err)
			}
			if conns > 0 {
				db.SetMaxOpenConns(conns)
			}
			t.Cleanup(func() { db.Close() })
			return db
		},
	}
}

var postgres struct {
	once sync.Once
	db   *sql.DB
	err  error
}

func postgresBackend() backend {
	return backend{
		name:    "postgres",
		dialect: flob.SqlPostgres,
		shared:  true,
		open: func(t *testing.T) *sql.DB {
			t.Helper()
			dsn := os.Getenv(postgresEnv)
			if dsn == "" {
				t.Skip(postgresEnv + " is not set")
			}
			postgres.once.Do(func() {
				postgres.db, postgres.err = sql.Open("pgx", dsn)
				if postgres.err == nil {
					postgres.err = postgres.db.Ping()
				}
			})
			if postgres.err != nil {
				t.Fatal(postgres.err)
			}
			return postgres.db
		},
	}
}

// openOther answers a database other than the ones open answers: another file
// for SQLite, another handle for PostgreSQL.
func (b backend) openOther(t *testing.T) *sql.DB {
	t.Helper()
	if !b.shared {
		return b.open(t)
	}
	b.open(t)
	db, err := sql.Open("pgx", os.Getenv(postgresEnv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// contractBackends are the databases the whole contract runs on.
func contractBackends() []backend {
	return []backend{
		sqliteBackend("sqlite", 0),
		sqliteBackend("sqlite single connection", 1),
		postgresBackend(),
	}
}

// ownBackends are the databases the SQL stores' own tests run on.
func ownBackends() []backend {
	return []backend{
		sqliteBackend("sqlite", 0),
		postgresBackend(),
	}
}

func randomPrefix(t *testing.T) string {
	t.Helper()
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "t" + hex.EncodeToString(b[:]) + "_"
}

// pool is an initialised SqlStores with the database and prefix it is on.
type pool struct {
	*flob.SqlStores
	b      backend
	db     *sql.DB
	prefix string
}

// uninitialised makes a pool and does not run Init. A database cfg does not
// name is open's; on a shared one, a prefix cfg does not name is a fresh one.
// The tables of a shared database are dropped when the test ends.
func (b backend) uninitialised(t *testing.T, cfg flob.SqlConfig) pool {
	t.Helper()
	if cfg.DB == nil {
		cfg.DB = b.open(t)
	}
	if cfg.TablePrefix == "" {
		cfg.TablePrefix = "flob_"
		if b.shared {
			cfg.TablePrefix = randomPrefix(t)
		}
	}
	cfg.Dialect = b.dialect
	if b.shared {
		db, prefix := cfg.DB, cfg.TablePrefix
		t.Cleanup(func() {
			for _, table := range []string{"blob", "chunk", "ref", "meta"} {
				if _, err := db.Exec("DROP TABLE IF EXISTS " + prefix + table); err != nil {
					t.Errorf("drop %s%s: %v", prefix, table, err)
				}
			}
		})
	}
	s, err := flob.NewSqlStores(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return pool{SqlStores: s, b: b, db: cfg.DB, prefix: cfg.TablePrefix}
}

// stores makes and initialises a pool, as uninitialised does.
func (b backend) stores(t *testing.T, cfg flob.SqlConfig) pool {
	t.Helper()
	p := b.uninitialised(t, cfg)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	return p
}

// bind numbers the placeholders of q on PostgreSQL.
func (b backend) bind(q string) string {
	if b.dialect != flob.SqlPostgres {
		return q
	}
	out, n := []byte{}, 0
	for i := 0; i < len(q); i++ {
		if q[i] != '?' {
			out = append(out, q[i])
			continue
		}
		n++
		out = append(out, '$')
		out = append(out, strconv.Itoa(n)...)
	}
	return string(out)
}

// exec runs q on the pool's database, with {p} its table prefix.
func (p pool) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	q = p.b.bind(strings.ReplaceAll(q, "{p}", p.prefix))
	if _, err := p.db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// count answers how many rows of a table of the pool hold, where where holds.
func (p pool) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	q := "SELECT COUNT(*) FROM {p}" + table
	if where != "" {
		q += " WHERE " + where
	}
	q = p.b.bind(strings.ReplaceAll(q, "{p}", p.prefix))
	var n int
	if err := p.db.QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
