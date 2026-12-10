package flobtest

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/flob"
)

// Stat holds a pool to [flob.Store.Stat]: a missing or malformed digest is
// [flob.ErrNotExist], and an added blob, empty or not, is seen with its size by
// its own store only, until it is erased.
func Stat(t *testing.T, newStores NewStores) {
	t.Helper()

	ctx := t.Context()
	stores := newStores(t)
	s := stores.Use("a")
	st := s
	for _, d := range []flob.Digest{digestNil, "", "../invalid", "sha256:bad"} {
		if _, err := st.Stat(ctx, d); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("Stat(%q): %v", d, err)
		}
	}
	for _, content := range []string{"hello", ""} {
		m, err := s.Add(ctx, flob.Meta{Labels: flob.Labels{"Test": {"label"}}}, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		info, err := st.Stat(ctx, m.Digest)
		if err != nil || info.Digest() != m.Digest || mustSize(t, info) != int64(len(content)) {
			t.Fatalf("Stat = %v, %v", info, err)
		}
		other := stores.Use("b")
		if _, err := other.Stat(ctx, m.Digest); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("cross-store Stat: %v", err)
		}
		if err := s.Erase(ctx, m.Digest); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Stat(ctx, m.Digest); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("erased Stat: %v", err)
		}
	}
}

// owner is a label value that names a namespace, whatever bytes its ID holds.
func owner(id string) string {
	return "id-" + hex.EncodeToString([]byte(id))
}

// NamespaceIsolation holds a pool to namespace IDs that are not plain names --
// empty, dots, slashes, a NUL byte, '~', device names, non-ASCII -- each one a
// store of its own that sees only its own blob and labels.
func NamespaceIsolation(t *testing.T, newStores NewStores) {
	t.Helper()

	stores := newStores(t)
	d := flob.DigestFromBytes([]byte("content"))
	for _, id := range namespaceIDs {
		s := stores.Use(id)
		if _, err := s.Stat(t.Context(), d); err != flob.ErrNotExist {
			t.Fatalf("namespace %q not isolated: %v", id, err)
		}
		_, err := s.Add(t.Context(), flob.Meta{Labels: flob.Labels{"Owner": {owner(id)}}}, strings.NewReader("content"))
		if err != nil {
			t.Fatalf("Add %q: %v", id, err)
		}
	}
	for _, id := range namespaceIDs {
		s := stores.Use(id)
		r, info, err := s.Open(t.Context(), d)
		if err != nil {
			t.Fatalf("Open %q: %v", id, err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(data) != "content" {
			t.Fatalf("content %q: %q, %v", id, data, err)
		}
		labels, err := info.Labels(t.Context())
		if err != nil || labels.Get("Owner") != owner(id) {
			t.Fatalf("labels %q: %v, %v", id, labels, err)
		}
		if err := s.Label(t.Context(), d, flob.Labels{"Owner": {"updated"}}); err != nil {
			t.Fatalf("Label %q: %v", id, err)
		}
		info, err = s.Stat(t.Context(), d)
		if err != nil {
			t.Fatalf("Stat %q: %v", id, err)
		}
		labels, err = info.Labels(t.Context())
		if err != nil || labels.Get("Owner") != "updated" {
			t.Fatalf("updated labels %q: %v, %v", id, labels, err)
		}
		if err := s.Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
	}
}

// ReclaimRefusesNoGrace holds a pool's [flob.Reclaimer] to refusing a grace of
// nothing or less, which would take a blob an Add is still committing.
func ReclaimRefusesNoGrace(t *testing.T, newStores NewStores) {
	t.Helper()

	reclaimer, ok := flob.AsReclaimer(newStores(t))
	if !ok {
		t.Fatal("missing Reclaimer")
	}
	for _, grace := range []time.Duration{0, -time.Second} {
		if n, err := reclaimer.Reclaim(context.Background(), grace); err == nil || n != 0 {
			t.Errorf("a grace of %v: %d, %v", grace, n, err)
		}
	}
}
