package sqltest

import (
	"testing"

	"github.com/lesomnus/flob"
	"github.com/lesomnus/flob/flobtest"
)

// TestContract runs the backend contract on SQLite with the default pool, on
// SQLite with one connection -- no call may hold one while it waits on its
// caller -- and on PostgreSQL.
func TestContract(t *testing.T) {
	for _, b := range contractBackends() {
		t.Run(b.name, func(t *testing.T) {
			newStores := func(t *testing.T) flob.Stores {
				return b.stores(t, flob.SqlConfig{}).SqlStores
			}
			// Chunks smaller than the contract's blobs, so that each is read in
			// several.
			smallChunks := func(t *testing.T) flob.Stores {
				return b.stores(t, flob.SqlConfig{ChunkSize: 5}).SqlStores
			}
			for name, run := range map[string]func(*testing.T, flobtest.NewStores){
				"store":                    flobtest.Store,
				"link":                     flobtest.Link,
				"pool link":                flobtest.PoolLink,
				"walk":                     flobtest.Walk,
				"namespaces":               flobtest.Namespaces,
				"enumeration cancellation": flobtest.EnumerationCancellation,
				"added":                    flobtest.Added,
				"stat":                     flobtest.Stat,
				"namespace isolation":      flobtest.NamespaceIsolation,
				"reclaim refuses no grace": flobtest.ReclaimRefusesNoGrace,
			} {
				t.Run(name, func(t *testing.T) { run(t, newStores) })
			}
			t.Run("store in small chunks", func(t *testing.T) { flobtest.Store(t, smallChunks) })
		})
	}
}
