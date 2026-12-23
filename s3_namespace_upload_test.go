package flob

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
)

// requestLog records the requests a pool sends to the bucket, each as its kind
// and the part of the bucket it is for: "HEAD refs", "COPY blob", "LIST up".
type requestLog struct {
	mu   sync.Mutex
	base http.RoundTripper
	sent []string
}

func (l *requestLog) RoundTrip(r *http.Request) (*http.Response, error) {
	kind := r.Method
	switch {
	case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
		kind = "COPY"
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		kind = "LIST"
	}
	// Path-style: /<bucket>/<part>/...
	part := ""
	if parts := strings.SplitN(strings.TrimPrefix(r.URL.Opaque, "/"), "/", 3); len(parts) > 1 {
		part = parts[1]
	}
	if kind == "LIST" {
		part, _, _ = strings.Cut(r.URL.Query().Get("prefix"), "/")
	}
	l.mu.Lock()
	l.sent = append(l.sent, kind+" "+part)
	l.mu.Unlock()
	return l.base.RoundTrip(r)
}

// take answers what has been sent since the last take.
func (l *requestLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	sent := l.sent
	l.sent = nil
	return sent
}

// count is how many of each kind sent holds.
func countKinds(sent []string) map[string]int {
	n := map[string]int{}
	for _, s := range sent {
		kind, _, _ := strings.Cut(s, " ")
		n[kind]++
	}
	return n
}

// logRequests makes e's pool send its requests through a log; the client that
// uploads is left as it is.
func (e presignAddEnv) logRequests() *requestLog {
	l := &requestLog{base: e.client.Transport}
	e.stores.cl = &http.Client{Transport: l}
	return l
}

func TestS3NamespaceUpload(t *testing.T) {
	const content = "uploaded by a client for its own namespace"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))
	blob := "blob/sha256/" + d.Encoded()
	upload := func(ns string) string { return "up/" + ns + "/sha256/" + d.Encoded() }

	presign := func(t *testing.T, e presignAddEnv, ns string) PresignedUpload {
		t.Helper()
		u, ok := AsNamespaceUploader(e.stores.Use(ns))
		if !ok {
			t.Fatal("an S3 store is a NamespaceUploader")
		}
		up, err := u.PresignUpload(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatalf("presign upload: %v", err)
		}
		if up.Pooled || up.Method != http.MethodPut || up.URL == "" {
			t.Fatalf("upload = %+v; want a PUT URL", up)
		}
		return up
	}
	put := func(t *testing.T, e presignAddEnv, ns string) {
		t.Helper()
		if status := e.send(t, presign(t, e, ns), nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d; want 200", status)
		}
	}
	take := func(t *testing.T, e presignAddEnv, ns string, m Meta) (Meta, error) {
		t.Helper()
		u, _ := AsNamespaceUploader(e.stores.Use(ns))
		return u.TakeUpload(t.Context(), m)
	}
	readsAs := func(t *testing.T, e presignAddEnv, ns string) {
		t.Helper()
		if got := string(read(t, e.stores.Use(ns), d)); got != content {
			t.Fatalf("%s reads %q", ns, got)
		}
	}

	t.Run("the upload is signed over its checksum and length, to the namespace's key", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, nil)
		up := presign(t, e, "ns")
		u, err := url.Parse(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := u.Query().Get("X-Amz-SignedHeaders"), "content-length;content-type;host;x-amz-checksum-sha256"; got != want {
			t.Fatalf("signed headers = %q; want %q", got, want)
		}
		sum := sha256.Sum256([]byte(content))
		if got := up.Header.Get("X-Amz-Checksum-Sha256"); got != base64.StdEncoding.EncodeToString(sum[:]) {
			t.Fatalf("checksum header = %q", got)
		}
		if got := up.Header.Get("Content-Length"); got != strconv.FormatInt(size, 10) {
			t.Fatalf("content-length header = %q", got)
		}
		if up.Header.Get("If-None-Match") != "" {
			t.Fatal("If-None-Match: a second upload of the same bytes would be refused")
		}
		if !strings.HasSuffix(u.Path, "/"+upload("ns")) {
			t.Fatalf("upload goes to %q; want %q", u.Path, upload("ns"))
		}
	})

	t.Run("taken, the namespace reads it and the pool holds one blob", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, nil)
		put(t, e, "ns")
		if !e.mock.has(upload("ns")) || e.mock.has(blob) || e.mock.countPrefix("refs/") != 0 {
			t.Fatal("want the upload, no blob and no reference")
		}
		if _, err := e.stores.Use("ns").Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
			t.Fatalf("stat before the take = %v; want ErrNotExist", err)
		}

		m, err := take(t, e, "ns", Meta{Digest: d, Size: size, Labels: Labels{"Owner": {"ns"}}})
		if err != nil {
			t.Fatalf("take: %v", err)
		}
		if m.Digest != d || m.Size != size || m.Labels["Owner"][0] != "ns" {
			t.Fatalf("take = %+v", m)
		}
		readsAs(t, e, "ns")
		info, err := e.stores.Use("ns").Stat(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		if labels, _ := info.Labels(t.Context()); labels["Owner"][0] != "ns" {
			t.Fatalf("labels = %v", labels)
		}
		if !e.mock.has(blob) || e.mock.has(upload("ns")) || e.mock.countPrefix("blob/") != 1 || e.mock.countPrefix("refs/") != 1 || e.mock.countPrefix("up/") != 0 {
			t.Fatal("want one blob, one reference and no upload")
		}
		loc, pm, err := e.stores.Use("ns").(Presigner).PresignOpen(t.Context(), d, time.Minute)
		if err != nil || pm.Size != size {
			t.Fatalf("presign open = %+v, %v", pm, err)
		}
		res, err := e.client.Get(loc)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || string(got) != content {
			t.Fatalf("presigned GET = %d %q", res.StatusCode, got)
		}
	})

	t.Run("a namespace that knows only the digest gets what an unknown digest gets", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "a")
		if _, err := take(t, e, "a", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		// And one more upload of a's that is not taken yet.
		const pending = "uploaded by a, not yet taken"
		pd := DigestFromBytes([]byte(pending))
		pu, err := e.stores.Use("a").(NamespaceUploader).PresignUpload(t.Context(), pd, int64(len(pending)), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status := e.send(t, pu, nil, pending); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		unknown := DigestFromBytes([]byte("nobody has uploaded this"))
		log := e.logRequests()
		b := e.stores.Use("b").(NamespaceUploader)
		before := e.mock.count()

		answer := func(d Digest) (string, []string) {
			up, err := b.PresignUpload(t.Context(), d, size, time.Minute)
			if err != nil {
				t.Fatalf("presign upload: %v", err)
			}
			u := must(url.Parse(up.URL))
			q := u.Query()
			shape := fmt.Sprintf("%s %v %s %s", up.Method, up.Pooled, q.Get("X-Amz-SignedHeaders"), strings.Replace(u.Path, d.Encoded(), "<hex>", 1))
			_, err = b.TakeUpload(t.Context(), Meta{Digest: d})
			if !errors.Is(err, ErrNotExist) {
				t.Fatalf("take of %s = %v; want ErrNotExist", d, err)
			}
			return shape + " " + err.Error(), log.take()
		}
		shapeUnknown, sentUnknown := answer(unknown)
		for name, d := range map[string]Digest{"taken by a": d, "uploaded by a": pd} {
			shape, sent := answer(d)
			if shape != shapeUnknown || !slices.Equal(sent, sentUnknown) {
				t.Fatalf("%s: answered %q after %v; an unknown digest %q after %v", name, shape, sent, shapeUnknown, sentUnknown)
			}
		}
		if want := []string{"HEAD refs", "HEAD up"}; !slices.Equal(sentUnknown, want) {
			t.Fatalf("sent %v; want %v", sentUnknown, want)
		}
		if e.mock.count() != before || e.mock.countPrefix("refs/b/") != 0 {
			t.Fatal("b's attempts changed the bucket")
		}
		if !e.mock.has("up/a/sha256/" + pd.Encoded()) {
			t.Fatal("a's upload is gone")
		}
		// LinkPool, which b's host no longer calls, is as it was.
		if _, err := e.stores.Use("b").(PoolLinker).LinkPool(t.Context(), Meta{Digest: d}); err != nil {
			t.Fatalf("link pool: %v", err)
		}
	})

	t.Run("a size that is not the upload's adds nothing; zero is its size", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "ns")
		for _, wrong := range []int64{size - 1, size + 1} {
			if _, err := take(t, e, "ns", Meta{Digest: d, Size: wrong}); !errors.Is(err, ErrDigestMismatch) {
				t.Fatalf("take with size %d = %v; want ErrDigestMismatch", wrong, err)
			}
		}
		if e.mock.has(blob) || e.mock.countPrefix("refs/") != 0 || !e.mock.has(upload("ns")) {
			t.Fatal("a mismatched take changed the bucket")
		}
		m, err := take(t, e, "ns", Meta{Digest: d})
		if err != nil || m.Size != size {
			t.Fatalf("take with no size = %+v, %v", m, err)
		}
	})

	t.Run("two namespaces that upload the same bytes share one blob", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "a")
		put(t, e, "b")
		log := e.logRequests()
		if _, err := take(t, e, "a", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		if got := countKinds(log.take())["COPY"]; got != 1 {
			t.Fatalf("first take copied %d times", got)
		}
		if _, err := take(t, e, "b", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		if got := countKinds(log.take())["COPY"]; got != 0 {
			t.Fatal("the second take copied a blob the pool had")
		}
		readsAs(t, e, "a")
		readsAs(t, e, "b")
		if e.mock.countPrefix("blob/") != 1 || e.mock.countPrefix("refs/") != 2 || e.mock.countPrefix("up/") != 0 {
			t.Fatal("want one blob, two references and no upload")
		}
	})

	t.Run("the same bytes uploaded twice are harmless", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		up := presign(t, e, "ns")
		for range 2 {
			if status := e.send(t, up, nil, content); status != http.StatusOK {
				t.Fatalf("PUT = %d; want 200", status)
			}
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("taken twice", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "ns")
		if _, err := take(t, e, "ns", Meta{Digest: d, Labels: Labels{"N": {"1"}}}); err != nil {
			t.Fatal(err)
		}
		// The upload went with the first.
		if _, err := take(t, e, "ns", Meta{Digest: d, Labels: Labels{"N": {"2"}}}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("second take = %v; want ErrNotExist", err)
		}
		// Referenced, no URL; an upload put there anyway is taken as a duplicate.
		if _, err := e.stores.Use("ns").(NamespaceUploader).PresignUpload(t.Context(), d, size, time.Minute); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("presign upload of a referenced blob = %v; want ErrAlreadyExists", err)
		}
		e.mock.mu.Lock()
		e.mock.objects[upload("ns")] = mockObject{data: []byte(content), modified: time.Now()}
		e.mock.mu.Unlock()
		m, err := take(t, e, "ns", Meta{Digest: d, Labels: Labels{"N": {"3"}}})
		if !errors.Is(err, ErrAlreadyExists) || m.Digest != d {
			t.Fatalf("take of a referenced blob = %+v, %v; want ErrAlreadyExists", m, err)
		}
		if e.mock.has(upload("ns")) {
			t.Fatal("the duplicate upload is left")
		}
		info, err := e.stores.Use("ns").Stat(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		if labels, _ := info.Labels(t.Context()); labels["N"][0] != "1" {
			t.Fatalf("labels = %v; want the first take's", labels)
		}
	})

	t.Run("takes at once", func(t *testing.T) {
		for _, ignores := range []bool{false, true} {
			t.Run(fmt.Sprintf("copy ignores If-None-Match %v", ignores), func(t *testing.T) {
				e := newPresignAddEnv(t, S3DirectAddAlways, nil)
				e.mock.copyIgnoresIfNoneMatch = ignores
				put(t, e, "ns")
				const n = 8
				errs := make(chan error, n)
				var start sync.WaitGroup
				start.Add(1)
				for range n {
					go func() {
						start.Wait()
						_, err := e.stores.Use("ns").(NamespaceUploader).TakeUpload(t.Context(), Meta{Digest: d})
						errs <- err
					}()
				}
				start.Done()
				took := 0
				for range n {
					switch err := <-errs; {
					case err == nil:
						took++
					case errors.Is(err, ErrAlreadyExists), errors.Is(err, ErrNotExist):
					default:
						t.Errorf("take: %v", err)
					}
				}
				if took != 1 {
					t.Fatalf("%d takes succeeded; want 1", took)
				}
				readsAs(t, e, "ns")
				if e.mock.countPrefix("blob/") != 1 || e.mock.countPrefix("refs/") != 1 || e.mock.countPrefix("up/") != 0 {
					t.Fatal("want one blob, one reference and no upload")
				}
			})
		}
	})

	t.Run("a take that copied and stopped", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "ns")
		e.mock.putHook = func(r *http.Request) int {
			if strings.Contains(r.URL.Path, "/refs/") {
				return http.StatusServiceUnavailable
			}
			return 0
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); err == nil {
			t.Fatal("take with the reference refused: want an error")
		}
		if !e.mock.has(blob) || !e.mock.has(upload("ns")) || e.mock.countPrefix("refs/") != 0 {
			t.Fatal("want the blob copied, the upload kept and no reference")
		}
		e.mock.putHook = nil
		log := e.logRequests()
		if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
			t.Fatalf("next take: %v", err)
		}
		if got := countKinds(log.take())["COPY"]; got != 0 {
			t.Fatal("the next take copied again")
		}
		readsAs(t, e, "ns")
		if e.mock.countPrefix("up/") != 0 {
			t.Fatal("the upload is left")
		}
	})

	t.Run("a take that referenced and did not delete the upload", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "ns")
		e.mock.deleteHook = func(r *http.Request) int { return http.StatusServiceUnavailable }
		if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
			t.Fatalf("take with the delete refused = %v; want success", err)
		}
		readsAs(t, e, "ns")
		if !e.mock.has(upload("ns")) {
			t.Fatal("the delete was refused, and the upload is gone")
		}
		e.mock.deleteHook = nil
		if _, err := take(t, e, "ns", Meta{Digest: d}); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("next take = %v; want ErrAlreadyExists", err)
		}
		if e.mock.has(upload("ns")) || e.mock.countPrefix("refs/") != 1 {
			t.Fatal("want the upload gone and one reference")
		}
	})

	t.Run("a blob in trash is copied back from the upload", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		if _, err := e.stores.Use("old").Add(t.Context(), Meta{}, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		if err := e.stores.Use("old").Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		const grace = time.Hour
		e.mock.age(blob, grace+time.Minute)
		if _, err := e.stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		trash := "trash/sha256/" + d.Encoded()
		if e.mock.has(blob) || !e.mock.has(trash) {
			t.Fatal("want the blob put aside")
		}
		put(t, e, "ns")
		if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		if !e.mock.has(blob) {
			t.Fatal("not copied to blob/")
		}
		e.mock.age(trash, grace+time.Minute)
		if n, err := e.stores.Reclaim(t.Context(), grace); err != nil || n != 0 {
			t.Fatalf("reclaim = %d, %v; want 0", n, err)
		}
		if e.mock.has(trash) || !e.mock.has(blob) {
			t.Fatal("want trash/ gone and blob/ kept")
		}
		readsAs(t, e, "ns")
	})

	t.Run("an upload no take took is reclaimed past the grace", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		put(t, e, "ns")
		const grace = time.Hour
		e.mock.age(upload("ns"), grace-time.Minute)
		if n, err := e.stores.Reclaim(t.Context(), grace); err != nil || n != 0 {
			t.Fatalf("reclaim = %d, %v", n, err)
		}
		if !e.mock.has(upload("ns")) {
			t.Fatal("reclaimed an upload within the grace")
		}
		e.mock.age(upload("ns"), 2*time.Minute)
		if n, err := e.stores.Reclaim(t.Context(), grace); err != nil || n != 0 {
			t.Fatalf("reclaim = %d, %v; want 0, as uploads are not counted", n, err)
		}
		if e.mock.has(upload("ns")) || e.mock.count() != 0 {
			t.Fatal("want nothing left")
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("take of a reclaimed upload = %v; want ErrNotExist", err)
		}
	})

	t.Run("erased, an upload no take took is gone with the reference", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		s := e.stores.Use("ns")
		up := presign(t, e, "ns")
		put(t, e, "other")

		// Never taken.
		e.send(t, up, nil, content)
		if err := s.Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("take after an erase = %v; want ErrNotExist", err)
		}

		// Taken, and sent again by the URL that has not expired.
		for range 2 {
			e.send(t, up, nil, content)
			if _, err := s.Stat(t.Context(), d); errors.Is(err, ErrNotExist) {
				if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if !e.mock.has(upload("ns")) || e.mock.countPrefix("refs/ns/") != 1 {
			t.Fatal("want the reference and an upload beside it")
		}
		if err := s.Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
			t.Fatalf("stat after an erase = %v; want ErrNotExist", err)
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("take after an erase = %v; want ErrNotExist", err)
		}
		if !e.mock.has(upload("other")) {
			t.Fatal("erased another namespace's upload")
		}
	})

	t.Run("an erase that could not remove one of them says so and removes the other", func(t *testing.T) {
		for _, part := range []string{"/up/", "/refs/"} {
			e := newPresignAddEnv(t, S3DirectAddAlways, nil)
			s := e.stores.Use("ns")
			up := presign(t, e, "ns")
			e.send(t, up, nil, content)
			if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
				t.Fatal(err)
			}
			e.send(t, up, nil, content)
			e.mock.deleteHook = func(r *http.Request) int {
				if strings.Contains(r.URL.Path, part) {
					return http.StatusForbidden
				}
				return 0
			}
			if err := s.Erase(t.Context(), d); err == nil {
				t.Fatalf("erase with DELETE of %s refused: want an error", part)
			}
			if got := e.mock.countPrefix("up/") + e.mock.countPrefix("refs/"); got != 1 {
				t.Fatalf("DELETE of %s refused: %d objects are left; want the one", part, got)
			}
		}
	})

	t.Run("dropped, no upload of the namespace is left", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		// "ns2" and "n" share a prefix of the name with "ns".
		for _, ns := range []string{"ns", "ns2", "n"} {
			put(t, e, ns)
		}
		const more = "another upload"
		md := DigestFromBytes([]byte(more))
		u := e.stores.Use("ns").(NamespaceUploader)
		if status := e.send(t, must(u.PresignUpload(t.Context(), md, int64(len(more)), time.Minute)), nil, more); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		if _, err := u.TakeUpload(t.Context(), Meta{Digest: md}); err != nil {
			t.Fatal(err)
		}
		if err := u.DropUploads(t.Context()); err != nil {
			t.Fatal(err)
		}
		if e.mock.countPrefix("up/ns/") != 0 || e.mock.countPrefix("up/") != 2 {
			t.Fatal("want the uploads of ns gone and the others kept")
		}
		if _, err := e.stores.Use("ns").Stat(t.Context(), md); err != nil {
			t.Fatalf("stat of a taken upload = %v; want it kept", err)
		}
		if err := u.DropUploads(t.Context()); err != nil {
			t.Fatalf("with none: %v", err)
		}
		e.mock.deleteHook = func(*http.Request) int { return http.StatusForbidden }
		if err := e.stores.Use("n").(NamespaceUploader).DropUploads(t.Context()); err == nil {
			t.Fatal("with DELETE refused: want an error")
		}
	})

	t.Run("the service refuses what was not signed", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, nil)
		up := presign(t, e, "ns")
		with := func(name, value string) http.Header {
			h := up.Header.Clone()
			if value == "" {
				h.Del(name)
			} else {
				h.Set(name, value)
			}
			return h
		}
		other := strings.ToUpper(content)
		otherSum := sha256.Sum256([]byte(other))
		for _, c := range []struct {
			name   string
			header http.Header
			body   string
			want   int
		}{
			{"other bytes of the same length", nil, other, http.StatusBadRequest},
			{"other bytes with their own checksum", with("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(otherSum[:])), other, http.StatusForbidden},
			{"other bytes without the checksum", with("X-Amz-Checksum-Sha256", ""), other, http.StatusForbidden},
			{"fewer bytes", with("Content-Length", strconv.FormatInt(size-1, 10)), content[:size-1], http.StatusForbidden},
			{"more bytes", with("Content-Length", strconv.FormatInt(size+1, 10)), content + "!", http.StatusForbidden},
			{"another content type", with("Content-Type", "text/html"), content, http.StatusForbidden},
			{"metadata of its own", with("X-Amz-Meta-Owner", "client"), content, http.StatusForbidden},
		} {
			if got := e.send(t, up, c.header, c.body); got != c.want {
				t.Fatalf("%s: PUT = %d; want %d", c.name, got, c.want)
			}
			if e.mock.has(upload("ns")) {
				t.Fatalf("%s: stored", c.name)
			}
		}
	})

	t.Run("an expired URL is refused", func(t *testing.T) {
		var now sync.Mutex
		clock := time.Now()
		e := newPresignAddEnv(t, S3DirectAddAlways, func(m *mockS3) {
			m.now = func() time.Time { now.Lock(); defer now.Unlock(); return clock }
		})
		up := presign(t, e, "ns")
		now.Lock()
		clock = clock.Add(2 * time.Minute)
		now.Unlock()
		if status := e.send(t, up, nil, content); status != http.StatusForbidden {
			t.Fatalf("PUT = %d; want 403", status)
		}
	})

	t.Run("what the client adds unsigned does not reach the blob", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		up := presign(t, e, "ns")
		h := up.Header.Clone()
		h.Set("Content-Encoding", "gzip")
		if status := e.send(t, up, h, content); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		if _, err := take(t, e, "ns", Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		e.mock.mu.Lock()
		obj := e.mock.objects[blob]
		e.mock.mu.Unlock()
		if obj.contentEncoding != "" || obj.contentType != "application/octet-stream" {
			t.Fatalf("blob is stored with encoding %q, type %q", obj.contentEncoding, obj.contentType)
		}
		readsAs(t, e, "ns")
	})

	t.Run("a stored checksum that is not the digest's is refused", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		other := strings.ToUpper(content)
		sum := sha256.Sum256([]byte(other))
		// Written by something other than a URL from PresignUpload.
		e.mock.mu.Lock()
		e.mock.objects[upload("ns")] = mockObject{data: []byte(other), modified: time.Now(), checksum: base64.StdEncoding.EncodeToString(sum[:])}
		e.mock.mu.Unlock()
		if _, err := take(t, e, "ns", Meta{Digest: d}); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("take = %v; want ErrDigestMismatch", err)
		}
		if e.mock.has(blob) || e.mock.countPrefix("refs/") != 0 {
			t.Fatal("took it")
		}
	})

	t.Run("issued where PresignAdd is", func(t *testing.T) {
		for name, e := range map[string]presignAddEnv{
			"probe failed": newPresignAddEnv(t, S3DirectAddProbe, func(m *mockS3) { m.ignoreChecksum = true }),
			"never":        newPresignAddEnv(t, S3DirectAddNever, nil),
		} {
			if up, err := e.stores.Use("ns").(NamespaceUploader).PresignUpload(t.Context(), d, size, time.Minute); !errors.Is(err, ErrPresignUnavailable) {
				t.Fatalf("%s: presign upload = %+v, %v; want ErrPresignUnavailable", name, up, err)
			}
		}
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		u := e.stores.Use("ns").(NamespaceUploader)
		if _, err := u.PresignUpload(t.Context(), Digest(digest.SHA512.FromString(content)), size, time.Minute); !errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("sha512 = %v; want ErrPresignUnavailable", err)
		}
		if _, err := u.PresignUpload(t.Context(), d, s3PutLimit+1, time.Minute); !errors.Is(err, ErrBlobTooLarge) || errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("over one PUT = %v; want ErrBlobTooLarge", err)
		}
		if _, err := u.PresignUpload(t.Context(), d, s3PutLimit, time.Minute); err != nil {
			t.Fatalf("exactly one PUT's limit = %v; want a URL", err)
		}
		if _, err := u.PresignUpload(t.Context(), d, -1, time.Minute); err == nil {
			t.Fatal("negative size: want an error")
		}
		if _, err := u.PresignUpload(t.Context(), "garbage", size, time.Minute); err == nil {
			t.Fatal("invalid digest: want an error")
		}
		if _, err := u.TakeUpload(t.Context(), Meta{Digest: "garbage"}); err == nil || errors.Is(err, ErrNotExist) {
			t.Fatalf("take of an invalid digest = %v; want its validation error", err)
		}
		if e.mock.count() != 0 {
			t.Fatal("wrote something")
		}
	})

	t.Run("decorators expose the primary", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		primary := e.stores.Use("ns")
		for _, s := range []Store{unwrapStore{primary}, &CacheStore{Primary: primary, Origin: NewMemStores().Use("o")}, FallbackStore{Primary: primary, Secondary: NewMemStores().Use("o")}} {
			if _, ok := AsNamespaceUploader(s); !ok {
				t.Fatalf("%T hides the primary's NamespaceUploader", s)
			}
		}
		if _, ok := AsNamespaceUploader(hiddenStore{primary}); ok {
			t.Fatal("found a NamespaceUploader hidden without Unwrap")
		}
		for _, s := range []Store{NewMemStores().Use("ns"), NewOsStores(t.TempDir()).Use("ns"), FallbackStore{Primary: NewMemStores().Use("ns"), Secondary: primary}} {
			if _, ok := AsNamespaceUploader(s); ok {
				t.Fatalf("%T is not a NamespaceUploader", s)
			}
		}
	})
}

// TestS3NamespaceUploadRequests counts what the pool sends the bucket for one
// new file, as a host drives it end to end, through LinkPool and through
// TakeUpload, so that neither grows unnoticed.
func TestS3NamespaceUploadRequests(t *testing.T) {
	const content = "counted"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))

	check := func(t *testing.T, sent []string, want map[string]int) {
		t.Helper()
		if got := countKinds(sent); !maps.Equal(got, want) {
			t.Fatalf("sent %v (%v); want %v", got, sent, want)
		}
	}
	stat := func(t *testing.T, s Store) {
		t.Helper()
		if _, err := s.Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
			t.Fatalf("stat = %v; want ErrNotExist", err)
		}
	}

	t.Run("PresignAdd and LinkPool, a blob the pool lacks", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		log := e.logRequests()
		s := e.stores.Use("ns")
		stat(t, s)
		if _, err := s.(PoolLinker).LinkPool(t.Context(), Meta{Digest: d, Size: size}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("link pool = %v", err)
		}
		up, err := s.(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		stat(t, s)
		if _, err := s.(PoolLinker).LinkPool(t.Context(), Meta{Digest: d, Size: size}); err != nil {
			t.Fatal(err)
		}
		check(t, log.take(), map[string]int{"HEAD": 8, "PUT": 1})
	})

	t.Run("PresignUpload and TakeUpload, a blob the pool lacks", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		log := e.logRequests()
		s := e.stores.Use("ns")
		stat(t, s)
		up, err := s.(NamespaceUploader).PresignUpload(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		stat(t, s)
		if _, err := s.(NamespaceUploader).TakeUpload(t.Context(), Meta{Digest: d, Size: size}); err != nil {
			t.Fatal(err)
		}
		sent := log.take()
		check(t, sent, map[string]int{"HEAD": 5, "COPY": 1, "PUT": 1, "DELETE": 1})
		if want := []string{"HEAD refs", "HEAD refs", "HEAD refs", "HEAD up", "HEAD blob", "COPY blob", "PUT refs", "DELETE up"}; !slices.Equal(sent, want) {
			t.Fatalf("sent %v; want %v", sent, want)
		}
	})

	t.Run("PresignUpload and TakeUpload, a blob the pool has", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		if _, err := e.stores.Use("other").Add(t.Context(), Meta{}, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		log := e.logRequests()
		s := e.stores.Use("ns")
		stat(t, s)
		up, err := s.(NamespaceUploader).PresignUpload(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		stat(t, s)
		if _, err := s.(NamespaceUploader).TakeUpload(t.Context(), Meta{Digest: d, Size: size}); err != nil {
			t.Fatal(err)
		}
		check(t, log.take(), map[string]int{"HEAD": 5, "PUT": 1, "DELETE": 1})
	})
}
