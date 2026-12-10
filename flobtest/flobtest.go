// Package flobtest is the contract every flob backend is held to, as tests a
// backend's own package runs against a factory of fresh pools.
//
// Each function takes a [NewStores] and runs its cases, as subtests where it
// has several. The factory is called once or more per case and must answer an
// empty pool each time, which shares nothing with the pools it made before:
// some cases make two and expect a [flob.Linker] to refuse one as the other's
// source.
//
// Only flob's exported API is used, so a backend outside this module is held
// to the same contract as the ones inside it.
package flobtest

import (
	"context"
	"errors"
	"testing"

	"github.com/lesomnus/flob"
)

// NewStores answers a fresh, empty pool for one test.
type NewStores func(t *testing.T) flob.Stores

// digestNil is a well-formed digest of no content a test adds.
var digestNil = flob.Digest("sha256:0000000000000000000000000000000000000000000000000000000000000000")

// namespaceIDs are namespace IDs a backend must keep apart, plain and encoded.
var namespaceIDs = []string{"simple", "a.b-c_1", "", ".", "..", "~", "~YQ", "a/b", "a", "../escaped", "a/../../b", "/abs", `a\b`, "%2F", "/", "#?\\\x00", "nul", "CON.txt", "trailing.", "한글"}

// statMeta materializes labels for tests that exercise complete metadata.
func statMeta(ctx context.Context, s flob.Store, d flob.Digest) (flob.Meta, error) {
	info, err := s.Stat(ctx, d)
	if err != nil {
		return flob.Meta{}, err
	}
	size, err := info.Size(ctx)
	if err != nil {
		return flob.Meta{}, err
	}
	labels, err := info.Labels(ctx)
	if err != nil {
		return flob.Meta{}, err
	}
	return flob.Meta{Digest: info.Digest(), Size: size, Labels: labels}, nil
}

func mustSize(t *testing.T, info flob.Info) int64 {
	t.Helper()
	size, err := info.Size(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func requireLinker(t *testing.T, store flob.Store) flob.Linker {
	t.Helper()
	linker, ok := flob.AsLinker(store)
	if !ok {
		t.Fatalf("%T does not expose Linker", store)
	}
	return linker
}

func linkMeta(t *testing.T, store flob.Store, d flob.Digest) flob.Meta {
	t.Helper()
	m, err := statMeta(t.Context(), store, d)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func requireMissingLink(t *testing.T, store flob.Store, d flob.Digest) {
	t.Helper()
	if _, err := store.Stat(t.Context(), d); !errors.Is(err, flob.ErrNotExist) {
		t.Fatalf("destination Stat = %v; want ErrNotExist", err)
	}
}
