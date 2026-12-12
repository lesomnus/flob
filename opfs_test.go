//go:build js && wasm

package flob

// These tests need a dedicated worker of a browser: see opfstest/run.mjs.
//
//	GOOS=js GOARCH=wasm go test -exec "node $PWD/opfstest/run.mjs" -run Opfs .

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall/js"
	"testing"
	"time"
)

// opfsTestDir answers a fresh directory path below the OPFS root, removed
// when the test ends.
func opfsTestDir(t *testing.T) string {
	t.Helper()
	var id [8]byte
	rand.Read(id[:])
	path := "flobtest/" + hex.EncodeToString(id[:])
	t.Cleanup(func() {
		root, err := opfsAwaitCall(js.Global().Get("navigator").Get("storage"), "getDirectory")
		if err != nil {
			t.Error(err)
			return
		}
		parent, err := opfsDir(root, "flobtest", false)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := opfsAwaitCall(parent, "removeEntry", strings.TrimPrefix(path, "flobtest/"), map[string]any{"recursive": true}); err != nil && !errors.Is(err, ErrNotExist) {
			t.Errorf("remove %s: %v", path, err)
		}
	})
	return path
}

func newOpfsStores(t *testing.T) *OpfsStores {
	t.Helper()
	return openOpfsStores(t, opfsTestDir(t))
}

func openOpfsStores(t *testing.T, path string) *OpfsStores {
	t.Helper()
	s, err := NewOpfsStores(t.Context(), path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// NewOpfsTestStores is a pool in a fresh directory, for the contract tests of
// package flob_test.
func NewOpfsTestStores(t *testing.T) *OpfsStores {
	t.Helper()
	return newOpfsStores(t)
}

// opfsRaw opens a directory below the OPFS root without taking it, to look at
// it as another implementation would.
func opfsRaw(t *testing.T, path ...string) js.Value {
	t.Helper()
	dir, err := opfsAwaitCall(js.Global().Get("navigator").Get("storage"), "getDirectory")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range path {
		for _, name := range strings.Split(p, "/") {
			if dir, err = opfsDir(dir, name, false); err != nil {
				t.Fatalf("%v: %v", path, err)
			}
		}
	}
	return dir
}

func opfsRawNames(t *testing.T, dir js.Value) []string {
	t.Helper()
	es, err := opfsList(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.name)
	}
	return names
}

// opfsRawRead reads a file, waiting for a terminated worker's access handle
// on it to be released.
func opfsRawRead(t *testing.T, dir js.Value, name string) []byte {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, err := opfsReadFile(dir, name)
		if err == nil {
			return b
		}
		if opfsErrorName(err) != "NoModificationAllowedError" || time.Now().After(deadline) {
			t.Fatalf("read %s: %v", name, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// opfsRawBlobs checks the invariant of the layout on a directory as it is:
// every finished record under a digest names a data file whose bytes have
// that digest and the recorded size. It answers the digests and the data
// files that no record names.
func opfsRawBlobs(t *testing.T, path string) (blobs []Digest, loose []string) {
	t.Helper()
	named := map[string]bool{}
	blob := opfsRaw(t, path, "blob")
	for _, algo := range opfsRawNames(t, blob) {
		dir := opfsRaw(t, path, "blob", algo)
		for _, name := range opfsRawNames(t, dir) {
			d, ok := opfsDigest(algo, name)
			if !ok {
				continue
			}
			b, _, ok := opfsLast[opfsBlob](opfsRawRead(t, dir, name))
			if !ok {
				continue
			}
			named[b.Data] = true
			content := opfsRawRead(t, opfsRaw(t, path, "data"), b.Data)
			if got := Digest(d.Algorithm().FromBytes(content)); got != d || int64(len(content)) != b.Size {
				t.Errorf("%s names %s: %d bytes of %s, record says %d", d, b.Data, len(content), got, b.Size)
			}
			blobs = append(blobs, d)
		}
	}
	for _, name := range opfsRawNames(t, opfsRaw(t, path, "data")) {
		if !named[name] {
			loose = append(loose, name)
		}
	}
	return blobs, loose
}

// opfsGen is a reader of size deterministic bytes, any range of which can be
// produced again.
type opfsGen struct {
	off, size int64
	progress  func(off int64)
}

func opfsGenAt(p []byte, off int64) {
	for i := range p {
		o := uint64(off) + uint64(i)
		x := (o / 8) + 0x9e3779b97f4a7c15
		x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 27)) * 0x94d049bb133111eb
		x ^= x >> 31
		p[i] = byte(x >> (8 * (o % 8)))
	}
}

func (g *opfsGen) Read(p []byte) (int, error) {
	if g.off >= g.size {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), g.size-g.off)]
	opfsGenAt(p, g.off)
	before := g.off
	g.off += int64(len(p))
	if g.progress != nil && before>>20 != g.off>>20 {
		g.progress(g.off)
	}
	return len(p), nil
}

func opfsGenDigest(size int64) Digest {
	d, err := DigestFromReader(&opfsGen{size: size})
	if err != nil {
		panic(err)
	}
	return d
}

func opfsWasmMemory() int64 {
	return int64(js.Global().Get("flobWasmMemory").Get("buffer").Get("byteLength").Int())
}

// TestOpfsLargeBlob adds 64 MiB and reads it back in ranges, and holds the
// memory the store takes for it to a few chunks.
func TestOpfsLargeBlob(t *testing.T) {
	const size = 64 << 20
	ctx := t.Context()
	s := newOpfsStores(t).Use("large")
	want := opfsGenDigest(size)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	memBefore := opfsWasmMemory()

	m, err := s.Add(ctx, Meta{}, &opfsGen{size: size})
	if err != nil {
		t.Fatal(err)
	}
	if m.Digest != want || m.Size != size {
		t.Fatalf("Add = %v", m)
	}
	r, info, err := s.Open(ctx, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := mustOpfsSize(t, info); got != size {
		t.Fatalf("size %d", got)
	}
	got := make([]byte, 1<<20)
	expect := make([]byte, 1<<20)
	for i, off := range []int64{0, size - 1<<20, 12345678, 1 << 25, 7, size - 1, size / 3} {
		n := min(int64(len(got)), size-off)
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(r, got[:n]); err != nil {
			t.Fatalf("range %d at %d: %v", i, off, err)
		}
		opfsGenAt(expect[:n], off)
		if !bytes.Equal(got[:n], expect[:n]) {
			t.Fatalf("range %d at %d differs", i, off)
		}
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if n, err := io.CopyBuffer(h, r, got); err != nil || n != size {
		t.Fatalf("read %d: %v", n, err)
	}
	if d := Digest(fmt.Sprintf("sha256:%x", h.Sum(nil))); d != want {
		t.Fatalf("read back %s", d)
	}
	if n, err := r.Read(got); n != 0 || err != io.EOF {
		t.Fatalf("read at the end = %d, %v", n, err)
	}

	runtime.ReadMemStats(&after)
	memAfter := opfsWasmMemory()
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("64 MiB added and read back: Go allocated %.1f MiB in all, heap in use %.1f -> %.1f MiB, wasm memory %.1f -> %.1f MiB",
		float64(allocated)/(1<<20), float64(before.HeapInuse)/(1<<20), float64(after.HeapInuse)/(1<<20), float64(memBefore)/(1<<20), float64(memAfter)/(1<<20))
	if pm := js.Global().Get("performance").Get("memory"); !pm.IsUndefined() {
		t.Logf("JS heap: %d bytes used", pm.Get("usedJSHeapSize").Int())
	}
	if allocated > 16<<20 {
		t.Errorf("Go allocated %d bytes for a blob of %d", allocated, size)
	}
	if memAfter-memBefore > 16<<20 {
		t.Errorf("wasm memory grew %d bytes for a blob of %d", memAfter-memBefore, size)
	}
}

func mustOpfsSize(t *testing.T, info Info) int64 {
	t.Helper()
	size, err := info.Size(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func opfsUsage(t *testing.T) int64 {
	t.Helper()
	est, err := opfsAwaitCall(js.Global().Get("navigator").Get("storage"), "estimate")
	if err != nil {
		t.Fatal(err)
	}
	return int64(est.Get("usage").Float())
}

// TestOpfsEraseGivesSpaceBack erases the last reference of a blob and finds
// its bytes gone at once; while a reader has it open, they go when it closes.
func TestOpfsEraseGivesSpaceBack(t *testing.T) {
	const size = 16 << 20
	ctx := t.Context()
	path := opfsTestDir(t)
	stores := openOpfsStores(t, path)
	a, b := stores.Use("a"), stores.Use("b")

	empty := opfsUsage(t)
	m, err := a.Add(ctx, Meta{}, &opfsGen{size: size})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := requireOpfsLinker(t, b).Link(ctx, m.Digest, a); err != nil {
		t.Fatal(err)
	}
	added := opfsUsage(t)

	if err := a.Erase(ctx, m.Digest); err != nil {
		t.Fatal(err)
	}
	if blobs, loose := opfsRawBlobs(t, path); len(blobs) != 1 || len(loose) != 0 {
		t.Fatalf("with a reference left: blobs %v, loose data %v", blobs, loose)
	}

	r, _, err := b.Open(ctx, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Erase(ctx, m.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, m.Digest); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Stat after the last Erase: %v", err)
	}
	// The open reader still reads the whole blob.
	if d, err := DigestFromReader(r); err != nil || d != m.Digest {
		t.Fatalf("reading after Erase: %s, %v", d, err)
	}
	if blobs, loose := opfsRawBlobs(t, path); len(blobs) != 0 || len(loose) != 1 {
		t.Fatalf("while a reader is open: blobs %v, loose data %v", blobs, loose)
	}
	r.Close()
	blobs, loose := opfsRawBlobs(t, path)
	if len(blobs) != 0 || len(loose) != 0 {
		t.Fatalf("after the last Erase: blobs %v, loose data %v", blobs, loose)
	}
	erased := opfsUsage(t)
	t.Logf("navigator.storage.estimate usage: empty %d, with a 16 MiB blob %d, after the last Erase %d", empty, added, erased)
	if added-empty < size {
		t.Errorf("usage grew %d for a blob of %d", added-empty, size)
	}
	if added-erased < size {
		t.Errorf("usage fell %d after erasing a blob of %d", added-erased, size)
	}
}

func requireOpfsLinker(t *testing.T, s Store) Linker {
	t.Helper()
	l, ok := AsLinker(s)
	if !ok {
		t.Fatal("no Linker")
	}
	return l
}

// TestOpfsReadersShare reads one blob through several readers at once: an
// access handle is exclusive, so they share one.
func TestOpfsReadersShare(t *testing.T) {
	ctx := t.Context()
	s := newOpfsStores(t).Use("a")
	content := bytes.Repeat([]byte("0123456789"), 1000)
	m, err := s.Add(ctx, Meta{}, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	var rs []io.ReadSeekCloser
	for range 3 {
		r, _, err := s.Open(ctx, m.Digest)
		if err != nil {
			t.Fatal(err)
		}
		rs = append(rs, r)
	}
	for i, r := range rs {
		if _, err := r.Seek(int64(i*10+i), io.SeekStart); err != nil {
			t.Fatal(err)
		}
	}
	for i, r := range rs {
		got := make([]byte, 5)
		if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, content[i*11:i*11+5]) {
			t.Fatalf("reader %d: %q, %v", i, got, err)
		}
	}
	rs[0].Close()
	rs[1].Close()
	if got, err := io.ReadAll(rs[2]); err != nil || !bytes.Equal(got, content[27:]) {
		t.Fatalf("the last reader: %d bytes, %v", len(got), err)
	}
	rs[2].Close()
	r, _, err := s.Open(ctx, m.Digest)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("reopened: %d bytes, %v", len(got), err)
	}
}

// TestOpfsLabelCutShort finds the labels a marker had before a Label whose
// line was cut short, and a later Label written after it.
func TestOpfsLabelCutShort(t *testing.T) {
	ctx := t.Context()
	path := opfsTestDir(t)
	stores := openOpfsStores(t, path)
	s := stores.Use("a")
	m, err := s.Add(ctx, Meta{Labels: Labels{"Version": {"1"}}}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	stores.Close()

	dir := opfsRaw(t, path, "refs", "a", "sha256")
	content := opfsRawRead(t, dir, m.Digest.Encoded())
	cut := append(content, `{"added":"2026-01-02T03:04:05Z","size":7,"labels":{"Version":["2"]`...)
	if err := opfsWriteFile(dir, m.Digest.Encoded(), cut); err != nil {
		t.Fatal(err)
	}

	stores = openOpfsStores(t, path)
	s = stores.Use("a")
	labels := opfsLabels(t, s, m.Digest)
	if labels.Get("Version") != "1" {
		t.Fatalf("labels after a cut-short Label: %v", labels)
	}
	if err := s.Label(ctx, m.Digest, Labels{"Version": {"3"}}); err != nil {
		t.Fatal(err)
	}
	if labels := opfsLabels(t, s, m.Digest); labels.Get("Version") != "3" {
		t.Fatalf("labels after Label: %v", labels)
	}
	stores.Close()
	content = opfsRawRead(t, dir, m.Digest.Encoded())
	if lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n"); len(lines) != 2 || !strings.Contains(lines[1], `"3"`) {
		t.Fatalf("marker after Label:\n%s", content)
	}
}

func opfsLabels(t *testing.T, s Store, d Digest) Labels {
	t.Helper()
	info, err := s.Stat(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := info.Labels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return labels
}

func TestOpfsLast(t *testing.T) {
	one := `{"size":1,"data":"00000000000000000000000000000000"}` + "\n"
	two := `{"size":2,"data":"00000000000000000000000000000000"}` + "\n"
	for _, c := range []struct {
		content string
		end     int
		size    int64
		ok      bool
	}{
		{"", 0, 0, false},
		{one[:len(one)-1], 0, 0, false},
		{one, len(one), 1, true},
		{one + two[:12], len(one), 1, true},
		{one + two, len(one + two), 2, true},
		{one + "garbage\n", len(one + "garbage\n"), 1, true},
		{`{"size":-1,"data":"00000000000000000000000000000000"}` + "\n", 54, 0, false},
		{`{"size":1,"data":"0000"}` + "\n", 25, 0, false},
	} {
		b, end, ok := opfsLast[opfsBlob]([]byte(c.content))
		if end != c.end || ok != c.ok || ok && b.Size != c.size {
			t.Errorf("%q: %d, %v, %v", c.content, end, ok, b)
		}
	}

	// A later line that is complete JSON but no valid record leaves nothing
	// of itself in the record taken.
	taken := `{"added":"2026-12-12T08:09:10Z","size":7}` + "\n"
	for _, rejected := range []string{
		`{"labels":{"K":["leak"]}}`,
		`{"added":"2026-12-12T08:15:00Z","size":-1,"labels":{"K":["leak"]}}`,
		`{"added":"not a time","size":8,"labels":{"K":["leak"]}}`,
	} {
		r, _, ok := opfsLast[opfsRef]([]byte(taken + rejected + "\n"))
		if !ok || r.Size != 7 || r.Labels != nil {
			t.Errorf("%s after a valid line: %v, %+v", rejected, ok, r)
		}
	}
}

// TestOpfsRejectedLineLeaksNothing reads a marker whose last line is complete
// JSON but no valid record: the labels are those of the line before.
func TestOpfsRejectedLineLeaksNothing(t *testing.T) {
	ctx := t.Context()
	path := opfsTestDir(t)
	stores := openOpfsStores(t, path)
	m, err := stores.Use("a").Add(ctx, Meta{}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	stores.Close()

	dir := opfsRaw(t, path, "refs", "a", "sha256")
	content := opfsRawRead(t, dir, m.Digest.Encoded())
	content = append(content, `{"added":"2026-12-12T08:15:00Z","size":-1,"labels":{"K":["leak"]}}`+"\n"...)
	if err := opfsWriteFile(dir, m.Digest.Encoded(), content); err != nil {
		t.Fatal(err)
	}

	stores = openOpfsStores(t, path)
	if labels := opfsLabels(t, stores.Use("a"), m.Digest); len(labels) != 0 {
		t.Fatalf("labels = %v; want none", labels)
	}
}

// TestOpfsDirectoryAtRecord damages a directory with a directory where a
// record file should be, and a file where a directory should be, each of
// which reads as absent (opfs.md); the store removes neither.
func TestOpfsDirectoryAtRecord(t *testing.T) {
	ctx := t.Context()
	absent := func(t *testing.T, s Store, d Digest) {
		t.Helper()
		if _, err := s.Stat(ctx, d); !errors.Is(err, ErrNotExist) {
			t.Errorf("Stat = %v; want ErrNotExist", err)
		}
		if r, _, err := s.Open(ctx, d); !errors.Is(err, ErrNotExist) {
			if err == nil {
				r.Close()
			}
			t.Errorf("Open = %v; want ErrNotExist", err)
		}
		if err := s.Label(ctx, d, Labels{"K": {"v"}}); !errors.Is(err, ErrNotExist) {
			t.Errorf("Label = %v; want ErrNotExist", err)
		}
		for info, err := range s.(Walker).Walk(ctx) {
			if err != nil {
				t.Errorf("Walk: %v", err)
			} else if info.Digest() == d {
				t.Errorf("Walk yields %s", d)
			}
		}
	}
	isDir := func(t *testing.T, dir js.Value, name string) {
		t.Helper()
		if _, err := opfsDir(dir, name, false); err != nil {
			t.Errorf("%s is no longer a directory: %v", name, err)
		}
	}

	t.Run("marker", func(t *testing.T) {
		path := opfsTestDir(t)
		stores := openOpfsStores(t, path)
		m, err := stores.Use("b").Add(ctx, Meta{}, strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		// Store a has its directories, and a directory where its marker for
		// the blob would be, with something in it.
		if _, err := stores.Use("a").Add(ctx, Meta{}, strings.NewReader("other")); err != nil {
			t.Fatal(err)
		}
		stores.Close()
		dir := opfsRaw(t, path, "refs", "a", "sha256")
		sub, err := opfsDir(dir, m.Digest.Encoded(), true)
		if err != nil {
			t.Fatal(err)
		}
		if err := opfsWriteFile(sub, "x", []byte("x")); err != nil {
			t.Fatal(err)
		}

		stores = openOpfsStores(t, path)
		s := stores.Use("a")
		absent(t, s, m.Digest)
		if err := s.Erase(ctx, m.Digest); err != nil {
			t.Errorf("Erase = %v; want nil", err)
		}
		if err := stores.Use("b").Erase(ctx, m.Digest); err != nil {
			t.Errorf("Erase of b's = %v", err)
		}
		if _, err := stores.Reclaim(ctx, time.Minute); err != nil {
			t.Errorf("Reclaim = %v", err)
		}
		stores.Close()
		isDir(t, dir, m.Digest.Encoded())
		if blobs, _ := opfsRawBlobs(t, path); len(blobs) != 1 {
			t.Errorf("blobs = %v; want the other one only", blobs)
		}
	})

	t.Run("blob record", func(t *testing.T) {
		path := opfsTestDir(t)
		stores := openOpfsStores(t, path)
		s := stores.Use("a")
		m, err := s.Add(ctx, Meta{}, strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		stores.Close()
		dir := opfsRaw(t, path, "blob", "sha256")
		if err := opfsRemove(dir, m.Digest.Encoded()); err != nil {
			t.Fatal(err)
		}
		sub, err := opfsDir(dir, m.Digest.Encoded(), true)
		if err != nil {
			t.Fatal(err)
		}
		if err := opfsWriteFile(sub, "x", []byte("x")); err != nil {
			t.Fatal(err)
		}

		// Opening sweeps the marker, whose blob has no record.
		stores = openOpfsStores(t, path)
		s = stores.Use("a")
		absent(t, s, m.Digest)
		if _, err := s.(PoolLinker).LinkPool(ctx, Meta{Digest: m.Digest}); !errors.Is(err, ErrNotExist) {
			t.Errorf("LinkPool = %v; want ErrNotExist", err)
		}
		if err := s.Erase(ctx, m.Digest); err != nil {
			t.Errorf("Erase = %v; want nil", err)
		}
		if _, err := stores.Reclaim(ctx, time.Minute); err != nil {
			t.Errorf("Reclaim = %v", err)
		}
		stores.Close()
		isDir(t, dir, m.Digest.Encoded())
		if names := opfsRawNames(t, opfsRaw(t, path, "refs", "a", "sha256")); len(names) != 0 {
			t.Errorf("markers left: %v", names)
		}
	})

	t.Run("blob record, damaged while open", func(t *testing.T) {
		path := opfsTestDir(t)
		stores := openOpfsStores(t, path)
		s := stores.Use("a")
		m, err := s.Add(ctx, Meta{}, strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		dir := opfsRaw(t, path, "blob", "sha256")
		if err := opfsRemove(dir, m.Digest.Encoded()); err != nil {
			t.Fatal(err)
		}
		sub, err := opfsDir(dir, m.Digest.Encoded(), true)
		if err != nil {
			t.Fatal(err)
		}
		if err := opfsWriteFile(sub, "x", []byte("x")); err != nil {
			t.Fatal(err)
		}

		// The marker is still there; the blob it names reads as absent.
		if r, _, err := s.Open(ctx, m.Digest); !errors.Is(err, ErrNotExist) {
			if err == nil {
				r.Close()
			}
			t.Errorf("Open = %v; want ErrNotExist", err)
		}
		// Erasing the last reference drops the blob's record: a directory
		// is not one, and stays.
		if err := s.Erase(ctx, m.Digest); err != nil {
			t.Errorf("Erase = %v; want nil", err)
		}
		if _, err := s.Stat(ctx, m.Digest); !errors.Is(err, ErrNotExist) {
			t.Errorf("Stat after Erase = %v; want ErrNotExist", err)
		}
		stores.Close()
		isDir(t, dir, m.Digest.Encoded())
	})

	t.Run("file where a directory should be", func(t *testing.T) {
		path := opfsTestDir(t)
		stores := openOpfsStores(t, path)
		m, err := stores.Use("b").Add(ctx, Meta{}, strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		stores.Close()
		// Store a's namespace is a file.
		if err := opfsWriteFile(opfsRaw(t, path, "refs"), "a", []byte("x")); err != nil {
			t.Fatal(err)
		}
		stores = openOpfsStores(t, path)
		s := stores.Use("a")
		absent(t, s, m.Digest)
		if err := s.Erase(ctx, m.Digest); err != nil {
			t.Errorf("Erase = %v; want nil", err)
		}
		if _, err := stores.Use("b").Stat(ctx, m.Digest); err != nil {
			t.Errorf("b's Stat = %v", err)
		}
	})
}

// TestOpfsReclaim takes what a terminated Add left and skips what this
// opener's Add is writing.
func TestOpfsReclaim(t *testing.T) {
	ctx := t.Context()
	path := opfsTestDir(t)
	stores := openOpfsStores(t, path)
	s := stores.Use("a")
	if _, err := s.Add(ctx, Meta{}, strings.NewReader("kept")); err != nil {
		t.Fatal(err)
	}
	if err := opfsWriteFile(opfsRaw(t, path, "data"), strings.Repeat("ab", 16), []byte("left by a terminated Add")); err != nil {
		t.Fatal(err)
	}

	held, release := make(chan struct{}), make(chan struct{})
	opfsHook = func(point string) {
		if point == "data" {
			close(held)
			<-release
		}
	}
	defer func() { opfsHook = nil }()
	added := make(chan error, 1)
	go func() {
		_, err := s.Add(ctx, Meta{}, strings.NewReader("in flight"))
		added <- err
	}()
	<-held

	n, err := stores.Reclaim(ctx, time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("Reclaim = %d, %v", n, err)
	}
	close(release)
	if err := <-added; err != nil {
		t.Fatalf("the Add in flight: %v", err)
	}
	if blobs, loose := opfsRawBlobs(t, path); len(blobs) != 2 || len(loose) != 0 {
		t.Fatalf("blobs %v, loose data %v", blobs, loose)
	}
	if n, err := stores.Reclaim(ctx, time.Minute); err != nil || n != 0 {
		t.Fatalf("second Reclaim = %d, %v", n, err)
	}
}

// opfsChild is this test binary running in a worker of its own, which the
// test can terminate.
type opfsChild struct {
	w       js.Value
	onmsg   js.Func
	mu      sync.Mutex
	partial string
	lines   chan string
	exit    chan int
}

func startOpfsChild(t *testing.T, env map[string]string) *opfsChild {
	t.Helper()
	c := &opfsChild{lines: make(chan string, 4096), exit: make(chan int, 1)}
	c.onmsg = js.FuncOf(func(_ js.Value, args []js.Value) any {
		m := args[0].Get("data")
		switch m.Get("type").String() {
		case "out":
			c.mu.Lock()
			c.partial += m.Get("text").String()
			for {
				i := strings.IndexByte(c.partial, '\n')
				if i < 0 {
					break
				}
				select {
				case c.lines <- c.partial[:i]:
				default:
				}
				c.partial = c.partial[i+1:]
			}
			c.mu.Unlock()
		case "exit":
			c.exit <- m.Get("code").Int()
		}
		return nil
	})
	c.w = js.Global().Get("Worker").New("/worker.js")
	c.w.Set("onmessage", c.onmsg)
	jsEnv := map[string]any{}
	for k, v := range env {
		jsEnv[k] = v
	}
	c.w.Call("postMessage", map[string]any{
		"argv": []any{"-test.run=^TestOpfsChild$", "-test.v"},
		"env":  jsEnv,
	})
	t.Cleanup(c.kill)
	return c
}

func (c *opfsChild) kill() {
	c.w.Call("terminate")
	c.onmsg.Release()
}

// waitFor answers the first line of the child's output for which match is
// true; the child exiting or a minute passing fails the test.
func (c *opfsChild) waitFor(t *testing.T, match func(string) bool) string {
	t.Helper()
	timeout := time.After(time.Minute)
	for {
		select {
		case line := <-c.lines:
			if match(line) {
				return line
			}
		case code := <-c.exit:
			t.Fatalf("the child exited with %d", code)
		case <-timeout:
			t.Fatal("the child said nothing for a minute")
		}
	}
}

// reopenOpfsStores opens a directory a terminated worker held, which it
// releases a moment after.
func reopenOpfsStores(t *testing.T, path string) *OpfsStores {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := NewOpfsStores(t.Context(), path)
		if err == nil {
			t.Cleanup(func() { s.Close() })
			return s
		}
		if !errors.Is(err, ErrOpfsInUse) || time.Now().After(deadline) {
			t.Fatalf("reopen: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const opfsKillSize = 64 << 20

var opfsKillFirst = []byte("the first blob, added whole")

// TestOpfsChild is what a child worker runs; it is skipped otherwise.
func TestOpfsChild(t *testing.T) {
	scenario, path := os.Getenv("FLOB_OPFS_CHILD"), os.Getenv("FLOB_OPFS_DIR")
	if scenario == "" {
		t.Skip("run by the tests that start a child worker")
	}
	ctx := t.Context()
	stores, err := NewOpfsStores(ctx, path)
	if scenario == "open" {
		fmt.Printf("FLOB-OPFS-OPEN %v\n", err)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	s := stores.Use("a")
	if _, err := s.Add(ctx, Meta{Labels: Labels{"Name": {"first"}}}, bytes.NewReader(opfsKillFirst)); err != nil {
		t.Fatal(err)
	}
	gen := &opfsGen{size: opfsKillSize}
	var m Meta
	switch point, _ := strings.CutPrefix(scenario, "kill:"); point {
	case "mid":
		// As a CacheStore's fill adds: the digest and size known before.
		m = Meta{Digest: Digest(os.Getenv("FLOB_OPFS_DIGEST")), Size: opfsKillSize}
		gen.progress = func(off int64) {
			fmt.Printf("FLOB-OPFS-PROGRESS %d\n", off>>20)
			if off >= 8<<20 {
				// Slow enough for the kill to land before the end.
				time.Sleep(20 * time.Millisecond)
			}
		}
	default:
		opfsHook = func(p string) {
			if p == point {
				fmt.Println("FLOB-OPFS-KILL")
				time.Sleep(time.Hour)
			}
		}
	}
	fmt.Println("FLOB-OPFS-ADDING")
	_, err = s.Add(ctx, m, gen)
	fmt.Printf("FLOB-OPFS-ADDED %v\n", err)
}

// TestOpfsKillMidAdd terminates a worker in the middle of an Add -- while it
// writes the bytes, once they are written, once the record is -- and opens
// the directory again: the blob added before is whole, the interrupted one is
// absent, no finished record names bytes other than its digest's, and what
// the Add left is swept.
func TestOpfsKillMidAdd(t *testing.T) {
	first := DigestFromBytes(opfsKillFirst)
	second := opfsGenDigest(opfsKillSize)
	for _, point := range []string{"mid", "data", "record"} {
		t.Run(point, func(t *testing.T) {
			path := opfsTestDir(t)
			// The directory exists before the child takes it, so that the
			// cleanup finds it.
			s, err := NewOpfsStores(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()

			child := startOpfsChild(t, map[string]string{"FLOB_OPFS_CHILD": "kill:" + point, "FLOB_OPFS_DIR": path, "FLOB_OPFS_DIGEST": string(second)})
			child.waitFor(t, func(line string) bool { return line == "FLOB-OPFS-ADDING" })
			if point == "mid" {
				child.waitFor(t, func(line string) bool { return line == "FLOB-OPFS-PROGRESS 8" })
			} else {
				child.waitFor(t, func(line string) bool { return line == "FLOB-OPFS-KILL" })
			}
			child.kill()

			// As the directory was left, before anything sweeps it.
			blobs, loose := opfsRawBlobs(t, path)
			t.Logf("left: records %v, data no record names %v", blobs, loose)
			switch point {
			case "mid":
				if len(blobs) != 1 || blobs[0] != first || len(loose) != 1 {
					t.Fatalf("records %v, loose data %v", blobs, loose)
				}
				written := len(opfsRawRead(t, opfsRaw(t, path, "data"), loose[0]))
				t.Logf("the interrupted Add had written %d bytes of %d", written, opfsKillSize)
				if written >= opfsKillSize {
					t.Fatalf("the Add was not interrupted: %d bytes", written)
				}
			case "data":
				if len(blobs) != 1 || len(loose) != 1 {
					t.Fatalf("records %v, loose data %v", blobs, loose)
				}
			case "record":
				if len(blobs) != 2 || len(loose) != 0 {
					t.Fatalf("records %v, loose data %v", blobs, loose)
				}
			}

			stores := reopenOpfsStores(t, path)
			a := stores.Use("a")
			r, info, err := a.Open(t.Context(), first)
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(r)
			r.Close()
			if err != nil || !bytes.Equal(content, opfsKillFirst) {
				t.Fatalf("the first blob: %q, %v", content, err)
			}
			if labels, _ := info.Labels(t.Context()); labels.Get("Name") != "first" {
				t.Fatalf("the first blob's labels: %v", labels)
			}
			if _, err := a.Stat(t.Context(), second); !errors.Is(err, ErrNotExist) {
				t.Fatalf("the interrupted blob: %v", err)
			}
			if _, err := a.(PoolLinker).LinkPool(t.Context(), Meta{Digest: second}); !errors.Is(err, ErrNotExist) {
				t.Fatalf("the interrupted blob in the pool: %v", err)
			}
			blobs, loose = opfsRawBlobs(t, path)
			if len(blobs) != 1 || blobs[0] != first || len(loose) != 0 {
				t.Fatalf("after reopening: records %v, loose data %v", blobs, loose)
			}

			// And the interrupted blob can be added.
			if _, err := a.Add(t.Context(), Meta{Digest: second}, &opfsGen{size: opfsKillSize}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestOpfsSecondOpener finds a directory held -- by this worker or another --
// refused with ErrOpfsInUse, and free again once the holder closes it.
func TestOpfsSecondOpener(t *testing.T) {
	path := opfsTestDir(t)
	first := openOpfsStores(t, path)
	if _, err := first.Use("a").Add(t.Context(), Meta{}, strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}

	if _, err := NewOpfsStores(t.Context(), path); !errors.Is(err, ErrOpfsInUse) {
		t.Fatalf("a second opener in this worker: %v", err)
	}
	child := startOpfsChild(t, map[string]string{"FLOB_OPFS_CHILD": "open", "FLOB_OPFS_DIR": path})
	line := child.waitFor(t, func(line string) bool { return strings.HasPrefix(line, "FLOB-OPFS-OPEN ") })
	if want := "FLOB-OPFS-OPEN " + ErrOpfsInUse.Error(); line != want {
		t.Fatalf("a second opener in another worker: %q; want %q", line, want)
	}

	first.Close()
	if _, err := first.Use("a").Stat(t.Context(), DigestFromBytes([]byte("content"))); !errors.Is(err, errOpfsClosed) {
		t.Fatalf("Stat after Close: %v", err)
	}
	second := openOpfsStores(t, path)
	if _, err := second.Use("a").Stat(t.Context(), DigestFromBytes([]byte("content"))); err != nil {
		t.Fatalf("the next opener: %v", err)
	}
}
