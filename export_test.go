package flob

import (
	"net/http"
	"testing"
)

// What the tests of package flob_test need from inside the package.

// NewMockS3Stores wires an [S3Stores] to a fresh in-memory mock server.
func NewMockS3Stores(t *testing.T) *S3Stores {
	t.Helper()
	stores, _ := newMockS3Stores(t)
	return stores
}

// NewMockS3 is an in-memory S3 server holding one bucket.
func NewMockS3(bucket string) http.Handler {
	return newMockS3(bucket)
}
