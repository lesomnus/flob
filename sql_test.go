package flob

import (
	"database/sql"
	"strings"
	"testing"
)

// The SQL stores are tested on real databases in the sqltest module; what is
// here needs none.

func TestSqlConfig(t *testing.T) {
	db := &sql.DB{}
	for name, cfg := range map[string]SqlConfig{
		"no database":         {Dialect: SqlSqlite},
		"no dialect":          {DB: db},
		"unknown dialect":     {DB: db, Dialect: SqlSqlite + 1},
		"upper case prefix":   {DB: db, Dialect: SqlSqlite, TablePrefix: "Flob_"},
		"prefix with a digit": {DB: db, Dialect: SqlSqlite, TablePrefix: "1flob_"},
		"prefix with a dot":   {DB: db, Dialect: SqlSqlite, TablePrefix: "a.b_"},
		"prefix with a quote": {DB: db, Dialect: SqlSqlite, TablePrefix: `a"b`},
		"long prefix":         {DB: db, Dialect: SqlSqlite, TablePrefix: strings.Repeat("a", 49)},
		"negative chunk size": {DB: db, Dialect: SqlSqlite, ChunkSize: -1},
		"huge chunk size":     {DB: db, Dialect: SqlSqlite, ChunkSize: 1<<30 + 1},
	} {
		if _, err := NewSqlStores(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	s, err := NewSqlStores(SqlConfig{DB: db, Dialect: SqlPostgres})
	if err != nil {
		t.Fatal(err)
	}
	if s.prefix != "flob_" || s.chunkSize != 256<<10 || s.maxBlobSize != 64<<20 {
		t.Fatalf("defaults = %q, %d, %d", s.prefix, s.chunkSize, s.maxBlobSize)
	}
	s, err = NewSqlStores(SqlConfig{DB: db, Dialect: SqlSqlite, TablePrefix: "_a1", MaxBlobSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	if s.prefix != "_a1" || s.maxBlobSize >= 0 {
		t.Fatalf("prefix %q, limit %d", s.prefix, s.maxBlobSize)
	}
}

func TestSqlBind(t *testing.T) {
	db := &sql.DB{}
	pg, _ := NewSqlStores(SqlConfig{DB: db, Dialect: SqlPostgres, TablePrefix: "x_"})
	lite, _ := NewSqlStores(SqlConfig{DB: db, Dialect: SqlSqlite, TablePrefix: "x_"})
	const q = `SELECT a FROM {p}ref WHERE ns = ? AND digest > ? AND b IN (SELECT c FROM {p}blob WHERE d = ?)`
	if got, want := pg.bind(q), `SELECT a FROM x_ref WHERE ns = $1 AND digest > $2 AND b IN (SELECT c FROM x_blob WHERE d = $3)`; got != want {
		t.Errorf("postgres = %s", got)
	}
	if got, want := lite.bind(q), `SELECT a FROM x_ref WHERE ns = ? AND digest > ? AND b IN (SELECT c FROM x_blob WHERE d = ?)`; got != want {
		t.Errorf("sqlite = %s", got)
	}
}
