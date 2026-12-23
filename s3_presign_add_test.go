package flob

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
)

// presignAddEnv is an S3 pool on the mock, whose presigned URLs the mock
// verifies, and a client that sends requests to them.
type presignAddEnv struct {
	mock   *mockS3
	stores *S3Stores
	client *http.Client
}

func newPresignAddEnv(t *testing.T, mode S3DirectAdd, prepare func(*mockS3)) presignAddEnv {
	t.Helper()
	mock := newMockS3("flob-test")
	if prepare != nil {
		prepare(mock)
	}
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	stores, err := NewS3Stores(S3Config{
		Endpoint:     srv.URL,
		Region:       "us-east-1",
		Bucket:       "flob-test",
		Credentials:  Credentials{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secretexample"},
		UsePathStyle: true,
		Client:       srv.Client(),
		DirectAdd:    mode,
	})
	if err != nil {
		t.Fatalf("new s3 stores: %v", err)
	}
	return presignAddEnv{mock: mock, stores: stores, client: srv.Client()}
}

// send sends body to the upload as a client would, with header in place of
// the upload's own when it is not nil, and answers the status.
func (e presignAddEnv) send(t *testing.T, up PresignedUpload, header http.Header, body string) int {
	t.Helper()
	if header == nil {
		header = up.Header
	}
	req, err := http.NewRequestWithContext(t.Context(), up.Method, up.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		if strings.EqualFold(name, "Content-Length") {
			n, err := strconv.ParseInt(values[0], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = n
			continue
		}
		req.Header[name] = values
	}
	res, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func TestS3PresignAdd(t *testing.T) {
	const content = "uploaded by the client itself"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))
	blob := "blob/sha256/" + d.Encoded()
	// Other bytes of the same length.
	other := strings.ToUpper(content)

	presign := func(t *testing.T, e presignAddEnv, ns string) PresignedUpload {
		t.Helper()
		p, ok := AsUploadPresigner(e.stores.Use(ns))
		if !ok {
			t.Fatal("an S3 store is an UploadPresigner")
		}
		up, err := p.PresignAdd(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatalf("presign add: %v", err)
		}
		if up.Pooled || up.Method != http.MethodPut || up.URL == "" {
			t.Fatalf("upload = %+v; want a PUT URL", up)
		}
		return up
	}

	t.Run("the upload is signed over its checksum and length", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, nil)
		up := presign(t, e, "ns")
		u, err := url.Parse(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := u.Query().Get("X-Amz-SignedHeaders"), "content-length;content-type;host;if-none-match;x-amz-checksum-sha256"; got != want {
			t.Fatalf("signed headers = %q; want %q", got, want)
		}
		sum := sha256.Sum256([]byte(content))
		if got := up.Header.Get("X-Amz-Checksum-Sha256"); got != base64.StdEncoding.EncodeToString(sum[:]) {
			t.Fatalf("checksum header = %q", got)
		}
		if got := up.Header.Get("Content-Length"); got != strconv.FormatInt(size, 10) {
			t.Fatalf("content-length header = %q", got)
		}
		if !strings.HasSuffix(u.Path, "/"+blob) {
			t.Fatalf("upload goes to %q; want %q", u.Path, blob)
		}
	})

	t.Run("the right bytes are stored, and found once linked", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, nil)
		up := presign(t, e, "ns")
		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d; want 200", status)
		}
		if !e.mock.has(blob) || e.mock.countPrefix("refs/") != 0 {
			t.Fatal("want the blob and no reference")
		}
		s := e.stores.Use("ns")
		if _, err := s.Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
			t.Fatalf("stat before LinkPool = %v; want ErrNotExist", err)
		}

		l, ok := AsPoolLinker(s)
		if !ok {
			t.Fatal("an S3 store is a PoolLinker")
		}
		m, err := l.LinkPool(t.Context(), Meta{Digest: d, Size: size, Labels: Labels{"Owner": {"ns"}}})
		if err != nil {
			t.Fatalf("link pool: %v", err)
		}
		if m.Size != size || m.Labels["Owner"][0] != "ns" {
			t.Fatalf("link pool = %+v", m)
		}
		info, err := s.Stat(t.Context(), d)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if got, _ := info.Size(t.Context()); got != size {
			t.Fatalf("stat size = %d; want %d", got, size)
		}
		r, _, err := s.Open(t.Context(), d)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != content {
			t.Fatalf("open read %q, %v", got, err)
		}
		loc, pm, err := s.(Presigner).PresignOpen(t.Context(), d, time.Minute)
		if err != nil || pm.Size != size {
			t.Fatalf("presign open = %+v, %v", pm, err)
		}
		res, err := e.client.Get(loc)
		if err != nil {
			t.Fatal(err)
		}
		got, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || string(got) != content {
			t.Fatalf("presigned GET = %d %q", res.StatusCode, got)
		}
		// Another store has no reference until it asks for one.
		if _, err := e.stores.Use("other").Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
			t.Fatalf("other stat = %v; want ErrNotExist", err)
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
			{"no If-None-Match", with("If-None-Match", ""), content, http.StatusForbidden},
			{"metadata of its own", with("X-Amz-Meta-Owner", "client"), content, http.StatusForbidden},
		} {
			if got := e.send(t, up, c.header, c.body); got != c.want {
				t.Fatalf("%s: PUT = %d; want %d", c.name, got, c.want)
			}
			if e.mock.has(blob) {
				t.Fatalf("%s: stored", c.name)
			}
		}

		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d; want 200", status)
		}
		// The URL cannot replace what is there, as it was put.
		if status := e.send(t, up, nil, content); status != http.StatusPreconditionFailed {
			t.Fatalf("second PUT = %d; want 412", status)
		}
	})

	t.Run("an expired URL is refused", func(t *testing.T) {
		var now atomic.Int64
		now.Store(time.Now().Unix())
		e := newPresignAddEnv(t, S3DirectAddAlways, func(m *mockS3) {
			m.now = func() time.Time { return time.Unix(now.Load(), 0) }
		})
		up := presign(t, e, "ns")
		now.Add(int64(2 * time.Minute / time.Second))
		if status := e.send(t, up, nil, content); status != http.StatusForbidden {
			t.Fatalf("PUT = %d; want 403", status)
		}
	})

	t.Run("no URL where the service was not shown to check", func(t *testing.T) {
		for name, e := range map[string]presignAddEnv{
			"probe failed": newPresignAddEnv(t, S3DirectAddProbe, func(m *mockS3) { m.ignoreChecksum = true }),
			"never":        newPresignAddEnv(t, S3DirectAddNever, nil),
		} {
			up, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute)
			if !errors.Is(err, ErrPresignUnavailable) {
				t.Fatalf("%s: presign add = %+v, %v; want ErrPresignUnavailable", name, up, err)
			}
			// Asked again, as after a failed probe.
			if _, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); !errors.Is(err, ErrPresignUnavailable) {
				t.Fatalf("%s: second presign add = %v; want ErrPresignUnavailable", name, err)
			}
		}

		// A probe that got no answer: its error, and asked again next time.
		var fail atomic.Bool
		fail.Store(true)
		e := newPresignAddEnv(t, S3DirectAddProbe, func(m *mockS3) {
			m.putHook = func(r *http.Request) int {
				if fail.Load() && strings.Contains(r.URL.Path, "/probe/") {
					return http.StatusServiceUnavailable
				}
				return 0
			}
		})
		if _, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); err == nil || errors.Is(err, ErrPresignUnavailable) || !strings.Contains(err.Error(), "503") {
			t.Fatalf("presign add with no answer from the probe = %v; want the 503", err)
		}
		fail.Store(false)
		presign(t, e, "ns")

		// A stream that found the service storing a wrong body: refused from then on.
		e = newPresignAddEnv(t, S3DirectAddProbe, nil)
		presign(t, e, "ns")
		e.mock.ignoreChecksum = true
		if _, err := e.stores.Use("ns").Add(t.Context(), Meta{Digest: d, Size: size}, strings.NewReader(other)); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("add = %v; want ErrDigestMismatch", err)
		}
		if _, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); !errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("presign add after a stream was stored unchecked = %v; want ErrPresignUnavailable", err)
		}
	})

	t.Run("always issues without a probe", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		presign(t, e, "ns")
		if e.mock.count() != 0 {
			t.Fatal("always probed")
		}
	})

	t.Run("only one PUT of sha256", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		p := e.stores.Use("ns").(UploadPresigner)
		if _, err := p.PresignAdd(t.Context(), Digest(digest.SHA512.FromString(content)), size, time.Minute); !errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("sha512 = %v; want ErrPresignUnavailable", err)
		}
		if _, err := p.PresignAdd(t.Context(), d, s3PutLimit+1, time.Minute); !errors.Is(err, ErrBlobTooLarge) || errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("over one PUT = %v; want ErrBlobTooLarge", err)
		}
		if _, err := p.PresignAdd(t.Context(), d, -1, time.Minute); err == nil {
			t.Fatal("negative size: want an error")
		}
		if _, err := p.PresignAdd(t.Context(), "garbage", size, time.Minute); err == nil {
			t.Fatal("invalid digest: want an error")
		}
	})

	t.Run("a blob in the pool needs no upload", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		if _, err := e.stores.Use("a").Add(t.Context(), Meta{}, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
		up, err := e.stores.Use("b").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute)
		if err != nil || !up.Pooled || up.URL != "" {
			t.Fatalf("presign add = %+v, %v; want pooled", up, err)
		}
		if _, err := e.stores.Use("a").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("presign add in the store that has it = %v; want ErrAlreadyExists", err)
		}
	})

	t.Run("decorators expose the primary", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		primary := e.stores.Use("ns")
		for _, s := range []Store{unwrapStore{primary}, &CacheStore{Primary: primary, Origin: NewMemStores().Use("o")}, FallbackStore{Primary: primary, Secondary: NewMemStores().Use("o")}} {
			if _, ok := AsUploadPresigner(s); !ok {
				t.Fatalf("%T hides the primary's UploadPresigner", s)
			}
		}
		if _, ok := AsUploadPresigner(hiddenStore{primary}); ok {
			t.Fatal("found an UploadPresigner hidden without Unwrap")
		}
		for _, s := range []Store{NewMemStores().Use("ns"), NewOsStores(t.TempDir()).Use("ns"), FallbackStore{Primary: NewMemStores().Use("ns"), Secondary: primary}} {
			if _, ok := AsUploadPresigner(s); ok {
				t.Fatalf("%T is not an UploadPresigner", s)
			}
		}
	})
}

func TestS3PresignAddReclaim(t *testing.T) {
	const content = "uploaded and not yet referenced"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))
	blob := "blob/sha256/" + d.Encoded()
	trash := "trash/sha256/" + d.Encoded()
	const grace = time.Hour

	upload := func(t *testing.T) presignAddEnv {
		t.Helper()
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		up, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status := e.send(t, up, nil, content); status != http.StatusOK {
			t.Fatalf("PUT = %d", status)
		}
		return e
	}

	t.Run("a grace longer than the gap leaves it", func(t *testing.T) {
		e := upload(t)
		e.mock.age(blob, grace-time.Minute)
		if _, err := e.stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		if !e.mock.has(blob) {
			t.Fatal("reclaimed a blob uploaded within the grace")
		}
		if _, err := e.stores.Use("ns").(PoolLinker).LinkPool(t.Context(), Meta{Digest: d}); err != nil {
			t.Fatalf("link pool: %v", err)
		}
	})

	t.Run("past the grace with no reference it is taken", func(t *testing.T) {
		e := upload(t)
		e.mock.age(blob, grace+time.Minute)
		if _, err := e.stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		if e.mock.has(blob) || !e.mock.has(trash) {
			t.Fatal("want the blob put aside")
		}

		// Put aside, it is not in the pool: no reference to it is written,
		// since the next sweep may not see one.
		s := e.stores.Use("ns")
		if _, err := s.(PoolLinker).LinkPool(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("link pool of a blob put aside = %v; want ErrNotExist", err)
		}
		if e.mock.countPrefix("refs/") != 0 {
			t.Fatal("wrote a reference to a blob put aside")
		}
		// And it is uploaded again rather than called pooled.
		if up, err := s.(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); err != nil || up.Pooled {
			t.Fatalf("presign add of a blob put aside = %+v, %v; want a URL", up, err)
		}

		e.mock.age(trash, grace+time.Minute)
		if n, err := e.stores.Reclaim(t.Context(), grace); err != nil || n != 1 {
			t.Fatalf("second reclaim = %d, %v; want 1", n, err)
		}
		if e.mock.has(trash) || e.mock.has(blob) {
			t.Fatal("bytes remain")
		}
	})
}

func TestS3LinkPoolRefusesAnEncodedBlob(t *testing.T) {
	// Content-Encoding is not an x-amz-* header, so a presigned PUT does not
	// have to sign it; Open would not read what it stored.
	const content = "stored with an encoding"
	d := DigestFromBytes([]byte(content))
	e := newPresignAddEnv(t, S3DirectAddAlways, nil)
	up, err := e.stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, int64(len(content)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h := up.Header.Clone()
	h.Set("Content-Encoding", "gzip")
	if status := e.send(t, up, h, content); status != http.StatusOK {
		t.Fatalf("PUT = %d", status)
	}
	if _, err := e.stores.Use("ns").(PoolLinker).LinkPool(t.Context(), Meta{Digest: d}); err == nil {
		t.Fatal("linked a blob Open cannot read")
	}
	if e.mock.countPrefix("refs/") != 0 {
		t.Fatal("wrote a reference")
	}
}
