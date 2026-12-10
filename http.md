# HTTP API

`HttpHandler` exposes [Stores]-backed [Store] operations as a RESTful interface.
The store is selected by the first path segment, using the reversible namespace
encoding described in [Namespace IDs](README.md#namespace-ids). Plain IDs such as
`repo-1` keep their existing URLs; `a/b` uses `/~YS9i` and the empty ID uses `/~`.
IDs beginning with `~` must also be encoded. `HttpStores` and POST `Location`
headers produce this format. Malformed or noncanonical base64 segments return
400. The handler splits the escaped path before URL-unescaping each segment once,
so percent escapes cannot introduce extra path segments or be decoded twice.

URL structure:

```
/{store-id}[/{digest}]
```

A digest is a 64-character lowercase hex-encoded SHA-256 string.

## Go client

Create the HTTP backend with `flob.NewHttpStores`. It configures origin selection,
authentication and the HTTP client internally; no separate client package or
manual `HttpStores.Client` injection is needed.

```go
stores, err := flob.NewHttpStores(flob.HttpConfig{
    Targets: []string{"https://primary.example/blobs", "https://backup.example/blobs"},
    Auth: map[string]flob.HTTPAuth{
        "https://primary.example": {
            Kind: "bearer",
            Value: func() (string, error) { return os.Getenv("BLOB_TOKEN"), nil },
        },
    },
})
if err != nil {
    panic(err)
}
store := stores.Use("_")
```

GET and HEAD advance to the next base only on a transport failure before any
HTTP response. HTTP statuses (including 401, 404 and 5xx), writes, cancellation,
If-Match reads and redirect failures do not trigger failover. Response bodies
stream normally; interrupted bodies are returned to the caller rather than
joined to another origin's bytes. Subsequent range reopens stay at the first
GET response URL, as described in [Streaming client reads](#streaming-client-reads).

`HttpConfig.Auth` maps exact origins to `HTTPAuth{Kind, Value}`. An origin is
scheme, hostname and effective port, without a path or query. Hostnames are
case insensitive; omitted ports are 443 for HTTPS and 80 for HTTP. Supported
kinds are `bearer` (a token without the prefix) and `basic` (the unencoded
`username:password` pair). `Value` is called for each actual request, including
redirects, and must be safe for concurrent use. It can resolve a rotating secret
file without rebuilding the backend. Errors or invalid credentials fail the
request without failover. Configured authentication overrides the request's
Authorization header at that origin. Public origins omit their auth entry.

Cross-origin transitions strip explicit Authorization, Proxy-Authorization,
Cookie and custom Host values, including on a redirect back to an earlier
origin. Authentication is then selected for the actual destination. CookieJar
cookies retain standard domain/path/secure rules; cookies are not isolated by
port. The supplied client's CheckRedirect hook runs after header stripping and
may deliberately set new headers.

An optional `HttpConfig.Client` supplies standard HTTP settings such as a
CookieJar, redirect policy or TLS transport. The client is copied. Its Timeout
bounds all attempts and reading the body. With no custom transport, dial, TLS
and response-header waits are bounded. `WrapTransport` can add tracing after
these defaults are configured. A custom transport keeps its own timeout policy.
The targets and authentication map are copied; configure them before construction.

The CLI exposes the same backend through `targets` and origin-keyed `auth`
entries with `kind`/`value`. Its value type is `xli/cfg.Secret`: literals,
`${env:NAME}` and `${file:/path}`, with references occupying the entire value.
Literal credentials are redacted in `flob conf`; references are preserved.
See [CLI configuration](cmd/flob/README.md#http-read-origins-and-authentication).

## Server authorization

`HttpHandler.Authorizer` is optional. With no authorizer, serving remains
unauthenticated. The CLI's `server.auth` configures OIDC verification, exact
verified-claim matches and namespace/action grants. Unsupported or misspelled
server settings fail configuration instead of silently disabling authentication.
Authorization runs before accessing storage or reading an upload body.

Server provider `kind: oidc` verifies the trust and claims of an ID token; client
`kind: bearer` sends that token in Authorization. The two settings compose, but
the OIDC policy does not accept arbitrary static Bearer secrets or Basic auth.
See the [paired server/client example](cmd/flob/README.md#oidc-authentication).

Missing/invalid credentials return 401 with a Bearer challenge, valid identities
without a matching grant return 403, and unavailable verification metadata returns
503. These responses do not expose verifier diagnostics or credentials. Read-only
and namespace restrictions still apply in addition to authorization grants.

## Metadata Headers

Blob metadata is conveyed through standard HTTP headers:

```
ETag: "<digest>"       SHA-256 digest of the blob (quoted per RFC 7232)
Content-Length: N      Size of the blob in bytes
Last-Modified: <date>  When the store last created or changed its entry
```

`HEAD` and streamed `GET` responses include `Last-Modified` from `Info.Added` when
the store knows the time; upload responses and presigned redirects do not. If
loading the time fails, the server responds `500`, as for a label-loading
failure. `HttpStore` reports the header through `Info.Added` in whole seconds and
returns `errors.ErrUnsupported` when it is absent.

Labels in requests (POST, PATCH) use a `Flob-` prefix to avoid collision with standard HTTP headers.
In responses, labels are returned without the prefix as plain headers.

For example, a blob labeled with `Foo: bar` is sent in a request as:

```
Flob-Foo: bar
```

And returned in a response as:

```
Foo: bar
```

### Reserved header names

Because labels travel as plain HTTP headers in responses, a label whose (canonicalized) key
collides with a header the transport itself uses is **not carried over the HTTP transport**.
This includes `Content-Type`, `Content-Length`, `ETag`, `Content-Range`, `Accept-Ranges`,
`Last-Modified`, `Vary`, `Cache-Control`, `Date`, `Server`, `Connection`, `Transfer-Encoding`,
and `Content-Encoding`. Such keys are dropped from the labels returned by `GET`/`HEAD` (they
would otherwise be indistinguishable from, or clobber, transport headers). Use label keys that
do not collide with standard HTTP headers when going through the HTTP transport. The
filesystem and in-memory stores have no such restriction.

## Upload a Blob

```
POST /{store-id}
POST /{store-id}/{digest}
```

Uploads a new blob. The request body is the blob content.
Labels are specified as `Flob-<Key>` request headers.
If no blob with the same digest exists, respond with `201 Created` along with a `Location` header pointing to the new blob; otherwise, respond with `200 OK`.

On the `200 OK` (already-exists) response the existing blob is intentionally not re-read, so
the response carries only partial metadata: the `ETag` (digest) is set, but `Content-Length`
may be reported as `0`. Use `HEAD` to obtain the authoritative size of an existing blob.

When a digest is provided in the path, it is verified against the computed digest.
If they do not match, the server returns `422 Unprocessable Content`.
If the backing store refuses a blob for its size (`ErrBlobTooLarge`), the server
returns `413 Content Too Large`, which `HttpStores` maps back to `ErrBlobTooLarge`.

Example request:

```http
POST /my-store HTTP/1.1
Content-Type: application/octet-stream
Flob-Foo: bar

<blob content>
```

Example request with digest:

```http
POST /my-store/3b4c... HTTP/1.1
Content-Type: application/octet-stream
Flob-Foo: bar

<blob content>
```

Success response (`201 Created`):

```http
HTTP/1.1 201 Created
Location: /my-store/3b4c...
ETag: "3b4c..."
Content-Length: 1234
Foo: bar
```

## Get Blob Metadata

```
HEAD /{store-id}/{digest}
```

Retrieves blob metadata without downloading its content. The handler calls
`Stat` and loads labels to preserve the metadata headers on this endpoint.
`HttpStore.Stat` retains the labels from this HEAD response for `Info.Labels`.
Returns `404 Not Found` if the blob does not exist.

Success response (`200 OK`):

```http
HTTP/1.1 200 OK
ETag: "3b4c..."
Content-Length: 1234
Last-Modified: Tue, 15 Sep 2026 12:00:00 GMT
Foo: bar
```

## Streaming client reads

`HttpStore.Open` performs HEAD to capture metadata and returns a lazy
`io.ReadSeekCloser`. It does not download the blob. Seek only records a position;
the next Read issues a ranged GET at that position. Reading sequentially consumes
the response directly, using bounded memory. An empty blob or a size probe needs
no GET. Close cancels outstanding requests and closes the active response; the
Open context also controls subsequent reads.

Responses must have identity encoding and a known size from HEAD. Partial
responses require a valid Content-Range matching the requested start and total
size, and their body length must match that range. Servers may return a shorter
partial range; the reader continues with another GET. A server that ignores
Range can serve sequential reads from offset zero, but nonzero range requests
fail instead of buffering or downloading an unwanted prefix.

Reopening a response requires the same strong ETag **and exact final resource
URL**. This prevents seeks from mixing bytes from replaced objects or different
redirect targets. Without a strong ETag, one sequential response is supported,
but a seek requiring another GET fails. After the first GET, the client pins its
exact final URL and sends subsequent range requests directly there with If-Match.
For presigned redirects, it uses
the final object's validator instead of sending the flob HEAD digest ETag to S3.
The signed URL is reused for this reader's lifetime; after it expires, create a
new Open reader. Redirects from the pinned URL to a different URL are rejected,
even when only an authentication query changes.

## Download a Blob

```
GET /{store-id}/{digest}
```

Downloads the blob content. Supports partial downloads via `Range` and
standard conditional requests via `If-None-Match` / `If-Match`.
Returns `404 Not Found` if the blob does not exist.

When the server is started with redirect enabled (`server.redirect: true`) and the
backing store supports presigned URLs (the S3 store), this instead returns
`307 Temporary Redirect` with a `Location` pointing at a short-lived presigned URL,
so the client downloads directly from the object store. The redirect response still
carries the `ETag` and label headers. Stores without presign support stream the
content as described above. See [`s3.md`](./s3.md) for details.

Success response (`200 OK`):

```http
HTTP/1.1 200 OK
ETag: "3b4c..."
Content-Length: 1234
Last-Modified: Tue, 15 Sep 2026 12:00:00 GMT
Foo: bar

<blob content>
```

## Update Labels

```
PATCH /{store-id}/{digest}
```

Replaces all labels of a blob. The new label set is taken entirely from the
`Flob-<Key>` request headers — existing labels are discarded and replaced with the provided ones.
The request body must be empty.
Returns `404 Not Found` if the blob does not exist.

Example request:

```http
PATCH /my-store/3b4c... HTTP/1.1
Flob-Foo: baz
```

Success response (`204 No Content`).

## Delete a Blob

```
DELETE /{store-id}/{digest}
```

Removes a blob from the store.
Returns `204 No Content` even if the blob does not exist.

Success response (`204 No Content`).

## Error Responses

All error responses are plain text containing a human-readable message.

For all endpoints, `400 Bad Request` is returned if the store ID or digest does not conform to the expected format.
