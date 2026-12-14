package sqltest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lesomnus/flob"
)

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func read(ctx context.Context, s flob.Store, d flob.Digest) ([]byte, error) {
	r, _, err := s.Open(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", d, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", d, err)
	}
	return b, nil
}

func readAll(t *testing.T, s flob.Store, d flob.Digest) []byte {
	t.Helper()
	b, err := read(t.Context(), s, d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func forEach(t *testing.T, run func(*testing.T, backend)) {
	for _, b := range ownBackends() {
		t.Run(b.name, func(t *testing.T) { run(t, b) })
	}
}

func TestReadAndSeekAcrossChunks(t *testing.T) {
	const chunk = 8
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: chunk})
		s := p.Use("a")
		for _, size := range []int{0, 1, chunk - 1, chunk, chunk + 1, 5*chunk + 3} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				content := randomBytes(t, size)
				m, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(content))
				if err != nil {
					t.Fatal(err)
				}
				if m.Size != int64(size) {
					t.Fatalf("size = %d", m.Size)
				}
				blob := "(SELECT id FROM {p}blob WHERE digest = '" + string(m.Digest) + "')"
				if got, want := p.count(t, "chunk", "blob_id = "+blob), (size+chunk-1)/chunk; got != want {
					t.Fatalf("chunk rows = %d; want %d", got, want)
				}
				if got := readAll(t, s, m.Digest); !bytes.Equal(got, content) {
					t.Fatalf("content = %x; want %x", got, content)
				}

				r, info, err := s.Open(t.Context(), m.Digest)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if n, err := info.Size(t.Context()); err != nil || n != int64(size) {
					t.Fatalf("Info size = %d, %v", n, err)
				}
				// Reads of every length, and seeks from start, current and end.
				if err := iotest.TestReader(r, content); err != nil {
					t.Fatal(err)
				}
				for off := range size + 1 {
					for whence, from := range map[int]int{io.SeekStart: 0, io.SeekCurrent: -1, io.SeekEnd: size} {
						if whence == io.SeekCurrent {
							at, err := r.Seek(int64(size/2), io.SeekStart)
							if err != nil || at != int64(size/2) {
								t.Fatalf("seek to middle = %d, %v", at, err)
							}
							from = size / 2
						}
						at, err := r.Seek(int64(off-from), whence)
						if err != nil || at != int64(off) {
							t.Fatalf("seek %d from %d = %d, %v", off-from, whence, at, err)
						}
						rest, err := io.ReadAll(r)
						if err != nil || !bytes.Equal(rest, content[off:]) {
							t.Fatalf("read from %d (whence %d) = %x, %v; want %x", off, whence, rest, err, content[off:])
						}
					}
				}
				if at, err := r.Seek(int64(size+3), io.SeekStart); err != nil || at != int64(size+3) {
					t.Fatalf("seek past the end = %d, %v", at, err)
				}
				if n, err := r.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatalf("read past the end = %d, %v", n, err)
				}
				if _, err := r.Seek(-1, io.SeekStart); err == nil {
					t.Fatal("seek before the start succeeded")
				}
				if err := r.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Read(make([]byte, 1)); err == nil {
					t.Fatal("read after close succeeded")
				}
			})
		}
	})
}

func TestMaxBlobSize(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: 4, MaxBlobSize: 10})
		s := p.Use("a")
		if _, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(randomBytes(t, 10))); err != nil {
			t.Fatalf("at the limit: %v", err)
		}
		over := randomBytes(t, 11)
		if _, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(over)); !errors.Is(err, flob.ErrBlobTooLarge) {
			t.Fatalf("over the limit = %v", err)
		}
		if _, err := s.Add(t.Context(), flob.Meta{Digest: flob.DigestFromBytes(over)}, bytes.NewReader(over)); !errors.Is(err, flob.ErrBlobTooLarge) {
			t.Fatalf("over the limit with a digest = %v", err)
		}

		unlimited := b.stores(t, flob.SqlConfig{ChunkSize: 4, MaxBlobSize: -1}).Use("a")
		large := randomBytes(t, 1000)
		m, err := unlimited.Add(t.Context(), flob.Meta{}, bytes.NewReader(large))
		if err != nil {
			t.Fatalf("no limit: %v", err)
		}
		if got := readAll(t, unlimited, m.Digest); !bytes.Equal(got, large) {
			t.Fatal("content differs")
		}
	})
}

func TestFailedAddLeavesNoRows(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: 4, MaxBlobSize: 10})
		s := p.Use("a")
		content := randomBytes(t, 9)
		if _, err := s.Add(t.Context(), flob.Meta{Digest: flob.DigestFromBytes([]byte("other"))}, bytes.NewReader(content)); !errors.Is(err, flob.ErrDigestMismatch) {
			t.Fatalf("mismatch = %v", err)
		}
		if _, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(randomBytes(t, 30))); !errors.Is(err, flob.ErrBlobTooLarge) {
			t.Fatalf("over the limit = %v", err)
		}
		if _, err := s.Add(t.Context(), flob.Meta{}, iotest.TimeoutReader(bytes.NewReader(content))); err == nil {
			t.Fatal("a failed read succeeded")
		}
		for _, table := range []string{"blob", "chunk", "ref"} {
			if n := p.count(t, table, ""); n != 0 {
				t.Errorf("%s rows = %d", table, n)
			}
		}
	})
}

func TestConcurrentAddsShareOneBlob(t *testing.T) {
	const n = 16
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: 16})
		content := randomBytes(t, 100)
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() {
				_, errs[i] = p.Use(fmt.Sprint("ns-", i)).Add(t.Context(), flob.Meta{}, bytes.NewReader(content))
			})
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("Add %d: %v", i, err)
			}
		}
		if got := p.count(t, "blob", ""); got != 1 {
			t.Errorf("blob rows = %d", got)
		}
		if got := p.count(t, "blob", "digest IS NOT NULL"); got != 1 {
			t.Errorf("published blob rows = %d", got)
		}
		if got := p.count(t, "ref", ""); got != n {
			t.Errorf("ref rows = %d", got)
		}
		if got := p.count(t, "chunk", ""); got != 7 {
			t.Errorf("chunk rows = %d", got)
		}
		for i := range n {
			if got := readAll(t, p.Use(fmt.Sprint("ns-", i)), flob.DigestFromBytes(content)); !bytes.Equal(got, content) {
				t.Fatalf("ns-%d reads other bytes", i)
			}
		}
	})
}

// TestAddReclaimRace adds, reads and erases one blob over and over in several
// namespaces, with pauses that leave it unreferenced for longer than the
// grace, while reclaims run beside them: an Add finds the blob just as a
// reclaim would take it, and no reference may ever be left without its bytes.
func TestAddReclaimRace(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: 16})
		content := randomBytes(t, 50)
		d := flob.DigestFromBytes(content)
		rounds := 30
		if testing.Short() {
			rounds = 12
		}

		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		done := make(chan struct{})
		var reclaimed int
		var reclaimErr error
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				n, err := p.Reclaim(ctx, 30*time.Millisecond)
				if err != nil {
					if ctx.Err() == nil {
						reclaimErr = err
					}
					return
				}
				reclaimed += n
			}
		}()

		var wg sync.WaitGroup
		var mu sync.Mutex
		added, failed := 0, 0
		for w := range 4 {
			wg.Go(func() {
				s := p.Use(fmt.Sprint("w-", w))
				for range rounds {
					time.Sleep(mrand.N(45 * time.Millisecond))
					if _, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(content)); err != nil {
						// An Add slower than the grace, which a loaded machine
						// makes some, may lose what it staged: it fails, and
						// nothing is referenced.
						mu.Lock()
						failed++
						if failed < 3 {
							t.Logf("Add: %v", err)
						}
						mu.Unlock()
						continue
					}
					mu.Lock()
					added++
					mu.Unlock()
					if got, err := read(t.Context(), s, d); err != nil || !bytes.Equal(got, content) {
						t.Errorf("w-%d reads %d bytes, %v", w, len(got), err)
					}
					if err := s.Erase(t.Context(), d); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		stop()
		<-done
		if reclaimErr != nil {
			t.Fatal(reclaimErr)
		}
		t.Logf("%d Adds, %d failed, %d blobs reclaimed", added, failed, reclaimed)
		if added == 0 {
			t.Fatal("no Add succeeded")
		}
		if n := p.count(t, "ref", "NOT EXISTS (SELECT 1 FROM {p}blob b WHERE b.id = {p}ref.blob_id)"); n != 0 {
			t.Fatalf("%d references without a blob", n)
		}
	})
}

func TestReclaimTakesOldStagedLeftovers(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{})
		now := time.Now()
		p.exec(t, "INSERT INTO {p}blob (id, digest, size, chunk_size, touched) VALUES (?, NULL, 0, 4, ?)", "old", now.Add(-time.Hour).UnixNano())
		p.exec(t, "INSERT INTO {p}chunk (blob_id, seq, data) VALUES (?, 0, ?)", "old", []byte("left"))
		p.exec(t, "INSERT INTO {p}blob (id, digest, size, chunk_size, touched) VALUES (?, NULL, 0, 4, ?)", "young", now.UnixNano())
		p.exec(t, "INSERT INTO {p}chunk (blob_id, seq, data) VALUES (?, 0, ?)", "young", []byte("kept"))

		n, err := p.Reclaim(t.Context(), 10*time.Minute)
		if err != nil || n != 1 {
			t.Fatalf("Reclaim = %d, %v", n, err)
		}
		if p.count(t, "blob", "id = 'old'") != 0 || p.count(t, "chunk", "blob_id = 'old'") != 0 {
			t.Fatal("the old leftover is still there")
		}
		if p.count(t, "blob", "id = 'young'") != 1 || p.count(t, "chunk", "blob_id = 'young'") != 1 {
			t.Fatal("the young leftover was taken")
		}
	})
}

func TestReclaimAfterTheLastErase(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: 4})
		s, other := p.Use("a"), p.Use("b")
		content := []byte("erased bytes")
		m, err := s.Add(t.Context(), flob.Meta{}, bytes.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Add(t.Context(), flob.Meta{}, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		kept, err := s.Add(t.Context(), flob.Meta{}, strings.NewReader("still referenced"))
		if err != nil {
			t.Fatal(err)
		}
		blob := "blob_id = (SELECT id FROM {p}blob WHERE digest = '" + string(m.Digest) + "')"
		if n := p.count(t, "chunk", blob); n != 3 {
			t.Fatalf("chunk rows = %d", n)
		}

		r, _, err := s.Open(t.Context(), m.Digest)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := io.ReadFull(r, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}

		if err := s.Erase(t.Context(), m.Digest); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if n, err := p.Reclaim(t.Context(), 20*time.Millisecond); err != nil || n != 0 {
			t.Fatalf("Reclaim with a reference left = %d, %v", n, err)
		}
		// The blob is old by now: only the last erase's touch keeps it from a
		// reclaim within the grace.
		p.exec(t, "UPDATE {p}blob SET touched = 0 WHERE digest = ?", string(m.Digest))
		if err := other.Erase(t.Context(), m.Digest); err != nil {
			t.Fatal(err)
		}
		if n := p.count(t, "blob", "digest = '"+string(m.Digest)+"' AND touched > 0"); n != 1 {
			t.Fatalf("blob rows touched by the last erase = %d", n)
		}
		// Erase touched the blob: a reclaim within the grace leaves it.
		if n, err := p.Reclaim(t.Context(), time.Hour); err != nil || n != 0 {
			t.Fatalf("Reclaim within the grace = %d, %v", n, err)
		}
		if n := p.count(t, "chunk", blob); n != 3 {
			t.Fatalf("chunk rows within the grace = %d", n)
		}
		time.Sleep(50 * time.Millisecond)
		if n, err := p.Reclaim(t.Context(), 20*time.Millisecond); err != nil || n != 1 {
			t.Fatalf("Reclaim after the grace = %d, %v", n, err)
		}
		// What is left is the chunks of "still referenced".
		if n := p.count(t, "chunk", ""); n != 4 {
			t.Fatalf("chunk rows after the grace = %d", n)
		}
		if n := p.count(t, "blob", "digest = '"+string(m.Digest)+"'"); n != 0 {
			t.Fatalf("blob rows after the grace = %d", n)
		}

		// The reader that had the first chunk does not take what is gone for
		// the end of the blob.
		if _, err := io.ReadAll(r); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("read of reclaimed chunks = %v", err)
		}
		if got := readAll(t, s, kept.Digest); string(got) != "still referenced" {
			t.Fatalf("referenced blob = %q", got)
		}
	})
}

func TestLinkAcrossPools(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		one := b.stores(t, flob.SqlConfig{})
		same, err := flob.NewSqlStores(flob.SqlConfig{DB: one.db, Dialect: b.dialect, TablePrefix: one.prefix})
		if err != nil {
			t.Fatal(err)
		}
		m, err := one.Use("a").Add(t.Context(), flob.Meta{Labels: flob.Labels{"Owner": {"a"}}}, strings.NewReader("linked"))
		if err != nil {
			t.Fatal(err)
		}
		linker, _ := flob.AsLinker(same.Use("b"))
		linked, err := linker.Link(t.Context(), m.Digest, one.Use("a"))
		if err != nil {
			t.Fatalf("Link over one database: %v", err)
		}
		if linked.Size != 6 || linked.Labels.Get("Owner") != "a" {
			t.Fatalf("Link = %#v", linked)
		}
		if got := readAll(t, one.Use("b"), m.Digest); string(got) != "linked" {
			t.Fatalf("linked content = %q", got)
		}

		other := b.stores(t, flob.SqlConfig{DB: b.openOther(t), TablePrefix: one.prefix})
		linker, _ = flob.AsLinker(other.Use("c"))
		if _, err := linker.Link(t.Context(), m.Digest, one.Use("a")); !errors.Is(err, flob.ErrIncompatibleStore) {
			t.Fatalf("Link over two databases = %v", err)
		}
	})
}

func TestInitTwice(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{})
		m, err := p.Use("a").Add(t.Context(), flob.Meta{}, strings.NewReader("kept"))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Init(t.Context()); err != nil {
			t.Fatalf("second Init: %v", err)
		}
		if got := readAll(t, p.Use("a"), m.Digest); string(got) != "kept" {
			t.Fatalf("content after a second Init = %q", got)
		}
		if n := p.count(t, "meta", "k = 'schema' AND v = '1'"); n != 1 {
			t.Fatalf("schema rows = %d", n)
		}

		// Several at once, on tables that are not there yet.
		fresh := b.stores(t, flob.SqlConfig{DB: p.db, TablePrefix: "fresh_" + p.prefix})
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Go(func() {
				s, err := flob.NewSqlStores(flob.SqlConfig{DB: p.db, Dialect: b.dialect, TablePrefix: "racing_" + p.prefix})
				if err == nil {
					err = s.Init(t.Context())
				}
				errs[i] = err
			})
		}
		wg.Wait()
		_ = b.stores(t, flob.SqlConfig{DB: p.db, TablePrefix: "racing_" + p.prefix}) // drops them after
		for i, err := range errs {
			if err != nil {
				t.Errorf("Init %d: %v", i, err)
			}
		}
		if _, err := fresh.Use("a").Add(t.Context(), flob.Meta{}, strings.NewReader("fresh")); err != nil {
			t.Fatal(err)
		}

		p.exec(t, "UPDATE {p}meta SET v = '2' WHERE k = 'schema'")
		if err := p.Init(t.Context()); err == nil {
			t.Fatal("Init took a schema it does not know")
		}
	})
}

func TestPrefixesKeepApart(t *testing.T) {
	forEach(t, func(t *testing.T, b backend) {
		a := b.stores(t, flob.SqlConfig{})
		other := b.stores(t, flob.SqlConfig{DB: a.db, TablePrefix: "other_" + a.prefix})
		m, err := a.Use("ns").Add(t.Context(), flob.Meta{}, strings.NewReader("only in a"))
		if err != nil {
			t.Fatal(err)
		}
		erased, err := a.Use("ns").Add(t.Context(), flob.Meta{}, strings.NewReader("erased in a"))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Use("ns").Erase(t.Context(), erased.Digest); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Use("ns").Stat(t.Context(), m.Digest); !errors.Is(err, flob.ErrNotExist) {
			t.Fatalf("Stat in the other = %v", err)
		}
		for id, err := range other.Namespaces(t.Context()) {
			t.Fatalf("the other has namespace %q, %v", id, err)
		}
		linker, _ := flob.AsLinker(other.Use("ns"))
		if _, err := linker.Link(t.Context(), m.Digest, a.Use("ns")); !errors.Is(err, flob.ErrIncompatibleStore) {
			t.Fatalf("Link across prefixes = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
		if n, err := other.Reclaim(t.Context(), time.Millisecond); err != nil || n != 0 {
			t.Fatalf("the other reclaimed %d, %v", n, err)
		}
		if n, err := a.Reclaim(t.Context(), time.Millisecond); err != nil || n != 1 {
			t.Fatalf("a reclaimed %d, %v", n, err)
		}
		if got := readAll(t, a.Use("ns"), m.Digest); string(got) != "only in a" {
			t.Fatalf("content = %q", got)
		}
	})
}

// pausingReader hands out its content, but stops once it has given after
// bytes, until it is let go on.
type pausingReader struct {
	content []byte
	after   int
	paused  chan struct{} // closed when it stops
	resume  chan struct{} // closed to let it go on

	mu    sync.Mutex
	given int
}

func (r *pausingReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	given := r.given
	r.mu.Unlock()
	if given == r.after {
		close(r.paused)
		<-r.resume
	}
	if given >= len(r.content) {
		return 0, io.EOF
	}
	end := len(r.content)
	if given < r.after {
		end = r.after
	}
	n := copy(p, r.content[given:end])
	r.mu.Lock()
	r.given += n
	r.mu.Unlock()
	return n, nil
}

func (r *pausingReader) read() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.given
}

// TestStagedBlobReclaimedMidUpload reclaims an Add's staged blob while it
// waits on its reader after the first chunk: the Add stops at its next chunk,
// without reading the rest, and leaves no chunk rows.
func TestStagedBlobReclaimedMidUpload(t *testing.T) {
	const chunk = 8
	forEach(t, func(t *testing.T, b backend) {
		p := b.stores(t, flob.SqlConfig{ChunkSize: chunk})
		r := &pausingReader{
			content: randomBytes(t, 6*chunk),
			after:   chunk,
			paused:  make(chan struct{}),
			resume:  make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, err := p.Use("a").Add(t.Context(), flob.Meta{}, r)
			done <- err
		}()

		select {
		case <-r.paused:
		case err := <-done:
			t.Fatalf("Add ended before its reader paused: %v", err)
		}
		var id string
		q := b.bind(strings.ReplaceAll("SELECT id FROM {p}blob WHERE digest IS NULL", "{p}", p.prefix))
		if err := p.db.QueryRowContext(t.Context(), q).Scan(&id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if n, err := p.Reclaim(t.Context(), time.Millisecond); err != nil || n != 1 {
			t.Fatalf("Reclaim = %d, %v", n, err)
		}
		close(r.resume)

		err := <-done
		if err == nil || !strings.Contains(err.Error(), "reclaimed") {
			t.Fatalf("Add = %v; want the staged blob reclaimed", err)
		}
		// The first chunk, and the one it was writing when it found out.
		if got := r.read(); got != 2*chunk {
			t.Errorf("reader gave %d bytes; want %d", got, 2*chunk)
		}
		if n := p.count(t, "chunk", "blob_id = ?", id); n != 0 {
			t.Errorf("%d chunk rows left", n)
		}
		if n := p.count(t, "blob", ""); n != 0 {
			t.Errorf("%d blob rows left", n)
		}
	})
}
