package flob

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// probeRefusal makes a mock answer the probe's PUTs with status while it is not
// zero, and counts them.
type probeRefusal struct {
	status atomic.Int32
	asked  atomic.Int32
}

func (p *probeRefusal) on(m *mockS3) {
	m.putHook = func(r *http.Request) int {
		if !strings.Contains(r.URL.Path, "/probe/") {
			return 0
		}
		p.asked.Add(1)
		return int(p.status.Load())
	}
}

func TestS3CheckPresign(t *testing.T) {
	d := DigestFromBytes([]byte("checked"))
	presign := func(ctx context.Context, e presignAddEnv) error {
		_, err := e.stores.Use("ns").(NamespaceUploader).PresignUpload(ctx, d, 7, time.Minute)
		return err
	}

	t.Run("a service that checks is asked once", func(t *testing.T) {
		p := &probeRefusal{}
		e := newPresignAddEnv(t, S3DirectAddProbe, p.on)
		for range 2 {
			if err := e.stores.CheckPresign(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := presign(t.Context(), e); err != nil {
				t.Fatal(err)
			}
		}
		// The wrong checksum and the right one.
		if n := p.asked.Load(); n != 2 {
			t.Fatalf("%d PUTs of the probe; want 2", n)
		}
	})

	t.Run("a refusal is told with its cause, and asked again on request and after a while", func(t *testing.T) {
		p := &probeRefusal{}
		p.status.Store(http.StatusForbidden)
		e := newPresignAddEnv(t, S3DirectAddProbe, p.on)
		var ahead atomic.Int64
		e.stores.signer.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }

		refused := func(err error) {
			t.Helper()
			if !errors.Is(err, ErrPresignUnavailable) || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "probe/checksum") {
				t.Fatalf("%v; want ErrPresignUnavailable with the 403 and the key", err)
			}
		}
		refused(e.stores.CheckPresign(t.Context()))
		refused(presign(t.Context(), e))
		if n := p.asked.Load(); n != 1 {
			t.Fatalf("%d PUTs of the probe; want 1, as the refusal is kept", n)
		}
		refused(e.stores.CheckPresign(t.Context()))
		if n := p.asked.Load(); n != 2 {
			t.Fatalf("%d PUTs of the probe; want 2, as CheckPresign asks anew", n)
		}

		// The right is given. An upload finds out after a while.
		p.status.Store(0)
		refused(presign(t.Context(), e))
		ahead.Store(int64(s3ProbeAgain))
		if err := presign(t.Context(), e); err != nil {
			t.Fatalf("after %s: %v", s3ProbeAgain, err)
		}
	})

	t.Run("on request, a right that was given is found at once", func(t *testing.T) {
		p := &probeRefusal{}
		p.status.Store(http.StatusForbidden)
		e := newPresignAddEnv(t, S3DirectAddProbe, p.on)
		if err := presign(t.Context(), e); !errors.Is(err, ErrPresignUnavailable) {
			t.Fatal(err)
		}
		p.status.Store(0)
		if err := e.stores.CheckPresign(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := presign(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no answer is not a refusal", func(t *testing.T) {
		for _, status := range []int32{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
			p := &probeRefusal{}
			p.status.Store(status)
			e := newPresignAddEnv(t, S3DirectAddProbe, p.on)
			for _, err := range []error{e.stores.CheckPresign(t.Context()), presign(t.Context(), e)} {
				if err == nil || errors.Is(err, ErrPresignUnavailable) {
					t.Fatalf("%d: %v; want an error that is not ErrPresignUnavailable", status, err)
				}
			}
			p.status.Store(0)
			if err := presign(t.Context(), e); err != nil {
				t.Fatalf("%d, then an answer: %v", status, err)
			}
		}
	})

	t.Run("a service that ignores the checksum", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddProbe, func(m *mockS3) { m.ignoreChecksum = true })
		if err := e.stores.CheckPresign(t.Context()); !errors.Is(err, ErrPresignUnavailable) || !strings.Contains(err.Error(), "does not check") {
			t.Fatalf("%v; want ErrPresignUnavailable saying so", err)
		}
	})

	t.Run("a service caught storing a wrong body is not asked again", func(t *testing.T) {
		p := &probeRefusal{}
		e := newPresignAddEnv(t, S3DirectAddProbe, p.on)
		if err := e.stores.CheckPresign(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.stores.checksums.ignored()
		for _, err := range []error{e.stores.CheckPresign(t.Context()), presign(t.Context(), e)} {
			if !errors.Is(err, ErrPresignUnavailable) {
				t.Fatalf("%v; want ErrPresignUnavailable", err)
			}
		}
		if n := p.asked.Load(); n != 2 {
			t.Fatalf("%d PUTs of the probe; want the first 2", n)
		}
	})

	t.Run("as DirectAdd says", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddNever, nil)
		if err := e.stores.CheckPresign(t.Context()); !errors.Is(err, ErrPresignUnavailable) || !strings.Contains(err.Error(), "S3DirectAddNever") {
			t.Fatalf("never: %v", err)
		}
		e = newPresignAddEnv(t, S3DirectAddAlways, nil)
		if err := e.stores.CheckPresign(t.Context()); err != nil {
			t.Fatalf("always: %v", err)
		}
	})

	t.Run("found through decorators, and not on a pool that signs nothing", func(t *testing.T) {
		e := newPresignAddEnv(t, S3DirectAddAlways, nil)
		mem := NewMemStores()
		for _, s := range []Stores{e.stores, &CacheStores{Primary: e.stores, Origin: mem}, FallbackStores{Primary: e.stores, Secondary: mem.Use("o")}} {
			if _, ok := AsPresignChecker(s); !ok {
				t.Fatalf("%T: none found", s)
			}
		}
		for _, s := range []Stores{mem, NewOsStores(t.TempDir()), FallbackStores{Primary: mem, Secondary: e.stores.Use("o")}} {
			if _, ok := AsPresignChecker(s); ok {
				t.Fatalf("%T: found one", s)
			}
		}
	})
}

// holdTransport is a service that checks checksums, and does not answer a
// request until it is let.
type holdTransport struct {
	let  chan struct{}
	puts atomic.Int32
}

func (h *holdTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut {
		h.puts.Add(1)
	}
	select {
	case <-h.let:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	status := http.StatusOK
	if r.Method == http.MethodHead {
		status = http.StatusNotFound
	} else if h.puts.Load() == 1 {
		status = http.StatusBadRequest
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func TestS3PresignWaitsForTheProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &holdTransport{let: make(chan struct{})}
		stores, err := NewS3Stores(S3Config{Bucket: "b", UsePathStyle: true, Client: &http.Client{Transport: h},
			Credentials: Credentials{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secretexample"}})
		if err != nil {
			t.Fatal(err)
		}
		ask := func(ctx context.Context) error {
			_, err := stores.Use("ns").(NamespaceUploader).PresignUpload(ctx, DigestFromBytes([]byte("x")), 1, time.Minute)
			return err
		}

		// The one that starts the probe goes away before it is answered.
		first, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() { left <- ask(first) }()
		synctest.Wait()

		const n = 8
		answers := make(chan error, n)
		for range n {
			go func() { answers <- ask(t.Context()) }()
		}
		synctest.Wait()
		if len(answers) != 0 {
			t.Fatalf("answered while the probe ran: %v", <-answers)
		}
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that left = %v; want context.Canceled", err)
		}

		close(h.let)
		for range n {
			if err := <-answers; err != nil {
				t.Errorf("an ask that waited = %v; want a URL", err)
			}
		}
		if got := h.puts.Load(); got != 2 {
			t.Fatalf("%d PUTs of the probe; want 2", got)
		}
	})
}

func TestS3ProbeIsGivenUpOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &holdTransport{let: make(chan struct{})}
		stores, err := NewS3Stores(S3Config{Bucket: "b", UsePathStyle: true, Client: &http.Client{Transport: h},
			Credentials: Credentials{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secretexample"}})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := stores.CheckPresign(t.Context()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPresignUnavailable) {
			t.Fatalf("check presign = %v; want DeadlineExceeded", err)
		}
		if took := time.Since(start); took != s3ProbeTimeout {
			t.Fatalf("took %s; want %s", took, s3ProbeTimeout)
		}
	})
}
