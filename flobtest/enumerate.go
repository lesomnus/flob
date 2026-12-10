package flobtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/flob"
	"github.com/opencontainers/go-digest"
)

// Walk holds a pool to [flob.Walker]: a walk yields every reference of its own
// namespace once, with its size and labels, can be run again, and yields
// nothing once they are erased.
func Walk(t *testing.T, newStores NewStores) {
	t.Helper()

	stores := newStores(t)
	source := stores.Use("source")
	walker, ok := flob.AsWalker(source)
	if !ok {
		t.Fatal("missing Walker")
	}
	missing, ok := flob.AsWalker(stores.Use("missing"))
	if !ok {
		t.Fatal("missing Walker on empty namespace")
	}
	for info, err := range missing.Walk(t.Context()) {
		t.Fatalf("empty Walk yielded %v, %v", info, err)
	}
	expected := map[flob.Digest]flob.Meta{}
	for i, algo := range []digest.Algorithm{digest.SHA256, digest.SHA384, digest.SHA512} {
		content := strings.Repeat(fmt.Sprint(i), 5+i)
		m, err := source.Add(t.Context(), flob.Meta{Digest: flob.Digest(algo.FromString(content)), Labels: flob.Labels{"Owner": {fmt.Sprint(i)}}}, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		expected[m.Digest] = m
	}
	if _, err := stores.Use("other").Add(t.Context(), flob.Meta{}, strings.NewReader("not in source")); err != nil {
		t.Fatal(err)
	}
	seq := walker.Walk(t.Context())
	// Breaking one iteration must not consume state shared with later iterations.
	first := 0
	for info, err := range seq {
		if err != nil || info == nil {
			t.Fatalf("early Walk = %v, %v", info, err)
		}
		first++
		break
	}
	if first != 1 {
		t.Fatal("early Walk yielded nothing")
	}
	for range 2 {
		seen := map[flob.Digest]bool{}
		for info, err := range seq {
			if err != nil {
				t.Fatal(err)
			}
			if info == nil {
				t.Fatal("nil Info")
			}
			m, ok := expected[info.Digest()]
			if !ok || seen[info.Digest()] {
				t.Fatalf("unexpected or duplicate digest %s", info.Digest())
			}
			seen[info.Digest()] = true
			labels, err := info.Labels(t.Context())
			if err != nil || mustSize(t, info) != m.Size || labels.Get("Owner") != m.Labels.Get("Owner") {
				t.Fatalf("Info mismatch: %s %d %v, %v", info.Digest(), mustSize(t, info), labels, err)
			}
		}
		if len(seen) != len(expected) {
			t.Fatalf("walk count = %d", len(seen))
		}
	}
	for d := range expected {
		if err := source.Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
	}
	for info, err := range walker.Walk(t.Context()) {
		t.Fatalf("erased Walk yielded %v, %v", info, err)
	}
}

// Namespaces holds a pool to [flob.Namespacer]: it yields every namespace with
// at least one reference, by its original ID, once, and no namespace that was
// only used or whose references were all erased.
func Namespaces(t *testing.T, newStores NewStores) {
	t.Helper()

	stores := newStores(t)
	ns, ok := flob.AsNamespacer(stores)
	if !ok {
		t.Fatal("missing Namespacer")
	}
	stores.Use("never written")
	for id, err := range ns.Namespaces(t.Context()) {
		t.Fatalf("empty Namespaces = %q, %v", id, err)
	}
	expected := map[string]bool{"": true, "a/b": true, "~": true, "plain": true, "한글": true}
	for id := range expected {
		if _, err := stores.Use(id).Add(t.Context(), flob.Meta{}, strings.NewReader("content")); err != nil {
			t.Fatal(err)
		}
	}
	erased := stores.Use("erased")
	m, err := erased.Add(t.Context(), flob.Meta{}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	if err := erased.Erase(t.Context(), m.Digest); err != nil {
		t.Fatal(err)
	}
	seq := ns.Namespaces(t.Context())
	for _, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	for range 2 {
		seen := map[string]bool{}
		for id, err := range seq {
			if err != nil {
				t.Fatal(err)
			}
			if !expected[id] || seen[id] {
				t.Fatalf("unexpected or duplicate namespace %q", id)
			}
			seen[id] = true
		}
		if len(seen) != len(expected) {
			t.Fatalf("namespace count = %d", len(seen))
		}
	}
}

// EnumerationCancellation holds a pool's Walk and Namespaces to cancellation:
// a context canceled before yields only its error, and one canceled after the
// first entry yields that entry and then the error, once.
func EnumerationCancellation(t *testing.T, newStores NewStores) {
	t.Helper()

	stores := newStores(t)
	for _, id := range []string{"a", "b", "c"} {
		for _, content := range []string{"one", "two", "three"} {
			if _, err := stores.Use(id).Add(t.Context(), flob.Meta{}, strings.NewReader(content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	walker, _ := flob.AsWalker(stores.Use("a"))
	ns, _ := flob.AsNamespacer(stores)
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		if before {
			cancel()
		}
		count, errorCount := 0, 0
		for info, err := range walker.Walk(ctx) {
			if err != nil {
				if !errors.Is(err, context.Canceled) || info != nil {
					t.Fatalf("Walk cancellation: %v, %v", info, err)
				}
				errorCount++
			} else {
				count++
				cancel()
			}
		}
		cancel()
		want := 1
		if before {
			want = 0
		}
		if count != want || errorCount != 1 {
			t.Fatalf("Walk canceled: %d entries, %d errors", count, errorCount)
		}
		ctx, cancel = context.WithCancel(t.Context())
		if before {
			cancel()
		}
		count, errorCount = 0, 0
		for id, err := range ns.Namespaces(ctx) {
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Namespaces cancellation: %q, %v", id, err)
				}
				errorCount++
			} else {
				count++
				cancel()
			}
		}
		cancel()
		if count != want || errorCount != 1 {
			t.Fatalf("Namespaces canceled: %d entries, %d errors", count, errorCount)
		}
	}
}

func addedAt(t *testing.T, info flob.Info) time.Time {
	t.Helper()
	at, err := info.Added(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func walkedAt(t *testing.T, store flob.Store, d flob.Digest) time.Time {
	t.Helper()
	walker, _ := flob.AsWalker(store)
	for info, err := range walker.Walk(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if info.Digest() == d {
			return addedAt(t, info)
		}
	}
	t.Fatalf("walk missed %s", d)
	return time.Time{}
}

func within(t *testing.T, what string, at, before, after time.Time) {
	t.Helper()
	// S3 reports whole seconds through HEAD.
	if at.Before(before.Truncate(time.Second)) || at.After(after) {
		t.Fatalf("%s Added = %v; want within [%v, %v]", what, at, before, after)
	}
}

// Added holds a pool to [flob.Info.Added] as Stat, Open and Walk report it: an
// Add and a Link set it, a duplicate Add keeps it, and Label moves it.
func Added(t *testing.T, newStores NewStores) {
	t.Helper()

	ctx := t.Context()
	stores := newStores(t)
	source := stores.Use("source")
	before := time.Now()
	m, err := source.Add(ctx, flob.Meta{}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	info, err := source.Stat(ctx, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	within(t, "Stat", addedAt(t, info), before, after)
	reader, opened, err := source.Open(ctx, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	within(t, "Open", addedAt(t, opened), before, after)
	first := walkedAt(t, source, m.Digest)
	within(t, "Walk", first, before, after)

	// A duplicate Add keeps the time; Label advances it.
	time.Sleep(20 * time.Millisecond)
	if _, err := source.Add(ctx, flob.Meta{}, strings.NewReader("content")); !errors.Is(err, flob.ErrAlreadyExists) {
		t.Fatalf("duplicate Add = %v", err)
	}
	if got := walkedAt(t, source, m.Digest); !got.Equal(first) {
		t.Fatalf("duplicate Add moved Added from %v to %v", first, got)
	}
	if err := source.Label(ctx, m.Digest, flob.Labels{"Version": {"2"}}); err != nil {
		t.Fatal(err)
	}
	if got := walkedAt(t, source, m.Digest); !got.After(first) || got.After(time.Now()) {
		t.Fatalf("Label Added = %v; previous %v", got, first)
	}

	linked := stores.Use("linked")
	before = time.Now()
	if _, err := requireLinker(t, linked).Link(ctx, m.Digest, source); err != nil {
		t.Fatal(err)
	}
	within(t, "Link", walkedAt(t, linked, m.Digest), before, time.Now())
}

// AddedByCommit holds a pool's [flob.Stager] to [flob.Info.Added]: a staged
// commit sets it.
func AddedByCommit(t *testing.T, newStores NewStores) {
	t.Helper()

	ctx := t.Context()
	stores := newStores(t)
	staged := stores.Use("staged")
	stager, ok := flob.AsStager(staged)
	if !ok {
		t.Fatal("missing Stager")
	}
	stage, err := stager.Begin(ctx, flob.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Append(ctx, 0, strings.NewReader("staged")); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	committed, err := stage.Commit(ctx, flob.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	within(t, "Commit", walkedAt(t, staged, committed.Digest), before, time.Now())
}
