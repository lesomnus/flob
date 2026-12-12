//go:build js && wasm

package flob_test

import (
	"testing"

	"github.com/lesomnus/flob"
	"github.com/lesomnus/flob/flobtest"
)

// The contract of package flobtest, run against the OPFS store in a worker of
// a browser: see opfstest/run.mjs.
func TestOpfsContract(t *testing.T) {
	factory := func(t *testing.T) flob.Stores { return flob.NewOpfsTestStores(t) }
	t.Run("store", func(t *testing.T) { flobtest.Store(t, factory) })
	t.Run("stat", func(t *testing.T) { flobtest.Stat(t, factory) })
	t.Run("link", func(t *testing.T) { flobtest.Link(t, factory) })
	t.Run("pool link", func(t *testing.T) { flobtest.PoolLink(t, factory) })
	t.Run("walk", func(t *testing.T) { flobtest.Walk(t, factory) })
	t.Run("namespaces", func(t *testing.T) { flobtest.Namespaces(t, factory) })
	t.Run("enumeration cancellation", func(t *testing.T) { flobtest.EnumerationCancellation(t, factory) })
	t.Run("added", func(t *testing.T) { flobtest.Added(t, factory) })
	t.Run("namespace isolation", func(t *testing.T) { flobtest.NamespaceIsolation(t, factory) })
	t.Run("reclaim refuses no grace", func(t *testing.T) { flobtest.ReclaimRefusesNoGrace(t, factory) })
}
