package sqltest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lesomnus/flob"
)

// tables answers how many tables of the pool's prefix the database holds.
func (p pool) tables(t *testing.T) int {
	t.Helper()
	q := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND substr(name, 1, ?) = ?"
	if p.b.dialect == flob.SqlPostgres {
		q = "SELECT COUNT(*) FROM pg_tables WHERE substr(tablename, 1, $1) = $2"
	}
	var n int
	if err := p.db.QueryRowContext(t.Context(), q, len(p.prefix), p.prefix).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func requireNotInitialized(t *testing.T, err error, mentions ...string) {
	t.Helper()
	if !errors.Is(err, flob.ErrSqlNotInitialized) {
		t.Fatalf("Check = %v; want ErrSqlNotInitialized", err)
	}
	t.Log(err)
	for _, m := range mentions {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("Check = %q; does not mention %q", err, m)
		}
	}
}

// TestCheck holds Check to telling a database Init ran on from one it did
// not, without writing, on every database the contract runs on.
func TestCheck(t *testing.T) {
	for _, b := range contractBackends() {
		t.Run(b.name, func(t *testing.T) {
			p := b.uninitialised(t, flob.SqlConfig{})
			names := []string{p.prefix + "blob", p.prefix + "chunk", p.prefix + "ref", p.prefix + "meta"}

			err := p.Check(t.Context())
			requireNotInitialized(t, err, append(names, "Init")...)
			if n := p.tables(t); n != 0 {
				t.Fatalf("a failed Check left %d tables", n)
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := p.Check(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, flob.ErrSqlNotInitialized) {
				t.Fatalf("Check with a canceled context = %v", err)
			}

			if err := p.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := p.Check(t.Context()); err != nil {
				t.Fatalf("Check after Init = %v", err)
			}
			// Check holds nothing: on one connection, an Add right after works.
			if _, err := p.Use("a").Add(t.Context(), flob.Meta{}, strings.NewReader("after check")); err != nil {
				t.Fatalf("Add after Check = %v", err)
			}

			p.exec(t, "UPDATE {p}meta SET v = '7' WHERE k = 'schema'")
			requireNotInitialized(t, p.Check(t.Context()), `"7"`, `"1"`)
			p.exec(t, "UPDATE {p}meta SET v = '1' WHERE k = 'schema'")

			p.exec(t, "DELETE FROM {p}meta")
			requireNotInitialized(t, p.Check(t.Context()), p.prefix+"meta", "Init")

			p.exec(t, "DROP TABLE {p}chunk")
			err = p.Check(t.Context())
			requireNotInitialized(t, err, p.prefix+"chunk")
			for _, other := range []string{"blob", "ref", "meta"} {
				if strings.Contains(err.Error(), p.prefix+other) {
					t.Errorf("Check = %q; names %s, which is there", err, p.prefix+other)
				}
			}
		})
	}
}
