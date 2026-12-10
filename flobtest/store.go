package flobtest

import (
	"bytes"
	"io"
	"testing"

	"github.com/lesomnus/flob"
	"github.com/lesomnus/flob/internal/x"
	"github.com/opencontainers/go-digest"
)

// Store holds a pool to the basics of [flob.Store]: Add, Stat, Open, Label
// and Erase, digests of every supported algorithm, and isolation of one
// store's references, labels and erasures from another's.
func Store(t *testing.T, new_stores NewStores) {
	t.Helper()

	new_store := func(t *testing.T) flob.Store {
		t.Helper()
		stores := new_stores(t)
		return stores.Use("test")
	}

	t.Run("add then stat", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		labels := flob.Labels{"Foo": {"bar"}}
		added, err := s.Add(ctx, flob.Meta{Labels: labels}, x.Reader())
		x.NoError(err)
		x.Eq(x.Digest(), string(added.Digest))
		x.Contains(added.Labels, "Foo")
		x.Len(added.Labels["Foo"], 1)
		x.Eq("bar", added.Labels["Foo"][0])

		got, err := statMeta(ctx, s, added.Digest)
		x.NoError(err)
		x.Eq(added.Digest, got.Digest)
		x.Contains(got.Labels, "Foo")
		x.Len(got.Labels["Foo"], 1)
		x.Eq("bar", got.Labels["Foo"][0])
	})
	for _, algo := range []digest.Algorithm{digest.SHA384, digest.SHA512} {
		t.Run(string(algo)+" lifecycle", func(t *testing.T) {
			ctx, x := x.New(t)
			s := new_store(t)
			d := flob.Digest(algo.FromBytes(x.Data()))
			m, err := s.Add(ctx, flob.Meta{Digest: d, Labels: flob.Labels{"Foo": {"bar"}}}, x.Reader())
			x.NoError(err)
			x.Eq(d, m.Digest)
			got, err := statMeta(ctx, s, d)
			x.NoError(err)
			x.Eq(d, got.Digest)
			x.Eq(int64(len(x.Data())), got.Size)
			x.Eq(m.Labels, got.Labels)
			r, opened, err := s.Open(ctx, d)
			x.NoError(err)
			defer r.Close()
			data, err := io.ReadAll(r)
			x.NoError(err)
			x.Eq(x.Data(), data)
			x.Eq(d, opened.Digest())
			_, err = s.Add(ctx, flob.Meta{Digest: d}, x.Reader())
			x.ErrorIs(err, flob.ErrAlreadyExists)
			x.NoError(s.Label(ctx, d, flob.Labels{"Foo": {"updated"}}))
			got, err = statMeta(ctx, s, d)
			x.NoError(err)
			x.Eq(flob.Labels{"Foo": {"updated"}}, got.Labels)
			canonical, err := s.Add(ctx, flob.Meta{}, x.Reader())
			x.NoError(err)
			x.Eq(flob.DigestFromBytes(x.Data()), canonical.Digest)
			x.NoError(s.Erase(ctx, d))
			_, err = statMeta(ctx, s, d)
			x.ErrorIs(err, flob.ErrNotExist)
			_, err = statMeta(ctx, s, canonical.Digest)
			x.NoError(err)
		})
		t.Run(string(algo)+" mismatch", func(t *testing.T) {
			ctx, x := x.New(t)
			s := new_store(t)
			d := flob.Digest(algo.FromBytes([]byte("different content")))
			_, err := s.Add(ctx, flob.Meta{Digest: d}, x.Reader())
			x.ErrorIs(err, flob.ErrDigestMismatch)
			_, err = statMeta(ctx, s, d)
			x.ErrorIs(err, flob.ErrNotExist)
			_, err = statMeta(ctx, s, flob.Digest(algo.FromBytes(x.Data())))
			x.ErrorIs(err, flob.ErrNotExist)
		})
	}
	t.Run("invalid digest returns an error", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)
		for _, d := range []flob.Digest{"unknown:abcd", "sha512:abcd", "malformed"} {
			if _, err := s.Add(ctx, flob.Meta{Digest: d}, x.Reader()); err == nil {
				t.Errorf("Add with invalid digest %q succeeded", d)
			}
		}
	})

	t.Run("add duplicate returns digest and ErrAlreadyExists", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		got, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.ErrorIs(err, flob.ErrAlreadyExists)
		x.Eq(m.Digest, got.Digest)
	})
	t.Run("stat missing returns ErrNotExist", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		_, err := statMeta(ctx, s, digestNil)
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("add with matching digest succeeds", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		added, err := s.Add(ctx, flob.Meta{Digest: flob.Digest(x.Digest())}, x.Reader())
		x.NoError(err)
		x.Eq(x.Digest(), string(added.Digest))

		got, err := statMeta(ctx, s, added.Digest)
		x.NoError(err)
		x.Eq(added.Digest, got.Digest)
	})
	t.Run("add with mismatched digest returns ErrDigestMismatch", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		// digestNil is a well-formed digest that does not match the content.
		_, err := s.Add(ctx, flob.Meta{Digest: digestNil}, x.Reader())
		x.ErrorIs(err, flob.ErrDigestMismatch)

		// The failed Add must not have stored anything.
		_, err = statMeta(ctx, s, flob.Digest(x.Digest()))
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("add pre-supplied digest of existing returns ErrAlreadyExists", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		got, err := s.Add(ctx, flob.Meta{Digest: m.Digest}, x.Reader())
		x.ErrorIs(err, flob.ErrAlreadyExists)
		x.Eq(m.Digest, got.Digest)
	})
	t.Run("open content matches the requested digest", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		r, _, err := s.Open(ctx, m.Digest)
		x.NoError(err)
		defer r.Close()

		got, err := io.ReadAll(r)
		x.NoError(err)
		x.Eq(m.Digest, flob.DigestFromBytes(got))
	})
	t.Run("erase then re-add succeeds", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		err = s.Erase(ctx, m.Digest)
		x.NoError(err)

		_, err = statMeta(ctx, s, m.Digest)
		x.ErrorIs(err, flob.ErrNotExist)

		// Re-adding the same content after erase must succeed, not fail with a leftover.
		m2, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)
		x.Eq(m.Digest, m2.Digest)

		got, err := statMeta(ctx, s, m2.Digest)
		x.NoError(err)
		x.Eq(m.Digest, got.Digest)
	})
	t.Run("add empty content roundtrips", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, bytes.NewReader(nil))
		x.NoError(err)
		x.Eq(int64(0), m.Size)

		r, gm, err := s.Open(ctx, m.Digest)
		x.NoError(err)
		defer r.Close()
		x.Eq(int64(0), mustSize(t, gm))

		got, err := io.ReadAll(r)
		x.NoError(err)
		x.Eq(0, len(got))
	})
	t.Run("returned labels are isolated from the stored copy", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		added, err := s.Add(ctx, flob.Meta{Labels: flob.Labels{"Media-Type": {"text/plain"}}}, x.Reader())
		x.NoError(err)

		// Mutating a returned label must not leak into the store's own copy.
		got, err := statMeta(ctx, s, added.Digest)
		x.NoError(err)
		if vs := got.Labels["Media-Type"]; len(vs) > 0 {
			vs[0] = "MUTATED"
		}

		again, err := statMeta(ctx, s, added.Digest)
		x.NoError(err)
		x.Eq("text/plain", again.Labels.Get("Media-Type"))
	})
	t.Run("open returns same content after add", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		m, err := s.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		r, _, err := s.Open(ctx, m.Digest)
		x.NoError(err)
		defer r.Close()

		got, err := io.ReadAll(r)
		x.NoError(err)
		x.Eq(x.Data(), got)
	})
	t.Run("label updates blob labels", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		labels_init := flob.Labels{"Media-Type": {"text/plain"}, "Version": {"1"}}
		added, err := s.Add(ctx, flob.Meta{Labels: labels_init}, x.Reader())
		x.NoError(err)

		got, err := statMeta(ctx, s, added.Digest)
		x.NoError(err)
		x.Eq(labels_init.Get("Media-Type"), got.Labels.Get("Media-Type"))
		x.Eq(labels_init.Get("Version"), got.Labels.Get("Version"))

		labels_new := flob.Labels{"Media-Type": {"application/json"}, "Version": {"2"}, "Author": {"test"}}
		err = s.Label(ctx, added.Digest, labels_new)
		x.NoError(err)

		got, err = statMeta(ctx, s, added.Digest)
		x.NoError(err)
		x.Eq(labels_new.Get("Media-Type"), got.Labels.Get("Media-Type"))
		x.Eq(labels_new.Get("Version"), got.Labels.Get("Version"))
		x.Eq(labels_new.Get("Author"), got.Labels.Get("Author"))
	})
	t.Run("label on missing blob returns ErrNotExist", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		labels := flob.Labels{"foo": {"bar"}}
		err := s.Label(ctx, digestNil, labels)
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("erase on missing blob does not return error", func(t *testing.T) {
		ctx, x := x.New(t)
		s := new_store(t)

		err := s.Erase(ctx, digestNil)
		x.NoError(err)
	})
	t.Run("stat across stores returns ErrNotExist", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		added, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		_, err = statMeta(ctx, s2, added.Digest)
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("open across stores returns ErrNotExist", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		added, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		_, _, err = s2.Open(ctx, added.Digest)
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("label across stores returns ErrNotExist", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		added, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		err = s2.Label(ctx, added.Digest, flob.Labels{"foo": {"bar"}})
		x.ErrorIs(err, flob.ErrNotExist)
	})
	t.Run("erase does not remove blob from other store", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		added, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		err = s2.Erase(ctx, added.Digest)
		x.NoError(err)

		_, err = statMeta(ctx, s1, added.Digest)
		x.NoError(err)
	})
	t.Run("duplicate check is scoped to each store", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		_, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)
		_, err = s2.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)

		_, err = s1.Add(ctx, flob.Meta{}, x.Reader())
		x.ErrorIs(err, flob.ErrAlreadyExists)
		_, err = s2.Add(ctx, flob.Meta{}, x.Reader())
		x.ErrorIs(err, flob.ErrAlreadyExists)
	})
	t.Run("same digest labels are isolated by store", func(t *testing.T) {
		ctx, x := x.New(t)

		stores := new_stores(t)
		s1 := stores.Use("a")
		s2 := stores.Use("b")

		m1, err := s1.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)
		m2, err := s2.Add(ctx, flob.Meta{}, x.Reader())
		x.NoError(err)
		x.Eq(m1.Digest, m2.Digest)

		labels_a := flob.Labels{"Media-Type": {"text/plain"}, "Repo": {"a"}}
		labels_b := flob.Labels{"Media-Type": {"application/json"}, "Repo": {"b"}}

		err = s1.Label(ctx, m1.Digest, labels_a)
		x.NoError(err)
		err = s2.Label(ctx, m2.Digest, labels_b)
		x.NoError(err)

		got_a, err := statMeta(ctx, s1, m1.Digest)
		x.NoError(err)
		got_b, err := statMeta(ctx, s2, m2.Digest)
		x.NoError(err)

		x.Eq(labels_a.Get("Media-Type"), got_a.Labels.Get("Media-Type"))
		x.Eq(labels_a.Get("Repo"), got_a.Labels.Get("Repo"))
		x.Eq(labels_b.Get("Media-Type"), got_b.Labels.Get("Media-Type"))
		x.Eq(labels_b.Get("Repo"), got_b.Labels.Get("Repo"))
	})
}
