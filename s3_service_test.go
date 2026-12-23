package flob

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// s3ServiceEnv names an S3-compatible service to test against, as
// http(s)://<access key>:<secret key>@<host:port>/<bucket>, addressed
// path-style. The tests that need it skip when it is not set. Each run works
// under a prefix of its own and removes what it wrote.
const s3ServiceEnv = "FLOB_TEST_S3"

// serviceS3Stores is a pool on the service in s3ServiceEnv, under prefix, with
// its requests sent to endpoint instead when it is not empty.
func serviceS3Stores(t *testing.T, prefix, endpoint string, mode S3DirectAdd, now func() time.Time) *S3Stores {
	t.Helper()
	raw := os.Getenv(s3ServiceEnv)
	if raw == "" {
		t.Skip(s3ServiceEnv + " is not set")
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		t.Fatalf("%s: want http(s)://key:secret@host/bucket", s3ServiceEnv)
	}
	secret, _ := u.User.Password()
	if endpoint == "" {
		endpoint = u.Scheme + "://" + u.Host
	}
	stores, err := NewS3Stores(S3Config{
		Endpoint:       endpoint,
		PublicEndpoint: u.Scheme + "://" + u.Host,
		Bucket:         strings.Trim(u.Path, "/"),
		Prefix:         prefix,
		Credentials:    Credentials{AccessKeyID: u.User.Username(), SecretAccessKey: secret},
		UsePathStyle:   true,
		DirectAdd:      mode,
		Stage:          StageConfig{now: now},
	})
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

func serviceS3Prefix(t *testing.T) string {
	var b [6]byte
	rand.Read(b[:])
	return "flob-test-" + hex.EncodeToString(b[:]) + "/"
}

// cleanUp removes everything under the pool's prefix.
func (s *S3Stores) cleanUp(t *testing.T) {
	t.Cleanup(func() {
		// t.Context is canceled by the time cleanups run.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var keys []string
		for entry, err := range s.listRefs(ctx, s.prefix, "") {
			if err != nil {
				t.Errorf("list for clean up: %v", err)
				return
			}
			keys = append(keys, entry.Key)
		}
		for _, key := range keys {
			if err := s.deleteKey(ctx, key); err != nil {
				t.Errorf("clean up %s: %v", key, err)
			}
		}
	})
}

// sendUpload sends body to up with header, and answers the status and the
// start of what the service said.
func sendUpload(t *testing.T, up PresignedUpload, header http.Header, body string) (int, string) {
	t.Helper()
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
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		// A service may close the connection on a body longer than the
		// length it was told.
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return res.StatusCode, string(b)
}

func TestS3PresignAddService(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	prefix := serviceS3Prefix(t)
	stores := serviceS3Stores(t, prefix, "", S3DirectAddProbe, now)
	stores.cleanUp(t)

	const content = "uploaded straight to the service"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))
	other := strings.ToUpper(content)
	s := stores.Use("ns")

	blobThere := func() bool {
		ok, err := stores.exists(t.Context(), stores.blobKey(d))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	up, err := s.(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute)
	if err != nil {
		t.Fatalf("presign add: %v", err)
	}
	t.Logf("issued with X-Amz-SignedHeaders=%s", must(url.Parse(up.URL)).Query().Get("X-Amz-SignedHeaders"))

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
	}{
		{"other bytes of the same length", up.Header, other},
		{"other bytes with their own checksum", with("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(otherSum[:])), other},
		{"other bytes without the checksum", with("X-Amz-Checksum-Sha256", ""), other},
		{"fewer bytes, length to match", with("Content-Length", strconv.FormatInt(size-1, 10)), content[:size-1]},
		{"more bytes, length to match", with("Content-Length", strconv.FormatInt(size+1, 10)), content + "!"},
		{"another content type", with("Content-Type", "text/html"), content},
		{"metadata of its own", with("X-Amz-Meta-Owner", "client"), content},
	} {
		status, said := sendUpload(t, up, c.header, c.body)
		t.Logf("%s: %d %s", c.name, status, firstLine(said))
		if status/100 == 2 {
			t.Errorf("%s: stored (%d)", c.name, status)
		}
		if blobThere() {
			t.Fatalf("%s: something is at the key", c.name)
		}
	}

	status, said := sendUpload(t, up, up.Header, content)
	t.Logf("the right bytes: %d %s", status, firstLine(said))
	if status != http.StatusOK || !blobThere() {
		t.Fatalf("the right bytes: %d", status)
	}
	status, said = sendUpload(t, up, up.Header, content)
	t.Logf("the same PUT again: %d %s", status, firstLine(said))
	if status != http.StatusPreconditionFailed {
		t.Errorf("the same PUT again = %d; want 412", status)
	}

	if _, err := s.Stat(t.Context(), d); !errors.Is(err, ErrNotExist) {
		t.Fatalf("stat before LinkPool = %v; want ErrNotExist", err)
	}
	m, err := s.(PoolLinker).LinkPool(t.Context(), Meta{Digest: d, Size: size})
	if err != nil || m.Size != size {
		t.Fatalf("link pool = %+v, %v", m, err)
	}
	info, err := s.Stat(t.Context(), d)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got, _ := info.Size(t.Context()); got != size {
		t.Fatalf("stat size = %d", got)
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
	res, err := http.Get(loc)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(res.Body)
	res.Body.Close()
	t.Logf("after LinkPool: Stat size %d, Open read %d bytes, presigned GET %d %q with Content-Type %q", size, len(content), res.StatusCode, got, res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || string(got) != content {
		t.Fatalf("presigned GET = %d %q", res.StatusCode, got)
	}
	if up, err := stores.Use("other").(UploadPresigner).PresignAdd(t.Context(), d, size, time.Minute); err != nil || !up.Pooled {
		t.Fatalf("presign add of a pooled blob = %+v, %v", up, err)
	}

	t.Run("reclaim", func(t *testing.T) {
		const content = "uploaded and never referenced"
		d := DigestFromBytes([]byte(content))
		up, err := stores.Use("ns").(UploadPresigner).PresignAdd(t.Context(), d, int64(len(content)), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status, said := sendUpload(t, up, up.Header, content); status != http.StatusOK {
			t.Fatalf("PUT = %d %s", status, said)
		}
		there := func(key string) bool {
			ok, err := stores.exists(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		const grace = time.Hour
		clock.Add(int64(grace - time.Minute))
		if _, err := stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		t.Logf("reclaim %s after the upload, grace %s: blob/ %v, trash/ %v", grace-time.Minute, grace, there(stores.blobKey(d)), there(stores.trashKey(d)))
		if !there(stores.blobKey(d)) {
			t.Fatal("reclaimed within the grace")
		}
		clock.Add(int64(2 * time.Minute))
		if _, err := stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		t.Logf("reclaim %s after the upload: blob/ %v, trash/ %v", grace+time.Minute, there(stores.blobKey(d)), there(stores.trashKey(d)))
		if there(stores.blobKey(d)) || !there(stores.trashKey(d)) {
			t.Fatal("not put aside past the grace")
		}
		if _, err := stores.Use("ns").(PoolLinker).LinkPool(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("link pool of a blob put aside = %v; want ErrNotExist", err)
		}
		clock.Add(int64(grace + time.Minute))
		n, err := stores.Reclaim(t.Context(), grace)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("next reclaim, %s later: removed %d; blob/ %v, trash/ %v", grace+time.Minute, n, there(stores.blobKey(d)), there(stores.trashKey(d)))
		if n != 1 || there(stores.trashKey(d)) || there(stores.blobKey(d)) {
			t.Fatal("not removed")
		}
	})

	t.Run("no URL from a store whose probe failed", func(t *testing.T) {
		// Between the store and the service, a proxy drops the checksum the
		// probe's PUTs carry: the service is not shown to check it.
		target, err := url.Parse(stores.scheme + "://" + stores.host)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		var stripped atomic.Int32
		inner := proxy.Director
		proxy.Director = func(r *http.Request) {
			inner(r)
			if r.Header.Get("X-Amz-Checksum-Sha256") != "" {
				r.Header.Del("X-Amz-Checksum-Sha256")
				stripped.Add(1)
			}
		}
		srv := httptest.NewServer(proxy)
		// Closed after the clean up below, which goes through it.
		t.Cleanup(srv.Close)
		prefix := serviceS3Prefix(t)
		blind := serviceS3Stores(t, prefix, srv.URL, S3DirectAddProbe, nil)
		blind.cleanUp(t)
		up, err := blind.Use("ns").(UploadPresigner).PresignAdd(t.Context(), DigestFromBytes([]byte("never uploaded")), 14, time.Minute)
		t.Logf("probe through the proxy (%d checksums dropped): %+v, %v", stripped.Load(), up, err)
		if !errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("presign add = %+v, %v; want ErrPresignUnavailable", up, err)
		}
		if err := blind.CheckPresign(t.Context()); !errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("check presign = %v; want ErrPresignUnavailable", err)
		}
		if err := stores.CheckPresign(t.Context()); err != nil {
			t.Fatalf("check presign of the service itself = %v; want nil", err)
		}
	})
}

// TestS3NamespaceUploadService uploads for one namespace to the service, takes
// the upload in, and shows another namespace cannot.
func TestS3NamespaceUploadService(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	stores := serviceS3Stores(t, serviceS3Prefix(t), "", S3DirectAddProbe, now)
	stores.cleanUp(t)

	const content = "uploaded straight to the service, for one namespace"
	d := DigestFromBytes([]byte(content))
	size := int64(len(content))
	other := strings.ToUpper(content)
	there := func(key string) bool {
		ok, err := stores.exists(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	a := stores.Use("a").(*S3Store)
	b := stores.Use("b").(*S3Store)

	up, err := a.PresignUpload(t.Context(), d, size, time.Minute)
	if err != nil {
		t.Fatalf("presign upload: %v", err)
	}
	t.Logf("issued with X-Amz-SignedHeaders=%s", must(url.Parse(up.URL)).Query().Get("X-Amz-SignedHeaders"))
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
	}{
		{"other bytes of the same length", up.Header, other},
		{"other bytes with their own checksum", with("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(otherSum[:])), other},
		{"other bytes without the checksum", with("X-Amz-Checksum-Sha256", ""), other},
		{"fewer bytes, length to match", with("Content-Length", strconv.FormatInt(size-1, 10)), content[:size-1]},
		{"another content type", with("Content-Type", "text/html"), content},
	} {
		status, said := sendUpload(t, up, c.header, c.body)
		t.Logf("%s: %d %s", c.name, status, firstLine(said))
		if status/100 == 2 {
			t.Errorf("%s: stored (%d)", c.name, status)
		}
		if there(stores.uploadKey(d, "a")) {
			t.Fatalf("%s: something is at the key", c.name)
		}
	}

	// The client adds an encoding it need not sign; the blob does not keep it.
	h := up.Header.Clone()
	h.Set("Content-Encoding", "gzip")
	status, said := sendUpload(t, up, h, content)
	t.Logf("the right bytes: %d %s", status, firstLine(said))
	if status != http.StatusOK {
		t.Fatalf("the right bytes: %d", status)
	}
	status, said = sendUpload(t, up, up.Header, content)
	t.Logf("the same PUT again: %d %s", status, firstLine(said))
	if status != http.StatusOK {
		t.Fatalf("the same PUT again = %d; want 200", status)
	}

	req := must(stores.newRequest(t.Context(), http.MethodHead, stores.uploadKey(d, "a"), nil, nil))
	req.Header.Set("X-Amz-Checksum-Mode", "ENABLED")
	res := must(stores.send(req, emptyPayloadHash))
	res.Body.Close()
	t.Logf("HEAD of the upload with x-amz-checksum-mode: ENABLED: %d, x-amz-checksum-sha256 %q, x-amz-checksum-type %q", res.StatusCode, res.Header.Get("X-Amz-Checksum-Sha256"), res.Header.Get("X-Amz-Checksum-Type"))

	// b knows the digest; it gets what it gets for one nobody uploaded.
	unknown := DigestFromBytes([]byte("nobody uploaded this"))
	for _, d := range []Digest{d, unknown} {
		if _, err := b.TakeUpload(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("b's take of %s = %v; want ErrNotExist", d, err)
		}
	}
	if there(stores.refKey(d, "b")) || !there(stores.uploadKey(d, "a")) {
		t.Fatal("b's take changed something")
	}

	if _, err := a.TakeUpload(t.Context(), Meta{Digest: d, Size: size + 1}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("take with another size = %v; want ErrDigestMismatch", err)
	}
	m, err := a.TakeUpload(t.Context(), Meta{Digest: d, Size: size, Labels: Labels{"Owner": {"a"}}})
	if err != nil || m.Size != size {
		t.Fatalf("take = %+v, %v", m, err)
	}
	if got := string(read(t, a, d)); got != content {
		t.Fatalf("a reads %q", got)
	}
	blob := must(stores.head(t.Context(), stores.blobKey(d)))
	blob.Body.Close()
	t.Logf("blob/ after the take: Content-Type %q, Content-Encoding %q", blob.Header.Get("Content-Type"), blob.Header.Get("Content-Encoding"))
	if !identityResponse(blob) {
		t.Fatal("the blob kept the client's encoding")
	}
	if there(stores.uploadKey(d, "a")) {
		t.Fatal("the upload is left")
	}
	if _, err := a.TakeUpload(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
		t.Fatalf("second take = %v; want ErrNotExist", err)
	}

	// b uploads the same bytes itself, and both reference one blob.
	up, err = b.PresignUpload(t.Context(), d, size, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if status, said := sendUpload(t, up, up.Header, content); status != http.StatusOK {
		t.Fatalf("b's PUT = %d %s", status, said)
	}
	if _, err := b.TakeUpload(t.Context(), Meta{Digest: d}); err != nil {
		t.Fatalf("b's take: %v", err)
	}
	if got := string(read(t, b, d)); got != content {
		t.Fatalf("b reads %q", got)
	}

	// Does the service refuse a copy onto a key that is there?
	creq := must(stores.newRequest(t.Context(), http.MethodPut, stores.blobKey(d), nil, nil))
	creq.ContentLength = 0
	creq.Header.Set("X-Amz-Copy-Source", awsURIEncode("/"+stores.bucket+"/"+stores.blobKey(d), false))
	creq.Header.Set("X-Amz-Metadata-Directive", "REPLACE")
	creq.Header.Set("Content-Type", "application/octet-stream")
	creq.Header.Set("If-None-Match", "*")
	cres := must(stores.send(creq, emptyPayloadHash))
	cb, _ := io.ReadAll(cres.Body)
	cres.Body.Close()
	t.Logf("CopyObject onto an existing key with If-None-Match: *: %d %s", cres.StatusCode, firstLine(string(cb)))

	t.Run("erase", func(t *testing.T) {
		const content = "uploaded, taken, uploaded again and erased"
		d := DigestFromBytes([]byte(content))
		up, err := a.PresignUpload(t.Context(), d, int64(len(content)), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		send := func() {
			t.Helper()
			if status, said := sendUpload(t, up, up.Header, content); status != http.StatusOK {
				t.Fatalf("PUT = %d %s", status, said)
			}
		}
		send()
		if _, err := a.TakeUpload(t.Context(), Meta{Digest: d}); err != nil {
			t.Fatal(err)
		}
		send()
		if err := a.Erase(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		if there(stores.uploadKey(d, "a")) || there(stores.refKey(d, "a")) {
			t.Fatal("the erase left the upload or the reference")
		}
		if _, err := a.TakeUpload(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("take after an erase = %v; want ErrNotExist", err)
		}
		// Neither is there now.
		if err := a.Erase(t.Context(), d); err != nil {
			t.Fatalf("second erase = %v", err)
		}
	})

	t.Run("drop uploads", func(t *testing.T) {
		const content = "uploaded and dropped"
		d := DigestFromBytes([]byte(content))
		for _, s := range []*S3Store{a, b} {
			up, err := s.PresignUpload(t.Context(), d, int64(len(content)), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if status, said := sendUpload(t, up, up.Header, content); status != http.StatusOK {
				t.Fatalf("PUT = %d %s", status, said)
			}
		}
		if err := a.DropUploads(t.Context()); err != nil {
			t.Fatal(err)
		}
		if there(stores.uploadKey(d, "a")) || !there(stores.uploadKey(d, "b")) {
			t.Fatal("want a's upload gone and b's kept")
		}
	})

	t.Run("reclaim", func(t *testing.T) {
		const content = "uploaded for a namespace and never taken"
		d := DigestFromBytes([]byte(content))
		up, err := a.PresignUpload(t.Context(), d, int64(len(content)), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if status, said := sendUpload(t, up, up.Header, content); status != http.StatusOK {
			t.Fatalf("PUT = %d %s", status, said)
		}
		const grace = time.Hour
		clock.Add(int64(grace - time.Minute))
		if _, err := stores.Reclaim(t.Context(), grace); err != nil {
			t.Fatal(err)
		}
		if !there(stores.uploadKey(d, "a")) {
			t.Fatal("reclaimed within the grace")
		}
		clock.Add(int64(2 * time.Minute))
		n, err := stores.Reclaim(t.Context(), grace)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("reclaim %s after the upload: counted %d, upload there %v", grace+time.Minute, n, there(stores.uploadKey(d, "a")))
		if there(stores.uploadKey(d, "a")) {
			t.Fatal("not removed past the grace")
		}
		if _, err := a.TakeUpload(t.Context(), Meta{Digest: d}); !errors.Is(err, ErrNotExist) {
			t.Fatalf("take of a reclaimed upload = %v; want ErrNotExist", err)
		}
	})
}

// TestS3EmptyBlobService adds a blob of no bytes to the service on each path an
// Add takes, and stages one, and reads each back.
func TestS3EmptyBlobService(t *testing.T) {
	empty := DigestFromBytes(nil)
	for _, c := range []struct {
		name string
		mode S3DirectAdd
		meta Meta
	}{
		{"no digest", S3DirectAddProbe, Meta{}},
		{"digest, probe", S3DirectAddProbe, Meta{Digest: empty}},
		{"digest, always direct", S3DirectAddAlways, Meta{Digest: empty}},
		{"digest, never direct", S3DirectAddNever, Meta{Digest: empty}},
		{"staged", S3DirectAddProbe, Meta{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stores := serviceS3Stores(t, serviceS3Prefix(t), "", c.mode, nil)
			stores.cleanUp(t)
			s := stores.Use("ns")
			var (
				m   Meta
				err error
			)
			if c.name == "staged" {
				var st Stage
				if st, err = s.(*S3Store).Begin(t.Context(), Canonical); err != nil {
					t.Fatal(err)
				}
				m, err = st.Commit(t.Context(), c.meta)
			} else {
				m, err = s.Add(t.Context(), c.meta, strings.NewReader(""))
			}
			if err != nil || m.Digest != empty || m.Size != 0 {
				t.Fatalf("add = %+v, %v", m, err)
			}
			r, _, err := s.Open(t.Context(), empty)
			if err != nil {
				t.Fatalf("open = %v", err)
			}
			got, err := io.ReadAll(r)
			r.Close()
			if err != nil || len(got) != 0 {
				t.Fatalf("read %q, %v", got, err)
			}
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// firstLine is the error code of an S3 error document, or the start of s.
func firstLine(s string) string {
	if _, rest, ok := strings.Cut(s, "<Code>"); ok {
		code, _, _ := strings.Cut(rest, "</Code>")
		return code
	}
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
