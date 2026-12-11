package flobtest

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/lesomnus/flob"
	"github.com/opencontainers/go-digest"
)

// PoolLink holds a pool to [flob.PoolLinker]: a store gains a reference to a
// blob the pool holds through another store, with its own labels and the pool's
// size; a blob the pool does not hold is [flob.ErrNotExist], a reference the
// store has is [flob.ErrAlreadyExists], and a size that is not the blob's is
// [flob.ErrDigestMismatch]. None of the refusals leaves a reference behind.
func PoolLink(t *testing.T, newStores NewStores) {
	t.Helper()

	for _, algo := range []digest.Algorithm{digest.SHA256, digest.SHA512} {
		t.Run(string(algo)+" lifecycle", func(t *testing.T) {
			stores := newStores(t)
			const content = "pooled content"
			d := flob.Digest(algo.FromString(content))
			if _, err := stores.Use("holder").Add(t.Context(), flob.Meta{Digest: d, Labels: flob.Labels{"Owner": {"holder"}}}, strings.NewReader(content)); err != nil {
				t.Fatal(err)
			}

			for _, id := range []string{"claimant", "../escape", "a/b", "", "한글"} {
				target := stores.Use(id)
				labels := flob.Labels{"Owner": {id + "!"}}
				linked, err := requirePoolLinker(t, target).LinkPool(t.Context(), flob.Meta{Digest: d, Labels: labels})
				if err != nil {
					t.Fatalf("LinkPool %q: %v", id, err)
				}
				if linked.Digest != d || linked.Size != int64(len(content)) || !reflect.DeepEqual(linked.Labels, labels) {
					t.Fatalf("LinkPool %q = %#v", id, linked)
				}
				labels["Owner"][0] = "mutated argument"
				linked.Labels["Owner"][0] = "mutated result"
				if got := linkMeta(t, target, d); got.Size != int64(len(content)) || got.Labels["Owner"][0] != id+"!" {
					t.Fatalf("%q after LinkPool: %#v", id, got)
				}
				r, _, err := target.Open(t.Context(), d)
				if err != nil {
					t.Fatalf("Open %q: %v", id, err)
				}
				got, err := io.ReadAll(r)
				r.Close()
				if err != nil || string(got) != content {
					t.Fatalf("%q bytes = %q, %v", id, got, err)
				}
			}
			if got := linkMeta(t, stores.Use("holder"), d).Labels["Owner"][0]; got != "holder" {
				t.Fatalf("holder labels changed: %q", got)
			}

			// The holder goes; the claimants keep the bytes.
			if err := stores.Use("holder").Erase(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			r, _, err := stores.Use("claimant").Open(t.Context(), d)
			if err != nil {
				t.Fatalf("Open after the holder erased: %v", err)
			}
			got, err := io.ReadAll(r)
			r.Close()
			if err != nil || string(got) != content {
				t.Fatalf("bytes after the holder erased = %q, %v", got, err)
			}
		})
	}

	t.Run("refusals", func(t *testing.T) {
		stores := newStores(t)
		const content = "content"
		added, err := stores.Use("holder").Add(t.Context(), flob.Meta{}, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		d := added.Digest

		target := stores.Use("target")
		if _, err := requirePoolLinker(t, target).LinkPool(t.Context(), flob.Meta{Digest: d, Labels: flob.Labels{"Owner": {"first"}}}); err != nil {
			t.Fatal(err)
		}
		again, err := requirePoolLinker(t, target).LinkPool(t.Context(), flob.Meta{Digest: d, Labels: flob.Labels{"Owner": {"second"}}})
		if !errors.Is(err, flob.ErrAlreadyExists) {
			t.Fatalf("second LinkPool = %v; want ErrAlreadyExists", err)
		}
		if again.Digest != d {
			t.Fatalf("second LinkPool meta = %#v; want the digest", again)
		}
		if got := linkMeta(t, target, d).Labels["Owner"][0]; got != "first" {
			t.Fatalf("a duplicate replaced labels: %q", got)
		}
		if _, err := requirePoolLinker(t, stores.Use("holder")).LinkPool(t.Context(), flob.Meta{Digest: d}); !errors.Is(err, flob.ErrAlreadyExists) {
			t.Fatalf("holder LinkPool = %v; want ErrAlreadyExists", err)
		}

		absent := flob.DigestFromBytes([]byte("never added"))
		fresh := stores.Use("fresh")
		if _, err := requirePoolLinker(t, fresh).LinkPool(t.Context(), flob.Meta{Digest: absent}); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("LinkPool of a blob the pool lacks = %v; want ErrNotExist", err)
		}
		requireMissingLink(t, fresh, absent)

		for _, size := range []int64{int64(len(content)) - 1, int64(len(content)) + 1} {
			if _, err := requirePoolLinker(t, fresh).LinkPool(t.Context(), flob.Meta{Digest: d, Size: size}); !errors.Is(err, flob.ErrDigestMismatch) {
				t.Fatalf("LinkPool with size %d = %v; want ErrDigestMismatch", size, err)
			}
			requireMissingLink(t, fresh, d)
		}
		if m, err := requirePoolLinker(t, fresh).LinkPool(t.Context(), flob.Meta{Digest: d, Size: int64(len(content))}); err != nil || m.Size != int64(len(content)) {
			t.Fatalf("LinkPool with the right size = %#v, %v", m, err)
		}

		other := stores.Use("other")
		for _, bad := range []flob.Digest{"", "garbage", "sha256:../invalid"} {
			if _, err := requirePoolLinker(t, other).LinkPool(t.Context(), flob.Meta{Digest: bad}); err == nil {
				t.Fatalf("invalid digest %q succeeded", bad)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := requirePoolLinker(t, other).LinkPool(ctx, flob.Meta{Digest: d}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled LinkPool = %v", err)
		}
		requireMissingLink(t, other, d)

		// Another pool holds it; this one does not.
		foreign := newStores(t)
		if _, err := foreign.Use("holder").Add(t.Context(), flob.Meta{}, strings.NewReader("only abroad")); err != nil {
			t.Fatal(err)
		}
		if _, err := requirePoolLinker(t, other).LinkPool(t.Context(), flob.Meta{Digest: flob.DigestFromBytes([]byte("only abroad"))}); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("LinkPool of another pool's blob = %v; want ErrNotExist", err)
		}
	})

	t.Run("decorators expose the primary", func(t *testing.T) {
		stores := newStores(t)
		added, err := stores.Use("holder").Add(t.Context(), flob.Meta{}, strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		target := stores.Use("target")
		wrapped := flob.AllowDuplicates(flob.FallbackStore{Primary: target, Secondary: stores.Use("secondary")})
		if _, err := requirePoolLinker(t, wrapped).LinkPool(t.Context(), flob.Meta{Digest: added.Digest}); err != nil {
			t.Fatal(err)
		}
		linkMeta(t, target, added.Digest)
		requireMissingLink(t, stores.Use("secondary"), added.Digest)
		if _, ok := flob.AsPoolLinker(hidden{target}); ok {
			t.Fatal("found a PoolLinker hidden by a decorator without Unwrap")
		}
	})
}

// hidden is a decorator that hides the store's capabilities.
type hidden struct{ flob.Store }

func requirePoolLinker(t *testing.T, store flob.Store) flob.PoolLinker {
	t.Helper()
	l, ok := flob.AsPoolLinker(store)
	if !ok {
		t.Fatalf("%T does not expose PoolLinker", store)
	}
	return l
}
