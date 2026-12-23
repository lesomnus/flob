package flob

// S3-backed [Stores] that talks to any S3-compatible object store over plain
// HTTP (no AWS SDK dependency; requests are signed with SigV4, see sigv4.go).
//
// Layout inside a single bucket:
//
//	<prefix>blob/<algo>/<hex>            the one shared copy of each blob (dedup)
//	<prefix>refs/<store>/<algo>/<hex>   per-store reference marker; labels + size
//	                                    are kept in the marker's x-amz-meta-* headers
//	<prefix>up/<store>/<algo>/<hex>     a client's upload for one store, until
//	                                    [S3Store.TakeUpload] takes it (see there)
//	<prefix>probe/checksum              written by the checksum probe (see
//	                                    [S3DirectAdd]), then removed if allowed
//
// A blob is content-addressed, so identical content from any store resolves to
// the same blob/ key and is uploaded once. Visibility is per store: a blob is
// observable from a store only if that store's refs/ marker exists, and every
// visibility decision (Stat/Open/Label/Add's dup check) reads the marker. Open
// additionally checks the shared object's availability and representation.
// Erase removes only the namespace's reference and its upload. The store segment
// comes first so one namespace's references share a listing prefix; point
// lookups build the full key and do not depend on the order.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"github.com/opencontainers/go-digest"
	"hash"
	"io"
	"iter"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	_ Stores            = (*S3Stores)(nil)
	_ Store             = (*S3Store)(nil)
	_ Presigner         = (*S3Store)(nil)
	_ UploadPresigner   = (*S3Store)(nil)
	_ PoolLinker        = (*S3Store)(nil)
	_ NamespaceUploader = (*S3Store)(nil)
	_ PresignChecker    = (*S3Stores)(nil)
)

// metaSizeKey is the reserved x-amz-meta suffix that records a blob's size on the
// reference marker (the marker body itself is empty). Labels whose name collides
// with this reserved suffix are not representable; see [S3Stores] docs.
const metaSizeKey = "Flob-Size"

const metaPrefix = "X-Amz-Meta-"

// S3Config configures an [S3Stores].
type S3Config struct {
	// Stage controls persistent upload expiry, receipt retention, and leases.
	Stage StageConfig
	// StagePartSize is the Append buffer/chunk size (default 16MiB; 5MiB–5GiB).
	// The chosen size is persisted per stage and uploads support at most 10000 parts.
	StagePartSize int64
	// Endpoint is the base URL of the S3 service, e.g. "https://s3.us-east-1.amazonaws.com"
	// or "http://localhost:9000" for MinIO. If empty, it defaults to the AWS
	// virtual-hosted endpoint derived from Region.
	Endpoint string
	// Region is the AWS region, e.g. "us-east-1". Required for signing; defaults
	// to "us-east-1" when empty.
	Region string
	// Bucket is the bucket that holds every store. Required.
	Bucket string
	// Prefix is an optional key prefix within the bucket, letting several flob
	// deployments share one bucket. A trailing "/" is added if missing.
	Prefix string
	// Credentials authenticate requests. Required for private buckets. A
	// fixed set is given as a [Credentials] value; a set that is replaced
	// while running, such as temporary (STS) credentials, as a provider asked
	// before each signature (see [CredentialsFunc]). Nil is [Credentials]{}.
	Credentials CredentialsProvider
	// UsePathStyle selects path-style addressing (host/bucket/key) instead of
	// virtual-hosted style (bucket.host/key). Required for MinIO and most
	// S3-compatible servers.
	UsePathStyle bool
	// PublicEndpoint is the base URL clients use to reach the object store
	// directly for presigned downloads. It defaults to Endpoint; set it when the
	// server reaches S3 over an internal endpoint but clients need a different,
	// publicly reachable one (e.g. a CDN or public hostname).
	PublicEndpoint string
	// Client is the HTTP client used for all requests. Defaults to
	// [http.DefaultClient].
	Client *http.Client
	// SpoolDir is where Add writes a blob before uploading it, which it must
	// unless it can stream the blob (see [S3DirectAdd]): the request is signed
	// with the payload's hash, known only once the whole blob has been read.
	// Empty is [os.TempDir].
	//
	// Every blob being added is a whole file here at once, so this directory
	// has to hold the largest of them times however many are added
	// concurrently. On a memory-backed filesystem -- a tmpfs /tmp, a
	// Kubernetes emptyDir with medium Memory -- that is memory, charged to
	// the process: point it at a disk.
	SpoolDir string
	// DirectAdd decides whether Add may skip the spool; see [S3DirectAdd].
	// The zero value probes the service.
	DirectAdd S3DirectAdd

	// now is injectable for deterministic tests; defaults to time.Now.
	now func() time.Time
}

// S3DirectAdd selects whether [S3Store.Add] streams a blob straight to the
// bucket instead of spooling it first. Only an Add whose m.Digest is sha256 and
// whose m.Size is positive can: the body is sent as UNSIGNED-PAYLOAD with the
// digest in x-amz-checksum-sha256, so the service, not the spool, rejects bytes
// that do not match. A service that ignores that header would store them, which
// is why the default asks the service first.
type S3DirectAdd int

const (
	// S3DirectAddProbe checks, on the first Add that could stream or the first
	// presigned upload, that the service rejects a PUT whose
	// x-amz-checksum-sha256 is wrong and accepts one whose checksum is right.
	// Others wait for the answer. A service that passed is not asked again. One
	// that did not is, at most once a minute or when [S3Stores.CheckPresign]
	// asks, and one that gave no answer is by the next that needs it; until
	// then Adds spool.
	S3DirectAddProbe S3DirectAdd = iota
	// S3DirectAddAlways streams without checking the service.
	S3DirectAddAlways
	// S3DirectAddNever always spools.
	S3DirectAddNever
)

// S3Stores is a content-addressable [Stores] backed by a single S3 bucket.
type S3Stores struct {
	stage         StageConfig
	stagePartSize int64
	spoolDir      string
	directAdd     S3DirectAdd
	checksums     *checksumProbe
	cl            *http.Client
	signer        signer
	scheme        string
	host          string
	pubScheme     string // scheme for presigned (client-facing) URLs
	pubHost       string // host for presigned (client-facing) URLs
	bucket        string
	prefix        string
	pathStyle     bool
}

// NewS3Stores builds an [S3Stores] from cfg.
func NewS3Stores(cfg S3Config) (*S3Stores, error) {
	if cfg.StagePartSize == 0 {
		cfg.StagePartSize = 16 << 20
	}
	if cfg.StagePartSize < 5<<20 || cfg.StagePartSize > 5<<30 {
		return nil, fmt.Errorf("S3 stage part size must be between 5MiB and 5GiB")
	}
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket is required")
	}
	if cfg.DirectAdd < S3DirectAddProbe || cfg.DirectAdd > S3DirectAddNever {
		return nil, fmt.Errorf("s3: invalid direct add mode %d", cfg.DirectAdd)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	scheme := "https"
	host := "s3." + cfg.Region + ".amazonaws.com"
	if cfg.Endpoint != "" {
		u, err := parseEndpoint(cfg.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("s3: parse endpoint: %w", err)
		}
		scheme, host = u.Scheme, u.Host
	}

	pubScheme, pubHost := scheme, host
	if cfg.PublicEndpoint != "" {
		u, err := parseEndpoint(cfg.PublicEndpoint)
		if err != nil {
			return nil, fmt.Errorf("s3: parse public endpoint: %w", err)
		}
		pubScheme, pubHost = u.Scheme, u.Host
	}

	cl := cfg.Client
	if cl == nil {
		cl = http.DefaultClient
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	prefix := cfg.Prefix
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	return &S3Stores{
		stage:         cfg.Stage.normalized(),
		stagePartSize: cfg.StagePartSize,
		spoolDir:      cfg.SpoolDir,
		directAdd:     cfg.DirectAdd,
		checksums:     &checksumProbe{},
		cl:            cl,
		signer:        signer{creds: cfg.Credentials, region: cfg.Region, service: "s3", now: now},
		scheme:        scheme,
		host:          host,
		pubScheme:     pubScheme,
		pubHost:       pubHost,
		bucket:        cfg.Bucket,
		prefix:        prefix,
		pathStyle:     cfg.UsePathStyle,
	}, nil
}

// parseEndpoint parses an S3 endpoint URL, tolerating a bare "host:port" without
// a scheme by assuming https. This covers both "localhost:9000" (which url.Parse
// accepts with an empty Host) and "10.0.0.5:9000" (which url.Parse rejects because
// a numeric IP is not a valid scheme), so any scheme-less host:port works.
func parseEndpoint(s string) (*url.URL, error) {
	if u, err := url.Parse(s); err == nil && u.Host != "" {
		return u, nil
	}
	return url.Parse("https://" + s)
}

func (s *S3Stores) Use(id string) Store {
	return &S3Store{stores: s, id: id}
}

func (s *S3Stores) blobKey(d Digest) string {
	return s.prefix + "blob/" + d.Algorithm().String() + "/" + d.Encoded()
}

func (s *S3Stores) refKey(d Digest, id string) string {
	return s.refPrefix(id) + d.Algorithm().String() + "/" + d.Encoded()
}

// uploadKey is where a client's upload of d for the store id goes; see
// [S3Store.PresignUpload].
func (s *S3Stores) uploadKey(d Digest, id string) string {
	return s.uploadPrefix(id) + d.Algorithm().String() + "/" + d.Encoded()
}

// uploadPrefix is the listing prefix that holds every upload of one namespace.
func (s *S3Stores) uploadPrefix(id string) string {
	return s.prefix + "up/" + namespaceSegment(id) + "/"
}

// refPrefix is the listing prefix that holds every reference of one namespace.
func (s *S3Stores) refPrefix(id string) string {
	return s.prefix + "refs/" + namespaceSegment(id) + "/"
}

// presignGet builds a presigned GET URL for an in-bucket key, valid for ttl. It
// uses the public endpoint so the URL is reachable directly by clients, and it
// signs the exact host+path the client will request.
func (s *S3Stores) presignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.presign(ctx, http.MethodGet, key, nil, ttl)
}

// presign builds a presigned URL for method on an in-bucket key, valid for
// ttl, as [S3Stores.presignGet] does, signing header as well: the request is
// refused unless it carries each of them with exactly its value.
func (s *S3Stores) presign(ctx context.Context, method, key string, header http.Header, ttl time.Duration) (string, error) {
	scheme, host := s.pubScheme, s.pubHost
	rawPath := "/" + key
	if s.pathStyle {
		rawPath = "/" + s.bucket + "/" + key
	} else {
		host = s.bucket + "." + host
	}
	var signed map[string]string
	if len(header) > 0 {
		signed = make(map[string]string, len(header))
		for name, values := range header {
			signed[strings.ToLower(name)] = strings.Join(values, ",")
		}
	}
	canonicalURI := awsURIEncode(rawPath, false)
	query, err := s.signer.presignQueryHeaders(ctx, method, canonicalURI, host, signed, ttl)
	if err != nil {
		return "", err
	}
	return scheme + "://" + host + canonicalURI + "?" + query, nil
}

// newRequest builds an unsigned request for an in-bucket key ("" addresses the
// bucket itself, used for listing). It sets Opaque and RawQuery to their
// SigV4-encoded forms so the signed request line matches the wire exactly.
func (s *S3Stores) newRequest(ctx context.Context, method, key string, query url.Values, body io.Reader) (*http.Request, error) {
	rawPath := "/" + key
	host := s.host
	if s.pathStyle {
		rawPath = "/" + s.bucket + "/" + key
	} else {
		host = s.bucket + "." + s.host
	}

	req, err := http.NewRequestWithContext(ctx, method, s.scheme+"://"+host+"/", body)
	if err != nil {
		return nil, err
	}
	req.URL.Opaque = awsURIEncode(rawPath, false)
	if len(query) > 0 {
		req.URL.RawQuery = canonicalQuery(query)
	}
	return req, nil
}

// send signs and dispatches req.
func (s *S3Stores) send(req *http.Request, payloadHash string) (*http.Response, error) {
	setPutChecksum(req, payloadHash)
	if err := s.signer.sign(req, payloadHash); err != nil {
		return nil, err
	}
	return s.cl.Do(req)
}

// setPutChecksum gives a PutObject whose body's SHA-256 is its signed payload
// hash that hash as x-amz-checksum-sha256 too, unless it carries a checksum of
// its own. A bucket with Object Lock refuses a PutObject with neither
// Content-MD5 nor an x-amz-checksum-* header, and a marker or a spooled blob
// otherwise has neither. A copy has no body, and a part of a multipart upload
// may carry a checksum only if the upload was created with its algorithm.
func setPutChecksum(req *http.Request, payloadHash string) {
	if req.Method != http.MethodPut || len(payloadHash) != sha256.Size*2 ||
		req.Header.Get("X-Amz-Copy-Source") != "" || req.Header.Get("Content-MD5") != "" ||
		strings.Contains(req.URL.RawQuery, "uploadId=") {
		return
	}
	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-checksum-") {
			return
		}
	}
	sum, err := hex.DecodeString(payloadHash)
	if err != nil {
		return
	}
	req.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sum))
}

// head issues a HEAD for key. It returns the response (caller closes Body) on
// 200, [ErrNotExist] on 404, and a descriptive error otherwise.
func (s *S3Stores) head(ctx context.Context, key string) (*http.Response, error) {
	req, err := s.newRequest(ctx, http.MethodHead, key, nil, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.send(req, emptyPayloadHash)
	if err != nil {
		return nil, err
	}
	switch res.StatusCode {
	case http.StatusOK:
		return res, nil
	case http.StatusNotFound:
		res.Body.Close()
		return nil, ErrNotExist
	default:
		defer res.Body.Close()
		return nil, statusError("head", res)
	}
}

// exists reports whether key is present, mapping 404 to (false, nil).
// headBlob is a HEAD of the bytes of d, and the key they are under: blob/, or
// trash/ while a reclaim has put them aside -- which a reference an Add wrote
// as the reclaim ran still reads. See [S3Stores.Reclaim].
func (s *S3Stores) headBlob(ctx context.Context, d Digest) (string, *http.Response, error) {
	key := s.blobKey(d)
	res, err := s.head(ctx, key)
	if !errors.Is(err, ErrNotExist) {
		return key, res, err
	}

	key = s.trashKey(d)
	res, err = s.head(ctx, key)
	return key, res, err
}

func (s *S3Stores) exists(ctx context.Context, key string) (bool, error) {
	res, err := s.head(ctx, key)
	if err != nil {
		if errors.Is(err, ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	res.Body.Close()
	return true, nil
}

// putObject uploads size bytes of body to key, signed with payloadHash (see
// [signer.sign]). A non-nil checksum is sent as x-amz-checksum-sha256, for the
// service to check the body against. The caller closes the response body.
func (s *S3Stores) putObject(ctx context.Context, key string, body io.Reader, size int64, payloadHash string, checksum []byte) (*http.Response, error) {
	req, err := s.newRequest(ctx, http.MethodPut, key, nil, body)
	if err != nil {
		// Close it as the transport would have.
		if c, ok := body.(io.Closer); ok {
			c.Close()
		}
		return nil, err
	}
	req.ContentLength = size
	if size == 0 && req.Body != nil && req.Body != http.NoBody {
		// net/http reads a zero ContentLength with a body other than NoBody
		// as a length it does not know and sends a PUT chunked, which S3
		// and MinIO refuse with 411. Nothing is to be read: send NoBody, so
		// that Content-Length: 0 goes out, and close body as the transport
		// would have.
		req.Body.Close()
		req.Body, req.GetBody = http.NoBody, nil
	}
	if checksum != nil {
		req.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(checksum))
	}
	return s.send(req, payloadHash)
}

// putBlob uploads the shared blob and returns its strong ETag, if the service
// gave one. See [S3Stores.putObject] for payloadHash and checksum.
func (s *S3Stores) putBlob(ctx context.Context, d Digest, body io.Reader, size int64, payloadHash string, checksum []byte) (string, error) {
	res, err := s.putObject(ctx, s.blobKey(d), body, size, payloadHash, checksum)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return "", statusError("put blob", res)
	}
	return strongETag(res.Header.Get("ETag")), nil
}

// putRef writes the per-store reference marker with labels and size in its
// metadata. The marker overwrites any previous one, so it doubles as the Label
// operation.
func (s *S3Stores) putRef(ctx context.Context, d Digest, id string, labels Labels, size int64) error {
	req, err := s.newRequest(ctx, http.MethodPut, s.refKey(d, id), nil, nil)
	if err != nil {
		return err
	}
	req.ContentLength = 0
	setLabelMeta(req.Header, labels)
	req.Header.Set(metaPrefix+metaSizeKey, strconv.FormatInt(size, 10))

	res, err := s.send(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return statusError("put ref", res)
	}
	return nil
}

// deleteKey removes key. A missing key is not an error.
func (s *S3Stores) deleteKey(ctx context.Context, key string) error {
	return s.deleteKeyIf(ctx, key, "")
}

// deleteKeyIf removes key if its ETag is etag; an empty etag removes it
// regardless. A missing key is not an error.
func (s *S3Stores) deleteKeyIf(ctx context.Context, key, etag string) error {
	req, err := s.newRequest(ctx, http.MethodDelete, key, nil, nil)
	if err != nil {
		return err
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	res, err := s.send(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return statusError("delete", res)
	}
}

// S3Store is a single namespaced store within an [S3Stores].
type S3Store struct {
	stores *S3Stores
	id     string
}

// Add stores r under m.Digest, or under the digest it computes when that is
// empty. With a digest given, content the bucket already holds is read only to
// verify it, and a sha256 blob with a positive m.Size may be streamed straight
// to the bucket (see [S3DirectAdd]), where an m.Size that is not r's length
// fails as [ErrDigestMismatch]. Anything else is spooled first; see
// [S3Config.SpoolDir].
func (s *S3Store) Add(ctx context.Context, m Meta, r io.Reader) (Meta, error) {
	g := s.stores
	if m.Digest == "" {
		return s.spool(ctx, m, Canonical, r)
	}

	d, err := m.Digest.Sanitize()
	if err != nil {
		return m, err
	}
	m.Digest = d

	// Duplicate check is scoped to this store: only its reference counts.
	if ok, err := g.exists(ctx, g.refKey(d, s.id)); err != nil {
		return m, err
	} else if ok {
		return m, ErrAlreadyExists
	}

	// Content already present from another store is not uploaded again, so it
	// is not spooled either: r is read only to verify it.
	if ok, err := g.exists(ctx, g.blobKey(d)); err != nil {
		return m, err
	} else if ok {
		v := newVerifyReader(r, d.Algorithm())
		if _, err := io.Copy(io.Discard, v); err != nil {
			return m, fmt.Errorf("read blob: %w", err)
		}
		if v.sum() != d {
			return m, ErrDigestMismatch
		}
		return s.addRef(ctx, m, v.n)
	}

	if d.Algorithm() == digest.SHA256 && m.Size > 0 && g.streams(ctx) {
		return s.stream(ctx, m, r)
	}
	return s.spool(ctx, m, d.Algorithm(), r)
}

// stream uploads r straight to the blob key as UNSIGNED-PAYLOAD, leaving it to
// the service to refuse a body whose SHA-256 is not m.Digest's.
func (s *S3Store) stream(ctx context.Context, m Meta, r io.Reader) (Meta, error) {
	g := s.stores
	d := m.Digest
	sum, err := hex.DecodeString(d.Encoded())
	if err != nil {
		return m, err
	}

	v := newVerifyReader(r, digest.SHA256)
	body := &notifyCloser{Reader: io.LimitReader(v, m.Size), done: make(chan struct{})}
	etag, err := g.putBlob(ctx, d, body, m.Size, unsignedPayload, sum)
	// The transport may still be reading the body when it returns; it stops
	// once it closes it.
	<-body.done
	if v.err != nil && v.err != io.EOF {
		return m, fmt.Errorf("read blob: %w", v.err)
	}
	if v.n < m.Size && v.err == io.EOF {
		return m, ErrDigestMismatch
	}
	if err != nil {
		if v.n == m.Size && v.sum() != d {
			// Refused for its checksum.
			return m, ErrDigestMismatch
		}
		return m, err
	}
	if v.sum() != d {
		// Stored even though it does not match: the service ignores the
		// checksum. Take the object back, and spool from now on.
		g.checksums.ignored()
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.stage.OperationTimeout)
		defer cancel()
		g.deleteKeyIf(cleanup, g.blobKey(d), etag)
		return m, ErrDigestMismatch
	}

	// The service took m.Size bytes, so r must end there.
	var b [1]byte
	if n, err := io.ReadFull(r, b[:]); n > 0 {
		return m, ErrDigestMismatch
	} else if err != io.EOF {
		return m, fmt.Errorf("read blob: %w", err)
	}
	return s.addRef(ctx, m, m.Size)
}

// spool buffers r to a temp file while computing the blob digest with algo and
// the SHA-256 payload hash required for signing, then uploads it.
func (s *S3Store) spool(ctx context.Context, m Meta, algo digest.Algorithm, r io.Reader) (Meta, error) {
	g := s.stores

	// See [S3Config.SpoolDir] for where.
	dir := g.spoolDir
	if dir == "" {
		dir = os.TempDir()
	}
	tf, err := os.CreateTemp(dir, "flob-s3-*")
	if err != nil {
		return m, fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tp := tf.Name()
	defer os.Remove(tp)
	defer tf.Close()

	h := algo.Hash()
	payloadHash := h
	w := io.MultiWriter(tf, h)
	if algo != Canonical {
		payloadHash = Canonical.Hash()
		w = io.MultiWriter(tf, h, payloadHash)
	}
	n, err := io.Copy(w, r)
	if err != nil {
		return m, fmt.Errorf("buffer blob: %w", err)
	}
	m.Size = n

	d := Digest(fmt.Sprintf("%s:%x", algo, h.Sum(nil)))
	if m.Digest == "" {
		m.Digest = d
		if ok, err := g.exists(ctx, g.refKey(d, s.id)); err != nil {
			return m, err
		} else if ok {
			return m, ErrAlreadyExists
		}
	} else if m.Digest != d {
		return m, ErrDigestMismatch
	}

	// Ensure the shared blob exists. HEAD first so content already present from
	// another store is not re-uploaded.
	if ok, err := g.exists(ctx, g.blobKey(d)); err != nil {
		return m, err
	} else if !ok {
		if _, err := tf.Seek(0, io.SeekStart); err != nil {
			return m, fmt.Errorf("seek temp: %w", err)
		}
		if _, err := g.putBlob(ctx, d, tf, n, fmt.Sprintf("%x", payloadHash.Sum(nil)), nil); err != nil {
			return m, err
		}
	}
	return s.addRef(ctx, m, n)
}

// addRef writes this store's reference to the blob m.Digest, size bytes long.
func (s *S3Store) addRef(ctx context.Context, m Meta, size int64) (Meta, error) {
	m.Size = size
	if err := s.stores.putRef(ctx, m.Digest, s.id, m.Labels, size); err != nil {
		return m, err
	}
	return m.Clone(), nil
}

// verifyReader hashes and counts what is read through it, and keeps the first
// error its source returned.
type verifyReader struct {
	r    io.Reader
	algo digest.Algorithm
	h    hash.Hash
	n    int64
	err  error
}

func newVerifyReader(r io.Reader, algo digest.Algorithm) *verifyReader {
	return &verifyReader{r: r, algo: algo, h: algo.Hash()}
}

func (v *verifyReader) Read(b []byte) (int, error) {
	n, err := v.r.Read(b)
	v.h.Write(b[:n])
	v.n += int64(n)
	if err != nil && v.err == nil {
		v.err = err
	}
	return n, err
}

// sum is the digest of what has been read.
func (v *verifyReader) sum() Digest {
	return Digest(fmt.Sprintf("%s:%x", v.algo, v.h.Sum(nil)))
}

// notifyCloser closes done when it is closed.
type notifyCloser struct {
	io.Reader
	once sync.Once
	done chan struct{}
}

func (c *notifyCloser) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

// How long a service that was found not to check x-amz-checksum-sha256 is taken
// at its word before it is asked again, and how long one ask may take.
const (
	s3ProbeAgain   = time.Minute
	s3ProbeTimeout = 30 * time.Second
)

// checksumProbe remembers whether the service checks x-amz-checksum-sha256, and
// why not.
type checksumProbe struct {
	mu sync.Mutex
	// run is the ask under way, nil when there is none.
	run *checksumProbeRun
	// checks is that the service was shown to check. It stands.
	checks bool
	// refused is why the service was not shown to check, as of asked. It is
	// asked again after s3ProbeAgain: a right that was missing may be given.
	refused error
	asked   time.Time
	// stored is that the service stored a body its checksum did not match. It
	// stands whatever a probe says: one that passed is what let that body be
	// sent.
	stored error
}

// checksumProbeRun is one ask, shared by every caller that waits for it; err is
// its answer once done is closed.
type checksumProbeRun struct {
	done chan struct{}
	err  error
}

// ignored records that the service stored a body its checksum did not match.
func (p *checksumProbe) ignored() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checks = false
	p.stored = fmt.Errorf("%w: the service stored a blob that does not match its x-amz-checksum-sha256", ErrPresignUnavailable)
}

// streams reports whether Add may stream a blob instead of spooling it; see
// [S3DirectAdd].
func (s *S3Stores) streams(ctx context.Context) bool {
	return s.checksChecksums(ctx, false) == nil
}

// CheckPresign implements [PresignChecker], for [S3Store.PresignAdd] and
// [S3Store.PresignUpload] alike: what [S3Config.DirectAdd] says, and with
// [S3DirectAddProbe] what the service answers the probe, asked anew unless it
// has passed. It says nothing of the credentials' rights to blob/ and up/: a
// URL signed by credentials that may not write there is refused by the service
// when it is used.
func (s *S3Stores) CheckPresign(ctx context.Context) error {
	return s.checksChecksums(ctx, true)
}

// checksChecksums is nil where the service is known to check
// x-amz-checksum-sha256, [ErrPresignUnavailable] with the cause where it is
// known not to have been shown to, and any other error where it gave no answer.
// A caller that arrives while the service is being asked waits for that answer.
// again asks a service that refused before without waiting for s3ProbeAgain.
func (s *S3Stores) checksChecksums(ctx context.Context, again bool) error {
	switch s.directAdd {
	case S3DirectAddAlways:
		return nil
	case S3DirectAddNever:
		return fmt.Errorf("%w: S3Config.DirectAdd is S3DirectAddNever", ErrPresignUnavailable)
	}

	p := s.checksums
	p.mu.Lock()
	switch {
	case p.stored != nil:
		defer p.mu.Unlock()
		return p.stored
	case p.checks:
		p.mu.Unlock()
		return nil
	case p.refused != nil && !again && s.signer.now().Before(p.asked.Add(s3ProbeAgain)):
		defer p.mu.Unlock()
		return p.refused
	}
	run := p.run
	if run == nil {
		run = &checksumProbeRun{done: make(chan struct{})}
		p.run = run
		// The answer is every waiting caller's, so it does not end with the
		// one that happened to ask first.
		go s.runProbe(context.WithoutCancel(ctx), run)
	}
	p.mu.Unlock()

	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runProbe asks the service and records what it answered.
func (s *S3Stores) runProbe(ctx context.Context, run *checksumProbeRun) {
	ctx, cancel := context.WithTimeout(ctx, s3ProbeTimeout)
	defer cancel()
	err := s.probeChecksums(ctx)

	p := s.checksums
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.stored != nil:
		err = p.stored
	case err == nil:
		p.checks, p.refused = true, nil
	case errors.Is(err, ErrPresignUnavailable):
		p.refused, p.asked = err, s.signer.now()
	}
	run.err = err
	p.run = nil
	close(run.done)
}

// probeKey is where [S3Stores.probeChecksums] writes; it holds nothing between
// probes.
func (s *S3Stores) probeKey() string {
	return s.prefix + "probe/checksum"
}

// probeChecksums asks the service whether it checks x-amz-checksum-sha256 on an
// UNSIGNED-PAYLOAD PUT: it must refuse a body whose checksum is wrong with 400,
// and store one whose checksum is right. Any other refusal is also a no, which
// is [ErrPresignUnavailable] with what the service said. Another error is for an
// answer it could not get: a failed request, a 5xx, or a 4xx that asks to try
// later. Deleting the probe object afterwards is only tidying: without
// permission to delete, it stays, and the answer stands.
func (s *S3Stores) probeChecksums(ctx context.Context) error {
	key := s.probeKey()
	body := []byte("flob checksum probe")
	put := func(sum [sha256.Size]byte) (int, error) {
		res, err := s.putObject(ctx, key, bytes.NewReader(body), int64(len(body)), unsignedPayload, sum[:])
		if err != nil {
			return 0, fmt.Errorf("s3 probe checksum: %w", err)
		}
		defer res.Body.Close()
		if res.StatusCode/100 == 2 {
			s.deleteKey(ctx, key)
			return res.StatusCode, nil
		}
		return res.StatusCode, statusError("probe checksum: PUT "+key, res)
	}
	refused := func(status int) bool {
		return status/100 == 4 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
	}

	switch status, err := put(sha256.Sum256(nil)); {
	case status/100 == 2:
		return fmt.Errorf("%w: the service does not check x-amz-checksum-sha256: it stored %s with a wrong one", ErrPresignUnavailable, key)
	case status == http.StatusBadRequest:
	case refused(status):
		return fmt.Errorf("%w: %w", ErrPresignUnavailable, err)
	default:
		return err
	}

	switch status, err := put(sha256.Sum256(body)); {
	case status/100 == 2:
		return nil
	case refused(status):
		return fmt.Errorf("%w: %w", ErrPresignUnavailable, err)
	default:
		return err
	}
}

func (s *S3Store) Stat(ctx context.Context, d Digest) (Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, ErrNotExist
	}

	res, err := s.stores.head(ctx, s.stores.refKey(d, s.id))
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	labels, size := metaToLabels(res.Header)
	return NewInfo(d, size, parseLastModified(res.Header), func(context.Context) (Labels, error) { return labels, nil }), nil
}

func (s *S3Store) Open(ctx context.Context, d Digest) (io.ReadSeekCloser, Info, error) {
	d, err := d.Sanitize()
	if err != nil {
		return nil, nil, ErrNotExist
	}

	// Gate on this store's reference for isolation, and read labels/size from it.
	hres, err := s.stores.head(ctx, s.stores.refKey(d, s.id))
	if err != nil {
		return nil, nil, err
	}
	labels, size := metaToLabels(hres.Header)
	added := parseLastModified(hres.Header)
	hres.Body.Close()

	// The reference authorizes access; a separate blob HEAD preserves Open's
	// missing-object check and captures its representation validator and size.
	key, blob, err := s.stores.headBlob(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	defer blob.Body.Close()
	if size < 0 || blob.ContentLength != size || !identityResponse(blob) {
		return nil, nil, fmt.Errorf("blob size %d disagrees with reference size %d", blob.ContentLength, size)
	}
	blobURL := responseURL(blob)
	reader := newHTTPRangeReader(ctx, size, blobURL, blobURL, blob.Header.Get("ETag"), true,
		func(ctx context.Context, _ string, offset int64, etag string) (*http.Response, error) {
			req, err := s.stores.newRequest(ctx, http.MethodGet, key, nil, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Accept-Encoding", "identity")
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, size-1))
			if etag != "" {
				req.Header.Set("If-Match", etag)
			}
			return s.stores.send(req, emptyPayloadHash)
		})
	return reader, NewInfo(d, size, added, func(context.Context) (Labels, error) { return labels, nil }), nil
}

// PresignOpen implements [Presigner]: it returns a short-lived direct download
// URL for the shared blob, gated on this store's reference marker so visibility
// isolation is preserved exactly as in [S3Store.Open].
func (s *S3Store) PresignOpen(ctx context.Context, d Digest, ttl time.Duration) (string, Meta, error) {
	d, err := d.Sanitize()
	if err != nil {
		return "", Meta{}, ErrNotExist
	}

	// The presigned URL points at the shared blob/ object, so this HEAD of the
	// per-store marker is what stops a store from handing out a URL for content
	// it never added.
	hres, err := s.stores.head(ctx, s.stores.refKey(d, s.id))
	if err != nil {
		return "", Meta{}, err
	}
	labels, size := metaToLabels(hres.Header)
	hres.Body.Close()

	key, blob, err := s.stores.headBlob(ctx, d)
	if err != nil {
		return "", Meta{}, err
	}
	blob.Body.Close()

	loc, err := s.stores.presignGet(ctx, key, ttl)
	if err != nil {
		return "", Meta{}, err
	}
	return loc, Meta{Digest: d, Size: size, Labels: labels}, nil
}

// s3PutLimit is the largest object one PUT stores, on AWS S3 and MinIO alike.
const s3PutLimit = 5 << 30

// PresignAdd implements [UploadPresigner]: a presigned PUT of blob/<algo>/<hex>
// from [S3Config.PublicEndpoint], whose signature covers x-amz-checksum-sha256
// (d, in base64), content-length (size), content-type and If-None-Match: *.
// The service refuses other bytes, or more or fewer of them, under the digest's
// key, and a PUT onto a blob already there; a client that is answered 412 has
// been beaten to the upload, which is done. One PUT, so no multipart: a
// multipart object's checksum is of its parts' checksums, not of its content.
//
// It is issued only where the service was shown to check the checksum, as
// [S3DirectAdd] decides for Add: [S3DirectAddAlways], or [S3DirectAddProbe]
// once the probe passed. A probe that has not run runs here first, and one that
// runs elsewhere is waited for; one the service refused, and
// [S3DirectAddNever], are [ErrPresignUnavailable] with the cause (see
// [S3Stores.CheckPresign]), and one that got no answer is its own error. A size
// over one PUT's limit is [ErrBlobTooLarge]: Add stores a blob with one PUT
// too.
//
// The upload writes no reference: [S3Store.LinkPool] does, and must within the
// reclaim's grace of the upload (see [Reclaimer]).
func (s *S3Store) PresignAdd(ctx context.Context, d Digest, size int64, ttl time.Duration) (PresignedUpload, error) {
	d, err := s.stores.presignable(ctx, "presign add", d, size)
	if err != nil {
		return PresignedUpload{}, err
	}

	g := s.stores
	if ok, err := g.exists(ctx, g.refKey(d, s.id)); err != nil {
		return PresignedUpload{}, err
	} else if ok {
		return PresignedUpload{}, ErrAlreadyExists
	}
	// blob/ only: a blob in trash/ is not one to link to (see LinkPool), and
	// an upload puts it back in blob/.
	if ok, err := g.exists(ctx, g.blobKey(d)); err != nil {
		return PresignedUpload{}, err
	} else if ok {
		return PresignedUpload{Pooled: true}, nil
	}

	header := uploadHeader(d, size)
	// So that the URL cannot replace how a blob other stores reference is
	// stored.
	header.Set("If-None-Match", "*")
	return g.presignUpload(ctx, g.blobKey(d), header, ttl)
}

// presignable is d sanitized, or why no upload of it size bytes long is
// issued; see [S3Store.PresignAdd].
func (s *S3Stores) presignable(ctx context.Context, op string, d Digest, size int64) (Digest, error) {
	d, err := d.Sanitize()
	if err != nil {
		return "", err
	}
	if d.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("%w: %s is not sha256", ErrPresignUnavailable, d.Algorithm())
	}
	if size < 0 {
		return "", fmt.Errorf("s3: %s: negative size %d", op, size)
	}
	if size > s3PutLimit {
		return "", fmt.Errorf("%w: %d bytes, and one PUT takes %d", ErrBlobTooLarge, size, int64(s3PutLimit))
	}
	if err := s.checksChecksums(ctx, false); err != nil {
		return "", err
	}
	return d, nil
}

// uploadHeader is what a presigned upload of the sha256 blob d, size bytes
// long, is signed over: its length, its content type, and its checksum, which
// the service checks the body against.
func uploadHeader(d Digest, size int64) http.Header {
	sum, _ := hex.DecodeString(d.Encoded())
	header := http.Header{}
	header.Set("Content-Length", strconv.FormatInt(size, 10))
	// Signed so the client cannot choose how the bucket serves the bytes to
	// everyone a PresignOpen sends there.
	header.Set("Content-Type", "application/octet-stream")
	header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sum))
	return header
}

// presignUpload is a presigned PUT of key that carries header.
func (s *S3Stores) presignUpload(ctx context.Context, key string, header http.Header, ttl time.Duration) (PresignedUpload, error) {
	loc, err := s.presign(ctx, http.MethodPut, key, header, ttl)
	if err != nil {
		return PresignedUpload{}, err
	}
	return PresignedUpload{Method: http.MethodPut, URL: loc, Header: header}, nil
}

// LinkPool implements [PoolLinker]: HEAD refs/<store>/... for a duplicate,
// HEAD blob/... for the blob and its size, then a conditional PUT of the
// reference as Add writes it.
//
// Only blob/ counts, not trash/: a blob a reclaim has put aside is taken for
// good by the next sweep unless a reference written before it was put aside
// reads it, and a reference written now, after, may be one that sweep does not
// see. [ErrNotExist] then, and the blob is uploaded again. A blob stored with a
// Content-Encoding, which [S3Store.Open] would not read, is refused too.
//
// This gives a store a reference to any blob in the bucket whose digest it
// knows, which [S3Store.Add] does not: see [PoolLinker].
func (s *S3Store) LinkPool(ctx context.Context, m Meta) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := m.Digest.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	g := s.stores
	if ok, err := g.exists(ctx, g.refKey(d, s.id)); err != nil {
		return Meta{Digest: d}, err
	} else if ok {
		return Meta{Digest: d}, ErrAlreadyExists
	}

	res, err := g.head(ctx, g.blobKey(d))
	if err != nil {
		return Meta{Digest: d}, err
	}
	size, plain := res.ContentLength, identityResponse(res)
	res.Body.Close()
	if size < 0 || !plain {
		return Meta{Digest: d}, fmt.Errorf("s3: blob %s is not stored as its plain bytes", d)
	}
	if m.Size > 0 && m.Size != size {
		return Meta{Digest: d}, ErrDigestMismatch
	}

	m = Meta{Digest: d, Labels: m.Labels, Size: size}
	req, err := g.newRequest(ctx, http.MethodPut, g.refKey(d, s.id), nil, nil)
	if err != nil {
		return Meta{Digest: d}, err
	}
	req.ContentLength = 0
	req.Header.Set("If-None-Match", "*")
	setLabelMeta(req.Header, m.Labels)
	req.Header.Set(metaPrefix+metaSizeKey, strconv.FormatInt(size, 10))
	res, err = g.send(req, emptyPayloadHash)
	if err != nil {
		return Meta{Digest: d}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if res.StatusCode/100 != 2 {
		return Meta{Digest: d}, statusError("link pool ref", res)
	}
	return m.Clone(), nil
}

// PresignUpload implements [NamespaceUploader]: the presigned PUT of
// [S3Store.PresignAdd], signed over the same checksum, length and content type,
// but of up/<store>/<algo>/<hex>, a key of this store's own, and without
// If-None-Match. A second PUT of the key can only store the same bytes again,
// so it is not refused: a client that sends them twice, or after another store
// did, is answered 200 both times. Issued where PresignAdd is.
//
// It reads only refs/<store>/..., for a duplicate: whatever blob/ holds, the
// client sends the bytes.
func (s *S3Store) PresignUpload(ctx context.Context, d Digest, size int64, ttl time.Duration) (PresignedUpload, error) {
	g := s.stores
	d, err := g.presignable(ctx, "presign upload", d, size)
	if err != nil {
		return PresignedUpload{}, err
	}
	if ok, err := g.exists(ctx, g.refKey(d, s.id)); err != nil {
		return PresignedUpload{}, err
	} else if ok {
		return PresignedUpload{}, ErrAlreadyExists
	}
	return g.presignUpload(ctx, g.uploadKey(d, s.id), uploadHeader(d, size), ttl)
}

// TakeUpload implements [NamespaceUploader]: HEAD up/<store>/... for the
// upload and its size, HEAD blob/... and, when that is missing, a copy of the
// upload to it inside the bucket, a conditional PUT of the reference as
// [S3Store.LinkPool] writes it, and a DELETE of the upload.
//
// # What is checked, and what is trusted
//
// That the upload holds the digest's bytes is the service's check, as it is for
// PresignAdd: up/ keys are written by holders of a URL from PresignUpload, each
// signed over the digest's SHA-256 in x-amz-checksum-sha256 and issued only
// where the service was shown to refuse a body that does not match it, and by
// nothing else flob does. The key is the digest. The HEAD asks for the stored
// checksum too (x-amz-checksum-mode: ENABLED); a service that answers one
// that is not the digest's -- something else wrote the key -- is
// [ErrDigestMismatch], and one that answers none is trusted on the above.
//
// The copy replaces the upload's metadata with Content-Type:
// application/octet-stream and nothing else, so a Content-Encoding or
// Cache-Control the client added unsigned does not reach blob/, which other
// stores read.
//
// # Requests
//
// Nothing reads refs/ before the reference is written: its If-None-Match
// answers a duplicate. The HEAD of blob/ is there so that a blob the pool
// already has is not copied again: a HEAD is a cheaper request than a copy, and
// a copy would rewrite an object other stores are reading. The copy carries
// If-None-Match: * as well, which AWS S3 answers 412 when another take or Add
// got there first, and which a service that ignores it, as MinIO does, answers
// by storing the same bytes. The upload is deleted inline once the reference is
// written, and a failure to delete it does not fail the take: what is left is
// removed by the next take of it, or by a reclaim once it is older than grace.
//
// # Partial failure
//
// Every step can be repeated. A take that copied and stopped leaves blob/
// unreferenced and the upload where it was, and the next take skips the copy;
// one that wrote the reference and stopped leaves the upload, which the next
// take answers [ErrAlreadyExists] for and deletes. One reference key per store
// and digest means a store never references a blob twice. Of two takes at once,
// one writes the reference and the other is [ErrAlreadyExists], or
// [ErrNotExist] when the first has already deleted the upload.
//
// A blob a reclaim has put in trash/ is not in blob/, so it is copied there from
// the upload; a blob/ that a reclaim puts aside after the HEAD found it is the
// race [S3Store.Add] has, and is read from trash/ and put back as it is for
// Add, so long as the take is within grace.
func (s *S3Store) TakeUpload(ctx context.Context, m Meta) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := m.Digest.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	g := s.stores
	up := g.uploadKey(d, s.id)

	req, err := g.newRequest(ctx, http.MethodHead, up, nil, nil)
	if err != nil {
		return Meta{Digest: d}, err
	}
	req.Header.Set("X-Amz-Checksum-Mode", "ENABLED")
	// Its length as stored, whatever Content-Encoding the client gave it;
	// the copy drops that.
	req.Header.Set("Accept-Encoding", "identity")
	res, err := g.send(req, emptyPayloadHash)
	if err != nil {
		return Meta{Digest: d}, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return Meta{Digest: d}, ErrNotExist
	case res.StatusCode != http.StatusOK:
		return Meta{Digest: d}, statusError("head upload", res)
	}
	size := res.ContentLength
	if size < 0 {
		return Meta{Digest: d}, fmt.Errorf("s3: upload of %s has no length", d)
	}
	if sum := res.Header.Get("X-Amz-Checksum-Sha256"); sum != "" {
		if want, _ := hex.DecodeString(d.Encoded()); sum != base64.StdEncoding.EncodeToString(want) {
			return Meta{Digest: d}, ErrDigestMismatch
		}
	}
	if m.Size > 0 && m.Size != size {
		return Meta{Digest: d}, ErrDigestMismatch
	}

	if ok, err := g.exists(ctx, g.blobKey(d)); err != nil {
		return Meta{Digest: d}, err
	} else if !ok {
		if err := g.copyUpload(ctx, d, up, size); err != nil {
			return Meta{Digest: d}, err
		}
	}

	m = Meta{Digest: d, Labels: m.Labels, Size: size}
	req, err = g.newRequest(ctx, http.MethodPut, g.refKey(d, s.id), nil, nil)
	if err != nil {
		return Meta{Digest: d}, err
	}
	req.ContentLength = 0
	req.Header.Set("If-None-Match", "*")
	setLabelMeta(req.Header, m.Labels)
	req.Header.Set(metaPrefix+metaSizeKey, strconv.FormatInt(size, 10))
	res, err = g.send(req, emptyPayloadHash)
	if err != nil {
		return Meta{Digest: d}, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusPreconditionFailed:
		err = ErrAlreadyExists
	case res.StatusCode/100 != 2:
		return Meta{Digest: d}, statusError("take upload ref", res)
	}

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.stage.OperationTimeout)
	defer cancel()
	g.deleteKey(cleanup, up)
	if err != nil {
		return Meta{Digest: d}, err
	}
	return m.Clone(), nil
}

// copyUpload copies the upload at src, size bytes of d, to blob/ inside the
// bucket, with no metadata but its content type; see [S3Store.TakeUpload]. An
// upload that is gone is [ErrNotExist], and a blob/ already there is done.
func (s *S3Stores) copyUpload(ctx context.Context, d Digest, src string, size int64) error {
	dst := s.blobKey(d)
	if size > s3CopyLimit {
		// Not reached from PresignUpload, which is one PUT; a multipart
		// upload is created with no metadata to replace.
		return s.copyParts(ctx, dst, src, size)
	}

	req, err := s.newRequest(ctx, http.MethodPut, dst, nil, nil)
	if err != nil {
		return err
	}
	req.ContentLength = 0
	req.Header.Set("X-Amz-Copy-Source", awsURIEncode("/"+s.bucket+"/"+src, false))
	req.Header.Set("X-Amz-Metadata-Directive", "REPLACE")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("If-None-Match", "*")
	res, err := s.send(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusPreconditionFailed:
		return nil
	case res.StatusCode == http.StatusNotFound:
		return ErrNotExist
	case res.StatusCode/100 != 2:
		return statusError("copy upload", res)
	}
	return copyResult(res.Body)
}

func (s *S3Store) Label(ctx context.Context, d Digest, labels Labels) error {
	d, err := d.Sanitize()
	if err != nil {
		return ErrNotExist
	}

	// Existence is defined by this store's reference; read its size so the
	// rewritten marker keeps it.
	hres, err := s.stores.head(ctx, s.stores.refKey(d, s.id))
	if err != nil {
		return err
	}
	_, size := metaToLabels(hres.Header)
	hres.Body.Close()

	return s.stores.putRef(ctx, d, s.id, labels, size)
}

// DropUploads implements [NamespaceUploader]: it lists up/<store>/ and deletes
// every key there.
func (s *S3Store) DropUploads(ctx context.Context) error {
	// Listed whole before anything is deleted, so that no page is read of a
	// listing that is changing.
	var keys []string
	for entry, err := range s.stores.listRefs(ctx, s.stores.uploadPrefix(s.id), "") {
		if err != nil {
			return err
		}
		keys = append(keys, entry.Key)
	}
	for _, key := range keys {
		if err := s.stores.deleteKey(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// Erase removes this store's reference to d and its upload of d that was not
// taken, if there is one, so that a [S3Store.TakeUpload] after it finds nothing.
// A URL from [S3Store.PresignUpload] that has not expired still puts the bytes
// back in up/. Both are tried; an error is of either.
func (s *S3Store) Erase(ctx context.Context, d Digest) error {
	d, err := d.Sanitize()
	if err != nil {
		// An invalid digest cannot correspond to any stored blob; Erase never
		// reports "not exist", so treat it as a successful no-op.
		return nil
	}

	// The upload first: a take that is running and has not found it yet then
	// finds nothing, and the reference of one that has is removed below if it
	// is written by then.
	dropped := s.stores.deleteKey(ctx, s.stores.uploadKey(d, s.id))

	// Of the pool, remove only this store's reference. The shared blob is
	// deliberately NOT reclaimed here.
	//
	// S3 has no atomic "delete this object only if no other object references
	// it". An inline reclamation (LIST refs -> if none, DELETE blob) is a
	// check-then-act that cannot be made safe without a lock: a concurrent Add
	// for the same digest in another store may have already observed the blob
	// (HEAD 200) and skipped its upload but not yet written its reference marker,
	// so the LIST sees zero references and the DELETE destroys content that the
	// in-flight Add is about to (successfully) return. Because the marker is an
	// empty pointer object — unlike the OS backend's per-store hard link, which
	// physically holds the bytes — that content would be lost, not merely
	// unlinked. Reclaiming here would therefore violate the "correctness is
	// preserved; only reclaimable disk space is at risk" invariant.
	//
	// Reclamation is instead the sweep [S3Stores.Reclaim], which puts a blob
	// nothing references aside before it removes it, so that a reference such
	// an Add writes meanwhile still reads; see s3.md.
	return errors.Join(dropped, s.stores.deleteKey(ctx, s.stores.refKey(d, s.id)))
}

// setLabelMeta writes each label as an x-amz-meta-<key> header. Multi-valued
// labels are joined with "," (HTTP list semantics); values must be US-ASCII and
// the combined metadata must stay under S3's 2 KiB limit.
func setLabelMeta(h http.Header, labels Labels) {
	for key, values := range labels {
		if key == "" {
			continue
		}
		h.Set(metaPrefix+key, strings.Join(values, ","))
	}
}

// metaToLabels reconstructs labels and the blob size from response headers,
// stripping the x-amz-meta- prefix and consuming the reserved size entry.
func metaToLabels(h http.Header) (Labels, int64) {
	var labels Labels
	var size int64
	for name, values := range h {
		rest, ok := strings.CutPrefix(name, metaPrefix)
		if !ok {
			continue
		}
		if strings.EqualFold(rest, metaSizeKey) {
			if len(values) > 0 {
				size, _ = strconv.ParseInt(values[0], 10, 64)
			}
			continue
		}
		if labels == nil {
			labels = make(Labels)
		}
		labels[rest] = append(labels[rest], values...)
	}
	return labels, size
}

// canonicalQuery renders q as a SigV4 canonical query string: entries encoded and
// sorted by key then value.
func canonicalQuery(q url.Values) string {
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(q))
	for k, vs := range q {
		for _, v := range vs {
			pairs = append(pairs, kv{awsURIEncode(k, true), awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// statusError builds an error from a non-2xx S3 response, including a snippet of
// the body (S3 returns an XML <Error> document).
func statusError(op string, res *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return fmt.Errorf("s3 %s: %s", op, res.Status)
	}
	return fmt.Errorf("s3 %s: %s: %s", op, res.Status, msg)
}

var _ Linker = (*S3Store)(nil)

// Link creates a reference to a blob visible in from without transferring its
// content. Both namespaces must belong to the same S3Stores instance.
func (s *S3Store) Link(ctx context.Context, d Digest, from Store) (Meta, error) {
	if err := ctx.Err(); err != nil {
		return Meta{}, err
	}
	d, err := d.Sanitize()
	if err != nil {
		return Meta{}, err
	}
	source, ok := unwrapLinkSource(from).(*S3Store)
	if !ok || source == nil || source.stores != s.stores {
		return Meta{}, ErrIncompatibleStore
	}
	// Check the source namespace, not merely the shared blob's existence.
	res, err := s.stores.head(ctx, s.stores.refKey(d, source.id))
	if err != nil {
		return Meta{}, err
	}
	labels, size := metaToLabels(res.Header)
	res.Body.Close()
	m := Meta{Digest: d, Labels: labels, Size: size}
	req, err := s.stores.newRequest(ctx, http.MethodPut, s.stores.refKey(d, s.id), nil, nil)
	if err != nil {
		return m, err
	}
	req.ContentLength = 0
	req.Header.Set("If-None-Match", "*")
	setLabelMeta(req.Header, labels)
	req.Header.Set(metaPrefix+metaSizeKey, strconv.FormatInt(size, 10))
	res, err = s.stores.send(req, emptyPayloadHash)
	if err != nil {
		return m, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusPreconditionFailed {
		return Meta{Digest: d}, ErrAlreadyExists
	}
	if res.StatusCode/100 != 2 {
		// A concurrent delete can cause S3 to return 409. Surface it so callers may
		// retry the entire Link, including the source visibility check.
		return m, statusError("link ref", res)
	}
	return m.Clone(), nil
}

var _ Walker = (*S3Store)(nil)
var _ Namespacer = (*S3Stores)(nil)

type s3ListPage struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	EncodingType          string
	IsTruncated           bool
	NextContinuationToken string
	Contents              []s3ListedKey
	CommonPrefixes        []struct{ Prefix string }
}

// listRefs lists reference keys and their modification times under prefix without
// reading blob bodies or metadata. With a delimiter, it also yields the rolled-up
// common prefixes, which have no time.
func (s *S3Stores) listRefs(ctx context.Context, prefix, delimiter string) iter.Seq2[s3ListedKey, error] {
	return func(yield func(s3ListedKey, error) bool) {
		token := ""
		seen := map[string]bool{}
		for {
			if err := ctx.Err(); err != nil {
				yield(s3ListedKey{}, err)
				return
			}
			q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "encoding-type": {"url"}}
			if delimiter != "" {
				q.Set("delimiter", delimiter)
			}
			if token != "" {
				q.Set("continuation-token", token)
			}
			req, err := s.newRequest(ctx, http.MethodGet, "", q, nil)
			if err != nil {
				yield(s3ListedKey{}, err)
				return
			}
			res, err := s.send(req, emptyPayloadHash)
			if err != nil {
				yield(s3ListedKey{}, err)
				return
			}
			if res.StatusCode != http.StatusOK {
				err = statusError("list refs", res)
				res.Body.Close()
				yield(s3ListedKey{}, err)
				return
			}
			var page s3ListPage
			err = xml.NewDecoder(res.Body).Decode(&page)
			res.Body.Close()
			if err != nil {
				yield(s3ListedKey{}, fmt.Errorf("decode list refs: %w", err))
				return
			}
			if page.EncodingType != "" && page.EncodingType != "url" {
				yield(s3ListedKey{}, fmt.Errorf("unsupported list encoding %q", page.EncodingType))
				return
			}
			entries := page.Contents
			for _, common := range page.CommonPrefixes {
				entries = append(entries, s3ListedKey{Key: common.Prefix})
			}
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					yield(s3ListedKey{}, err)
					return
				}
				if page.EncodingType == "url" {
					entry.Key, err = url.PathUnescape(entry.Key)
					if err != nil {
						yield(s3ListedKey{}, fmt.Errorf("decode ref key: %w", err))
						return
					}
				}
				if !yield(entry, nil) {
					return
				}
				if err := ctx.Err(); err != nil {
					yield(s3ListedKey{}, err)
					return
				}
			}
			if !page.IsTruncated {
				return
			}
			token = page.NextContinuationToken
			if token == "" || seen[token] {
				yield(s3ListedKey{}, errors.New("invalid list continuation token"))
				return
			}
			seen[token] = true
		}
	}
}

func (s *S3Stores) parseRefKey(key string) (Digest, string, bool) {
	rest, ok := strings.CutPrefix(key, s.prefix+"refs/")
	if !ok {
		return "", "", false
	}
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) != 3 {
		return "", "", false
	}
	id, ok := refNamespace(parts[0])
	if !ok {
		return "", "", false
	}
	d, err := Digest(parts[1] + ":" + parts[2]).Sanitize()
	if err != nil || string(d) != parts[1]+":"+parts[2] {
		return "", "", false
	}
	return d, id, true
}

// refNamespace decodes a reference namespace segment, rejecting noncanonical
// encodings that would alias another namespace.
func refNamespace(segment string) (string, bool) {
	id, err := namespaceID(segment)
	return id, err == nil && namespaceSegment(id) == segment
}

// Walk lists only this namespace's reference prefix and issues no per-reference
// request. Each Info takes Added from the listing and issues one reference HEAD on
// its first Size or Labels call.
func (s *S3Store) Walk(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		for entry, err := range s.stores.listRefs(ctx, s.stores.refPrefix(s.id), "") {
			if err != nil {
				yield(nil, err)
				return
			}
			d, _, ok := s.stores.parseRefKey(entry.Key)
			if !ok {
				continue
			}
			if !yield(s.lazyInfo(d, entry.LastModified), nil) {
				return
			}
		}
	}
}

// lazyInfo shares one successful Stat among size, labels, and an addition time the
// listing did not report. NewLazyInfo serializes the loads, so stat needs no lock
// of its own.
func (s *S3Store) lazyInfo(d Digest, listed time.Time) Info {
	var stat Info
	load := func(ctx context.Context) (Info, error) {
		if stat == nil {
			info, err := s.Stat(ctx, d)
			if err != nil {
				return nil, err
			}
			stat = info
		}
		return stat, nil
	}
	return NewLazyInfo(d, func(ctx context.Context) (int64, error) {
		info, err := load(ctx)
		if err != nil {
			return 0, err
		}
		return info.Size(ctx)
	}, func(ctx context.Context) (time.Time, error) {
		if !listed.IsZero() {
			return listed, nil
		}
		info, err := load(ctx)
		if err != nil {
			return time.Time{}, err
		}
		return info.Added(ctx)
	}, func(ctx context.Context) (Labels, error) {
		info, err := load(ctx)
		if err != nil {
			return nil, err
		}
		return info.Labels(ctx)
	})
}

// Namespaces lists refs/ with a delimiter, reading one entry per namespace rather
// than one per reference.
func (s *S3Stores) Namespaces(ctx context.Context) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for entry, err := range s.listRefs(ctx, s.prefix+"refs/", "/") {
			if err != nil {
				yield("", err)
				return
			}
			segment, ok := strings.CutPrefix(entry.Key, s.prefix+"refs/")
			if !ok {
				continue
			}
			// Objects directly under refs/ are not namespace prefixes.
			if segment, ok = strings.CutSuffix(segment, "/"); !ok {
				continue
			}
			id, ok := refNamespace(segment)
			if !ok {
				continue
			}
			if !yield(id, nil) {
				return
			}
		}
	}
}

// S3 stages keep immutable chunks and a conditionally replaced manifest. The
// manifest ETag is the fencing token; a finite lease bounds abandoned operations.
const s3StageMaxParts = 10000

type s3StageChunk struct {
	Key  string
	Size int64
}
type s3StageManifest struct {
	stageRecord
	PartSize   int64
	Chunks     []s3StageChunk
	Lease      string
	LeaseUntil time.Time
	UploadID   string
}
type s3Stage struct {
	store *S3Store
	id    string
}

func (s *s3Stage) ID() string { return s.id }
func (s *s3Stage) prefix() string {
	return s.store.stores.prefix + "stages/" + namespaceSegment(s.store.id) + "/" + s.id + "/"
}
func (s *s3Stage) key() string { return s.prefix() + "manifest" }
func s3StageNonce() string     { var b [16]byte; rand.Read(b[:]); return fmt.Sprintf("%x", b) }
func (s *s3Stage) read(ctx context.Context) (*s3StageManifest, string, error) {
	g := s.store.stores
	req, err := g.newRequest(ctx, http.MethodGet, s.key(), nil, nil)
	if err != nil {
		return nil, "", err
	}
	res, err := g.send(req, emptyPayloadHash)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return nil, "", ErrNotExist
	}
	if res.StatusCode != 200 {
		return nil, "", statusError("read stage", res)
	}
	var m s3StageManifest
	data, err := io.ReadAll(io.LimitReader(res.Body, (16<<20)+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > 16<<20 {
		return nil, "", ErrStageFormat
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&m) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, "", ErrStageFormat
	}
	if m.validate() != nil || m.ID != s.id || m.Namespace != namespaceSegment(s.store.id) {
		return nil, "", ErrStageFormat
	}
	if m.PartSize < 5<<20 || m.PartSize > 5<<30 || len(m.Chunks) > s3StageMaxParts {
		return nil, "", ErrStageFormat
	}
	var total int64
	for i, c := range m.Chunks {
		if !strings.HasPrefix(c.Key, s.prefix()+"chunks/") || c.Size <= 0 || c.Size > m.PartSize || (i < len(m.Chunks)-1 && c.Size != m.PartSize) {
			return nil, "", ErrStageFormat
		}
		total += c.Size
	}
	if total != m.Offset {
		return nil, "", ErrStageFormat
	}
	etag := strongETag(res.Header.Get("ETag"))
	if etag == "" {
		return nil, "", ErrStageFormat
	}
	return &m, etag, nil
}
func (s *s3Stage) save(ctx context.Context, m *s3StageManifest, etag string) (string, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	g := s.store.stores
	req, err := g.newRequest(ctx, http.MethodPut, s.key(), nil, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	if etag == "" {
		req.Header.Set("If-None-Match", "*")
	} else {
		req.Header.Set("If-Match", etag)
	}
	res, err := g.send(req, fmt.Sprintf("%x", sha256.Sum256(data)))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode == 409 || res.StatusCode == 412 {
		return "", ErrStageConflict
	}
	if res.StatusCode/100 != 2 {
		return "", statusError("save stage", res)
	}
	next := strongETag(res.Header.Get("ETag"))
	if next == "" {
		return "", ErrStageFormat
	}
	return next, nil
}
func (s *s3Stage) acquire(ctx context.Context) (*s3StageManifest, string, error) {
	m, etag, err := s.read(ctx)
	if err != nil {
		return nil, "", err
	}
	now := s.store.stores.stage.clock()
	if m.Lease != "" && now.Before(m.LeaseUntil) {
		return nil, "", ErrStageConflict
	}
	m.Lease = s3StageNonce()
	m.LeaseUntil = now.Add(s.store.stores.stage.OperationTimeout)
	etag, err = s.save(ctx, m, etag)
	return m, etag, err
}
func (s *s3Stage) release(ctx context.Context, m *s3StageManifest, etag string) error {
	m.Lease = ""
	m.LeaseUntil = time.Time{}
	_, err := s.save(ctx, m, etag)
	return err
}
func (s *s3Stage) expired(m *s3StageManifest) bool {
	return !s.store.stores.stage.clock().Before(m.ExpiresAt)
}
func (s *S3Store) Begin(ctx context.Context, algo digest.Algorithm) (Stage, error) {
	ctx, cancel := context.WithTimeout(ctx, s.stores.stage.OperationTimeout)
	defer cancel()
	record, err := newStageRecord(s.id, algo, s.stores.stage)
	if err != nil {
		return nil, err
	}
	st := &s3Stage{store: s, id: record.ID}
	m := &s3StageManifest{stageRecord: record, PartSize: s.stores.stagePartSize}
	if _, err := st.save(ctx, m, ""); err != nil {
		return nil, err
	}
	return st, nil
}
func (s *S3Store) Resume(ctx context.Context, id string) (Stage, error) {
	ctx, cancel := context.WithTimeout(ctx, s.stores.stage.OperationTimeout)
	defer cancel()
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return nil, ErrNotExist
	}
	st := &s3Stage{store: s, id: id}
	m, _, err := st.read(ctx)
	if err != nil {
		return nil, err
	}
	if m.State != StageCommitting && st.expired(m) {
		return nil, ErrStageExpired
	}
	return st, nil
}
func (s *s3Stage) Stat(ctx context.Context) (StageInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s.store.stores.stage.OperationTimeout)
	defer cancel()
	m, _, err := s.read(ctx)
	if err != nil {
		return StageInfo{}, err
	}
	if m.State != StageCommitting && s.expired(m) {
		return StageInfo{}, ErrStageExpired
	}
	return StageInfo{Algorithm: m.Algorithm, Offset: m.Offset, State: m.State, ExpiresAt: m.ExpiresAt}, nil
}
func (s *s3Stage) Append(ctx context.Context, expected int64, r io.Reader) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.store.stores.stage.OperationTimeout)
	defer cancel()
	m, etag, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	released := false
	defer func() {
		if !released {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.store.stores.stage.OperationTimeout)
			defer cancel()
			s.release(cleanup, m, etag)
		}
	}()
	if m.State != StageActive {
		return m.Offset, ErrStageClosed
	}
	if s.expired(m) {
		return m.Offset, ErrStageExpired
	}
	if m.Offset != expected {
		return m.Offset, ErrOffsetMismatch
	}
	h, err := stageHashRestore(m.Algorithm, m.Hash)
	if err != nil {
		return m.Offset, err
	}
	chunks := append([]s3StageChunk(nil), m.Chunks...)
	var tail []byte
	if len(chunks) > 0 && chunks[len(chunks)-1].Size < m.PartSize {
		last := chunks[len(chunks)-1]
		chunks = chunks[:len(chunks)-1]
		req, e := s.store.stores.newRequest(ctx, http.MethodGet, last.Key, nil, nil)
		if e != nil {
			return m.Offset, e
		}
		res, e := s.store.stores.send(req, emptyPayloadHash)
		if e != nil {
			return m.Offset, e
		}
		if res.StatusCode != 200 {
			e = statusError("read stage tail", res)
			res.Body.Close()
			return m.Offset, e
		}
		tail, e = io.ReadAll(io.LimitReader(res.Body, m.PartSize))
		res.Body.Close()
		if e != nil {
			return m.Offset, e
		}
		if int64(len(tail)) != last.Size {
			return m.Offset, ErrStageFormat
		}
	}
	source := &s3StageInput{r: stageContextReader{ctx: ctx, r: r}}
	input := io.MultiReader(bytes.NewReader(tail), io.TeeReader(source, h))
	written := int64(0)
	buf := make([]byte, m.PartSize)
	for {
		n, e := io.ReadFull(input, buf)
		if source.err != nil {
			return m.Offset, source.err
		}
		if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
			return m.Offset, e
		}
		if err := ctx.Err(); err != nil {
			return m.Offset, err
		}
		if n > 0 {
			if len(chunks) >= s3StageMaxParts {
				return m.Offset, fmt.Errorf("S3 stage exceeds %d parts", s3StageMaxParts)
			}
			key := s.prefix() + "chunks/" + m.Lease + "/" + strconv.Itoa(len(chunks))
			req, err := s.store.stores.newRequest(ctx, http.MethodPut, key, nil, bytes.NewReader(buf[:n]))
			if err != nil {
				return m.Offset, err
			}
			req.ContentLength = int64(n)
			req.Header.Set("If-None-Match", "*")
			res, err := s.store.stores.send(req, fmt.Sprintf("%x", sha256.Sum256(buf[:n])))
			if err != nil {
				return m.Offset, err
			}
			if res.StatusCode/100 != 2 {
				err = statusError("write stage chunk", res)
			}
			res.Body.Close()
			if err != nil {
				return m.Offset, err
			}
			chunks = append(chunks, s3StageChunk{Key: key, Size: int64(n)})
			written += int64(n)
		}
		if e != nil {
			break
		}
	}
	checkpoint, err := stageHashState(h)
	if err != nil {
		return m.Offset, err
	}
	next := *m
	next.Chunks = chunks
	next.Offset = m.Offset + written - int64(len(tail))
	next.Hash = checkpoint
	next.ExpiresAt = s.store.stores.stage.clock().Add(s.store.stores.stage.TTL)
	if err := s.release(ctx, &next, etag); err != nil {
		return m.Offset, err
	}
	released = true
	return next.Offset, nil
}

func (s *s3Stage) Commit(ctx context.Context, wanted Meta) (Meta, error) {
	ctx, cancel := context.WithTimeout(ctx, s.store.stores.stage.OperationTimeout)
	defer cancel()
	m, etag, err := s.acquire(ctx)
	if err != nil {
		return Meta{}, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.store.stores.stage.OperationTimeout)
		defer cancel()
		s.release(cleanup, m, etag)
	}()
	if m.State != StageCommitting && s.expired(m) {
		return Meta{}, ErrStageExpired
	}
	prepared, err := m.prepareCommit(wanted)
	if err != nil {
		return Meta{}, err
	}
	if m.State == StageCommitted {
		if !stageCommitMatches(m.Commit, prepared) {
			return Meta{}, ErrStageConflict
		}
		return m.Result.Clone(), nil
	}
	if m.State == StageAborted {
		return Meta{}, ErrStageClosed
	}
	if m.State == StageActive {
		if s.expired(m) {
			return Meta{}, ErrStageExpired
		}
		m.State = StageCommitting
		m.Commit = prepared
		etag, err = s.save(ctx, m, etag)
		if err != nil {
			return Meta{}, err
		}
	} else if m.State != StageCommitting {
		return Meta{}, ErrStageFormat
	} else if !stageCommitMatches(m.Commit, prepared) {
		return Meta{}, ErrStageConflict
	}
	result, err := s.publish(ctx, m, &etag)
	if err != nil {
		return Meta{}, err
	}
	m.State = StageCommitted
	m.Result = result.Clone()
	m.ExpiresAt = s.store.stores.stage.clock().Add(s.store.stores.stage.Retention)
	etag, err = s.save(ctx, m, etag)
	if err != nil {
		return Meta{}, err
	}
	return result, nil
}
func (s *s3Stage) publish(ctx context.Context, m *s3StageManifest, etag *string) (Meta, error) {
	g := s.store.stores
	if info, err := s.store.Stat(ctx, m.Commit.Digest); err == nil {
		return infoMeta(ctx, info)
	} else if !errors.Is(err, ErrNotExist) {
		return Meta{}, err
	}
	exists, err := g.exists(ctx, g.blobKey(m.Commit.Digest))
	if err != nil {
		return Meta{}, err
	}
	if !exists {
		if m.Offset == 0 {
			if _, err := g.putBlob(ctx, m.Commit.Digest, bytes.NewReader(nil), 0, emptyPayloadHash, nil); err != nil {
				return Meta{}, err
			}
		} else if err := s.assemble(ctx, m, etag); err != nil {
			return Meta{}, err
		}
	}
	req, err := g.newRequest(ctx, http.MethodPut, g.refKey(m.Commit.Digest, s.store.id), nil, nil)
	if err != nil {
		return Meta{}, err
	}
	req.ContentLength = 0
	req.Header.Set("If-None-Match", "*")
	setLabelMeta(req.Header, m.Commit.Labels)
	req.Header.Set(metaPrefix+metaSizeKey, strconv.FormatInt(m.Commit.Size, 10))
	res, err := g.send(req, emptyPayloadHash)
	if err != nil {
		return Meta{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == 412 {
		info, err := s.store.Stat(ctx, m.Commit.Digest)
		if err != nil {
			return Meta{}, err
		}
		return infoMeta(ctx, info)
	}
	if res.StatusCode/100 != 2 {
		return Meta{}, statusError("commit stage ref", res)
	}
	return m.Commit.Clone(), nil
}
func (s *s3Stage) assemble(ctx context.Context, m *s3StageManifest, etag *string) error {
	g := s.store.stores
	key := g.blobKey(m.Commit.Digest)
	if m.UploadID == "" {
		req, err := g.newRequest(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil)
		if err != nil {
			return err
		}
		res, err := g.send(req, emptyPayloadHash)
		if err != nil {
			return err
		}
		var created struct {
			UploadID string `xml:"UploadId"`
		}
		if res.StatusCode/100 != 2 {
			err = statusError("create stage multipart", res)
		} else {
			err = xml.NewDecoder(res.Body).Decode(&created)
		}
		res.Body.Close()
		if err != nil {
			return err
		}
		if created.UploadID == "" {
			return ErrStageFormat
		}
		m.UploadID = created.UploadID
		*etag, err = s.save(ctx, m, *etag)
		if err != nil {
			return err
		}
	}
	type part struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	completed := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{}
	for i, c := range m.Chunks {
		req, err := g.newRequest(ctx, http.MethodPut, key, url.Values{"uploadId": {m.UploadID}, "partNumber": {strconv.Itoa(i + 1)}}, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Amz-Copy-Source", awsURIEncode("/"+g.bucket+"/"+c.Key, false))
		res, err := g.send(req, emptyPayloadHash)
		if err != nil {
			return err
		}
		var copied struct {
			XMLName xml.Name `xml:"CopyPartResult"`
			ETag    string
		}
		if res.StatusCode == 404 {
			res.Body.Close()
			m.UploadID = ""
			*etag, err = s.save(ctx, m, *etag)
			if err != nil {
				return err
			}
			return ErrStageConflict
		}
		if res.StatusCode/100 != 2 {
			err = statusError("copy stage part", res)
		} else {
			err = xml.NewDecoder(res.Body).Decode(&copied)
		}
		res.Body.Close()
		if err != nil {
			return err
		}
		if copied.ETag == "" {
			return ErrStageFormat
		}
		completed.Parts = append(completed.Parts, part{Number: i + 1, ETag: copied.ETag})
	}
	data, err := xml.Marshal(completed)
	if err != nil {
		return err
	}
	req, err := g.newRequest(ctx, http.MethodPost, key, url.Values{"uploadId": {m.UploadID}}, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	res, err := g.send(req, fmt.Sprintf("%x", sha256.Sum256(data)))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return statusError("complete stage multipart", res)
	}
	var result struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
	}
	if err := xml.NewDecoder(res.Body).Decode(&result); err != nil {
		return fmt.Errorf("complete stage multipart: %w", err)
	}
	return nil
}
func (s *s3Stage) Abort(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.store.stores.stage.OperationTimeout)
	defer cancel()
	defer func() { s.cleanTerminal(ctx) }()
	m, etag, err := s.acquire(ctx)
	if err != nil {
		if errors.Is(err, ErrNotExist) {
			return nil
		}
		return err
	}
	if m.State == StageCommitting {
		// Publish the frozen operation before reporting closure; never delete an
		// in-flight commit's chunks or its durable recovery record.
		result, e := s.publish(ctx, m, &etag)
		if e != nil {
			s.release(ctx, m, etag)
			return e
		}
		m.State = StageCommitted
		m.Result = result
		m.ExpiresAt = s.store.stores.stage.clock().Add(s.store.stores.stage.Retention)
		if err := s.release(ctx, m, etag); err != nil {
			return err
		}
		return nil
	}
	if m.State == StageCommitted {
		s.release(ctx, m, etag)
		return nil
	}
	if m.State != StageAborted {
		m.State = StageAborted
		m.ExpiresAt = s.store.stores.stage.clock().Add(s.store.stores.stage.Retention)
	}
	return s.release(ctx, m, etag)
}

type s3ListedKey struct {
	Key          string
	LastModified time.Time
	Size         int64
}

func (g *S3Stores) stageKeys(ctx context.Context, only ...string) ([]s3ListedKey, error) {
	prefix := g.prefix + "stages/"
	if len(only) > 0 {
		prefix = only[0]
	}
	var keys []s3ListedKey
	token := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "encoding-type": {"url"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := g.newRequest(ctx, http.MethodGet, "", q, nil)
		if err != nil {
			return nil, err
		}
		res, err := g.send(req, emptyPayloadHash)
		if err != nil {
			return nil, err
		}
		var page struct {
			XMLName                             xml.Name `xml:"ListBucketResult"`
			Contents                            []s3ListedKey
			IsTruncated                         bool
			NextContinuationToken, EncodingType string
		}
		if res.StatusCode != 200 {
			err = statusError("list stages", res)
		} else {
			err = xml.NewDecoder(res.Body).Decode(&page)
		}
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, key := range page.Contents {
			if page.EncodingType == "url" {
				key.Key, err = url.PathUnescape(key.Key)
				if err != nil {
					return nil, err
				}
			}
			keys = append(keys, key)
		}
		if !page.IsTruncated {
			return keys, nil
		}
		token = page.NextContinuationToken
		if token == "" || seen[token] {
			return nil, ErrStageFormat
		}
		seen[token] = true
	}
}
func (g *S3Stores) PruneStages(ctx context.Context) (int, error) {
	keys, err := g.stageKeys(ctx)
	if err != nil {
		return 0, err
	}
	groups := map[string][]s3ListedKey{}
	stages := map[string]*s3Stage{}
	records := map[string]*s3StageManifest{}
	protected := map[string]bool{}
	for _, key := range keys {
		rest, ok := strings.CutPrefix(key.Key, g.prefix+"stages/")
		if !ok {
			continue
		}
		parts := strings.SplitN(rest, "/", 3)
		if len(parts) != 3 || !validStageID(parts[1]) {
			continue
		}
		id, e := namespaceID(parts[0])
		if e != nil || namespaceSegment(id) != parts[0] {
			continue
		}
		group := parts[0] + "/" + parts[1]
		groups[group] = append(groups[group], key)
		if parts[2] == "manifest" {
			stages[group] = &s3Stage{store: &S3Store{stores: g, id: id}, id: parts[1]}
		}
	}
	// Finish the inventory before deleting any multipart uploads. Any unreadable
	// manifest stops pruning because its frozen digest cannot be protected safely.
	for group, st := range stages {
		m, _, e := st.read(ctx)
		if e != nil {
			if errors.Is(e, ErrNotExist) {
				continue
			}
			return 0, e
		}
		records[group] = m
		if m.State == StageCommitting {
			protected[g.blobKey(m.Commit.Digest)] = true
		}
	}
	count := 0
	var failures error
	for group, m := range records {
		func() {
			ctx, cancel := context.WithTimeout(ctx, g.stage.OperationTimeout)
			defer cancel()
			st := stages[group]
			now := g.stage.clock()
			if m.Lease != "" && now.Before(m.LeaseUntil) {
				return
			}
			if m.State == StageCommitting {
				if _, e := st.Commit(ctx, m.Commit); e != nil {
					failures = errors.Join(failures, e)
					return
				}
			}
			locked, tag, e := st.acquire(ctx)
			if e != nil {
				if !errors.Is(e, ErrStageConflict) {
					failures = errors.Join(failures, e)
				}
				return
			}
			if locked.State == StageCommitting {
				protected[g.blobKey(locked.Commit.Digest)] = true
				st.release(ctx, locked, tag)
				return
			}
			expired := st.expired(locked)
			e = st.cleanChunks(ctx, locked, groups[group], expired)
			if e != nil {
				failures = errors.Join(failures, e)
				st.release(ctx, locked, tag)
				return
			}
			if !expired {
				if e = st.release(ctx, locked, tag); e != nil {
					failures = errors.Join(failures, e)
				}
				return
			}
			req, x := g.newRequest(ctx, http.MethodDelete, st.key(), nil, nil)
			if x != nil {
				e = x
			} else {
				req.Header.Set("If-Match", tag)
				res, x := g.send(req, emptyPayloadHash)
				if x != nil {
					e = x
				} else {
					if res.StatusCode != 204 && res.StatusCode != 200 && res.StatusCode != 404 {
						e = statusError("prune stage", res)
					}
					res.Body.Close()
				}
			}
			if e != nil {
				failures = errors.Join(failures, e)
				st.release(ctx, locked, tag)
			} else {
				count++
			}
		}()
	}
	// Failed/stale appends may have uploaded immutable chunks before losing CAS.
	// A manifest-less group is reclaimable only after every object has aged past
	// the TTL and maximum operation duration; fresh in-flight writes remain safe.
	cutoff := g.stage.clock().Add(-g.stage.TTL - g.stage.OperationTimeout)
	for group, objects := range groups {
		if _, ok := stages[group]; ok {
			continue
		}
		old := true
		for _, obj := range objects {
			if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
				old = false
			}
		}
		if !old {
			continue
		}
		for _, obj := range objects {
			if e := g.deleteKey(ctx, obj.Key); e != nil {
				failures = errors.Join(failures, e)
			}
		}
	}
	if e := g.pruneStageUploads(ctx, protected, cutoff); e != nil {
		failures = errors.Join(failures, e)
	}
	return count, failures
}
func (g *S3Stores) pruneStageUploads(ctx context.Context, protected map[string]bool, cutoff time.Time) error {
	keyMarker, idMarker := "", ""
	seen := map[string]bool{}
	for {
		q := url.Values{"uploads": {""}, "prefix": {g.prefix + "blob/"}, "encoding-type": {"url"}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
		}
		if idMarker != "" {
			q.Set("upload-id-marker", idMarker)
		}
		req, err := g.newRequest(ctx, http.MethodGet, "", q, nil)
		if err != nil {
			return err
		}
		res, err := g.send(req, emptyPayloadHash)
		if err != nil {
			return err
		}
		var page struct {
			XMLName xml.Name `xml:"ListMultipartUploadsResult"`
			Upload  []struct {
				Key       string
				UploadID  string `xml:"UploadId"`
				Initiated time.Time
			}
			IsTruncated        bool
			NextKeyMarker      string
			NextUploadIDMarker string `xml:"NextUploadIdMarker"`
			EncodingType       string
		}
		if res.StatusCode != 200 {
			err = statusError("list stage multipart uploads", res)
		} else {
			err = xml.NewDecoder(res.Body).Decode(&page)
		}
		res.Body.Close()
		if err != nil {
			return err
		}
		for _, up := range page.Upload {
			if page.EncodingType == "url" {
				up.Key, err = url.PathUnescape(up.Key)
				if err != nil {
					return err
				}
			}
			if !strings.HasPrefix(up.Key, g.prefix+"blob/") || protected[up.Key] || up.Initiated.IsZero() || !up.Initiated.Before(cutoff) {
				continue
			}
			req, err := g.newRequest(ctx, http.MethodDelete, up.Key, url.Values{"uploadId": {up.UploadID}}, nil)
			if err != nil {
				return err
			}
			res, err := g.send(req, emptyPayloadHash)
			if err != nil {
				return err
			}
			if res.StatusCode != 204 && res.StatusCode != 404 {
				err = statusError("abort abandoned stage multipart", res)
			}
			res.Body.Close()
			if err != nil {
				return err
			}
		}
		if !page.IsTruncated {
			return nil
		}
		keyMarker = page.NextKeyMarker
		idMarker = page.NextUploadIDMarker
		if page.EncodingType == "url" {
			keyMarker, err = url.PathUnescape(keyMarker)
			if err != nil {
				return err
			}
		}
		token := keyMarker + "\x00" + idMarker
		if token == "\x00" || seen[token] {
			return ErrStageFormat
		}
		seen[token] = true
	}
}

// Retain source errors even when io.ReadFull fills its buffer and suppresses the
// accompanying error, or treats a transport's ErrUnexpectedEOF as a short tail.
type s3StageInput struct {
	r   io.Reader
	err error
}

func (r *s3StageInput) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// cleanChunks runs under a manifest lease. Active stages retain all currently
// referenced chunks and any recent attempt data that could still be in flight.
func (s *s3Stage) cleanChunks(ctx context.Context, m *s3StageManifest, objects []s3ListedKey, expired bool) error {
	keep := map[string]bool{}
	for _, chunk := range m.Chunks {
		keep[chunk.Key] = true
	}
	terminal := m.State == StageCommitted || m.State == StageAborted
	cutoff := s.store.stores.stage.clock().Add(-s.store.stores.stage.OperationTimeout)
	for _, obj := range objects {
		if !strings.HasPrefix(obj.Key, s.prefix()+"chunks/") {
			continue
		}
		if !terminal && !expired && (keep[obj.Key] || obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff)) {
			continue
		}
		if err := s.store.stores.deleteKey(ctx, obj.Key); err != nil {
			return err
		}
	}
	return nil
}
func (s *s3Stage) cleanTerminal(ctx context.Context) {
	m, tag, err := s.acquire(ctx)
	if err != nil {
		return
	}
	defer s.release(ctx, m, tag)
	if m.State != StageCommitted && m.State != StageAborted {
		return
	}
	keys, err := s.store.stores.stageKeys(ctx, s.prefix())
	if err != nil {
		return
	}
	s.cleanChunks(ctx, m, keys, false)
}
