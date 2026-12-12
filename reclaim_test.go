package flob

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func read(t *testing.T, s Store, d Digest) []byte {
	t.Helper()

	r, _, err := s.Open(context.Background(), d)
	if err != nil {
		t.Fatalf("open %s: %v", d, err)
	}
	defer r.Close()

	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s: %v", d, err)
	}
	return b
}

func TestReclaimRefusesNoGrace(t *testing.T) {
	ctx := context.Background()
	s3, _ := newMockS3Stores(t)
	for name, r := range map[string]Reclaimer{
		"mem": NewMemStores(),
		"os":  NewOsStores(t.TempDir()),
		"s3":  s3,
	} {
		if _, err := r.Reclaim(ctx, 0); !errors.Is(err, errNoGrace) {
			t.Errorf("%s: a grace of nothing: %v", name, err)
		}
	}
}

// TestS3ReclaimPutsAsideAndThenRemoves is the case flob#47 is about: an erased
// blob's bytes stayed in the bucket for as long as the bucket did.
func TestS3ReclaimPutsAsideAndThenRemoves(t *testing.T) {
	ctx := context.Background()
	stores, mock := newMockS3Stores(t)

	data := []byte("what an erasure has to make go")
	m, err := stores.Use("a").Add(ctx, Meta{}, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Use("a").Erase(ctx, m.Digest); err != nil {
		t.Fatal(err)
	}

	blob, trash := stores.blobKey(m.Digest), stores.trashKey(m.Digest)
	if !mock.has(blob) {
		t.Fatal("Erase took the bytes inline, so this proves nothing")
	}

	// Not yet as old as the grace: it may be a slow Add's.
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 || !mock.has(blob) {
		t.Fatalf("a blob younger than the grace was taken: %d, %v", n, err)
	}

	mock.age(blob, 2*time.Hour)
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("first sweep: %d, %v", n, err)
	}
	if mock.has(blob) || !mock.has(trash) {
		t.Fatal("the first sweep did not put the blob aside")
	}

	// Aside for less than the grace: still there.
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 || !mock.has(trash) {
		t.Fatalf("what was put aside went before the grace: %d, %v", n, err)
	}

	mock.age(trash, 2*time.Hour)
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("second sweep: %d, %v", n, err)
	}
	if mock.has(blob) || mock.has(trash) {
		t.Fatal("a copy of the bytes is still in the bucket")
	}
}

// TestS3ReclaimKeepsWhatARacingAddReferenced is the race that kept Erase from
// deleting inline: an Add finds the blob, skips its upload, and writes its
// reference after the sweep has listed the references.
func TestS3ReclaimKeepsWhatARacingAddReferenced(t *testing.T) {
	ctx := context.Background()
	stores, mock := newMockS3Stores(t)

	data := []byte("found by an Add that skipped its upload")
	m, err := stores.Use("a").Add(ctx, Meta{}, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Use("a").Erase(ctx, m.Digest); err != nil {
		t.Fatal(err)
	}

	blob, trash := stores.blobKey(m.Digest), stores.trashKey(m.Digest)
	mock.age(blob, 2*time.Hour)
	if _, err := stores.Reclaim(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}

	// The reference the racing Add writes after the sweep listed them.
	if err := stores.putRef(ctx, m.Digest, "b", nil, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if got := read(t, stores.Use("b"), m.Digest); !bytes.Equal(got, data) {
		t.Fatalf("a committed reference read %q while its blob was aside", got)
	}

	if p, ok := AsPresigner(stores.Use("b")); ok {
		loc, _, err := p.PresignOpen(ctx, m.Digest, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(loc, "/trash/") {
			t.Fatalf("a presigned URL for a blob put aside points at %s", loc)
		}
	}

	mock.age(trash, 2*time.Hour)
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("a referenced blob was reclaimed: %d, %v", n, err)
	}
	if !mock.has(blob) || mock.has(trash) {
		t.Fatal("the referenced blob was not put back")
	}
	if got := read(t, stores.Use("b"), m.Digest); !bytes.Equal(got, data) {
		t.Fatalf("read %q after it was put back", got)
	}
}

// TestS3ReclaimLeavesReferencedBlobs.
func TestS3ReclaimLeavesReferencedBlobs(t *testing.T) {
	ctx := context.Background()
	stores, mock := newMockS3Stores(t)

	m, err := stores.Use("a").Add(ctx, Meta{}, strings.NewReader("still wanted"))
	if err != nil {
		t.Fatal(err)
	}
	mock.age(stores.blobKey(m.Digest), 2*time.Hour)

	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("%d, %v", n, err)
	}
	if !mock.has(stores.blobKey(m.Digest)) {
		t.Fatal("a referenced blob was put aside")
	}
}

// TestS3ReclaimCopiesALargeBlobInParts.
func TestS3ReclaimCopiesALargeBlobInParts(t *testing.T) {
	ctx := context.Background()
	stores, mock := newMockS3Stores(t)

	limit, part := s3CopyLimit, s3CopyPart
	s3CopyLimit, s3CopyPart = 6<<20, 5<<20
	t.Cleanup(func() { s3CopyLimit, s3CopyPart = limit, part })

	data := bytes.Repeat([]byte("0123456789abcdef"), (11<<20)/16)
	m, err := stores.Use("a").Add(ctx, Meta{}, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Use("a").Erase(ctx, m.Digest); err != nil {
		t.Fatal(err)
	}

	mock.age(stores.blobKey(m.Digest), 2*time.Hour)
	if _, err := stores.Reclaim(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := stores.putRef(ctx, m.Digest, "b", nil, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if got := read(t, stores.Use("b"), m.Digest); !bytes.Equal(got, data) {
		t.Fatal("a blob copied aside in parts does not read back whole")
	}
}

// TestOsReclaimTakesOnlyOrphans.
func TestOsReclaimTakesOnlyOrphans(t *testing.T) {
	if !nlinkKnown {
		t.Skip("link counts are not read on this platform")
	}

	ctx := context.Background()
	stores := NewOsStores(t.TempDir())
	s := stores.Use("a").(OsStore)

	orphan, err := s.Add(ctx, Meta{}, strings.NewReader("left behind by a crash"))
	if err != nil {
		t.Fatal(err)
	}
	kept, err := s.Add(ctx, Meta{}, strings.NewReader("still in a store"))
	if err != nil {
		t.Fatal(err)
	}

	// What a crash between an Erase and its cleanup leaves: the entry gone,
	// the shared link not.
	if err := os.RemoveAll(s.pathToRepo(orphan.Digest)); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-2 * time.Hour)
	for _, d := range []Digest{orphan.Digest, kept.Digest} {
		if err := os.Chtimes(s.pathToBlob(d), old, old); err != nil {
			t.Fatal(err)
		}
	}

	n, err := stores.Reclaim(ctx, time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("%d, %v", n, err)
	}
	if _, err := os.Stat(s.pathToBlob(orphan.Digest)); !os.IsNotExist(err) {
		t.Fatal("the orphan is still there")
	}
	if got := read(t, s, kept.Digest); string(got) != "still in a store" {
		t.Fatalf("a blob a store holds read %q", got)
	}

	t.Run("and leaves one younger than the grace", func(t *testing.T) {
		young, err := s.Add(ctx, Meta{}, strings.NewReader("just written"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(s.pathToRepo(young.Digest)); err != nil {
			t.Fatal(err)
		}

		if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 {
			t.Fatalf("%d, %v", n, err)
		}
		if _, err := os.Stat(s.pathToBlob(young.Digest)); err != nil {
			t.Fatal("a blob younger than the grace was taken")
		}
	})
}

// TestOsReclaimKilledAddProcessHelper is the writer TestOsReclaimTakesWhatAKilledAddLeft
// kills: it adds a blob and stops for good once the blob is linked into share/.
func TestOsReclaimKilledAddProcessHelper(t *testing.T) {
	root := os.Getenv("FLOB_RECLAIM_KILLED_ADD_ROOT")
	if root == "" {
		return
	}
	osHook = func(point string) {
		if point == "share" {
			fmt.Println("linked")
			time.Sleep(time.Hour)
		}
	}
	NewOsStores(root).Use("a").Add(context.Background(), Meta{}, strings.NewReader(osKilledAddContent))
	t.Fatal("the Add went on")
}

const osKilledAddContent = "added by a writer killed after linking it into share/"

// TestOsReclaimTakesWhatAKilledAddLeft is flob#64: a writer killed after
// linking its staged blob into share/ leaves the staged link in stage/, which
// kept the blob's link count at 2, and Reclaim never took it.
func TestOsReclaimTakesWhatAKilledAddLeft(t *testing.T) {
	if !nlinkKnown {
		t.Skip("link counts are not read on this platform")
	}
	ctx := context.Background()
	root := t.TempDir()
	stores := NewOsStores(root)
	s := stores.Use("a").(OsStore)

	command := exec.Command(os.Args[0], "-test.run=^TestOsReclaimKilledAddProcessHelper$")
	command.Env = append(os.Environ(), "FLOB_RECLAIM_KILLED_ADD_ROOT="+root)
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { command.Process.Kill(); command.Wait() }()
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "linked\n" {
		t.Fatalf("helper = %q, %v", line, err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	command.Wait()

	d := DigestFromBytes([]byte(osKilledAddContent))
	pd := s.pathToBlob(d)
	if n, err := nlink(pd); err != nil || n != 2 {
		t.Fatalf("share/ link count after the kill = %d, %v; want 2", n, err)
	}
	if _, err := s.Stat(ctx, d); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Stat = %v; the Add was not to finish", err)
	}
	stage := filepath.Join(root, "stage")
	left, err := os.ReadDir(stage)
	if err != nil || len(left) == 0 {
		t.Fatalf("stage/ = %v, %v; want what the writer left", left, err)
	}

	// Younger than the grace, it may be an Add still running.
	if n, err := stores.Reclaim(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("Reclaim = %d, %v", n, err)
	}
	if _, err := os.Stat(pd); err != nil {
		t.Fatalf("a blob younger than the grace was taken: %v", err)
	}

	old := time.Now().Add(-2 * time.Hour)
	age := func(p string) {
		t.Helper()
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range left {
		p := filepath.Join(stage, e.Name())
		if e.IsDir() {
			inner, err := os.ReadDir(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range inner {
				age(filepath.Join(p, f.Name()))
			}
		}
		age(p)
	}

	// What is left alone: a staged directory whose own time is old but
	// whose file is being written, a file just written, and uploads/.
	writing := filepath.Join(stage, "writing")
	if err := os.Mkdir(writing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(writing, "blob"), []byte("still being copied"), 0o644); err != nil {
		t.Fatal(err)
	}
	age(writing)
	young := filepath.Join(stage, "young")
	if err := os.WriteFile(young, []byte("just written"), 0o644); err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(root, "uploads", "old")
	if err := os.MkdirAll(uploads, 0o700); err != nil {
		t.Fatal(err)
	}
	age(uploads)

	n, err := stores.Reclaim(ctx, time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("Reclaim past the grace = %d, %v; want 1", n, err)
	}
	if _, err := os.Stat(pd); !os.IsNotExist(err) {
		t.Fatalf("the blob the killed Add left is still in share/: %v", err)
	}
	for _, e := range left {
		if _, err := os.Lstat(filepath.Join(stage, e.Name())); !os.IsNotExist(err) {
			t.Errorf("stage/%s is still there: %v", e.Name(), err)
		}
	}
	for _, p := range []string{writing, young, uploads} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was taken: %v", p, err)
		}
	}

	// The digest can be added again, and is stored once.
	if _, err := s.Add(ctx, Meta{}, strings.NewReader(osKilledAddContent)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, d); string(got) != osKilledAddContent {
		t.Fatalf("read %q", got)
	}
}
