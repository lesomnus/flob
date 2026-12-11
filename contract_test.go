package flob_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lesomnus/flob"
	"github.com/lesomnus/flob/flobtest"
)

// The contract of package flobtest, run against every backend of this module.

func mustHttpStores(t *testing.T, client *http.Client, target string) *flob.HttpStores {
	t.Helper()
	stores, err := flob.NewHttpStores(flob.HttpConfig{Client: client, Targets: []string{target}})
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

func TestStoreContract(t *testing.T) {
	factories := map[string]flobtest.NewStores{
		"memory": func(t *testing.T) flob.Stores {
			t.Helper()
			return flob.NewMemStores()
		},
		"os": func(t *testing.T) flob.Stores {
			t.Helper()
			root := t.TempDir()
			return flob.NewOsStores(root)
		},
		"s3": func(t *testing.T) flob.Stores {
			t.Helper()
			return flob.NewMockS3Stores(t)
		},
		"s3 with prefix": func(t *testing.T) flob.Stores {
			t.Helper()
			srv := httptest.NewServer(flob.NewMockS3("flob-test"))
			t.Cleanup(srv.Close)
			stores, err := flob.NewS3Stores(flob.S3Config{
				Endpoint:     srv.URL,
				Bucket:       "flob-test",
				Prefix:       "some/prefix",
				Credentials:  flob.Credentials{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secretexample"},
				UsePathStyle: true,
				Client:       srv.Client(),
			})
			if err != nil {
				t.Fatalf("new s3 stores: %v", err)
			}
			return stores
		},
		"http": func(t *testing.T) flob.Stores {
			t.Helper()

			h := &flob.HttpHandler{Stores: flob.NewMemStores()}
			s := httptest.NewServer(h)
			t.Cleanup(s.Close)

			return mustHttpStores(t, s.Client(), s.URL)
		},
		"http over os backend": func(t *testing.T) flob.Stores {
			t.Helper()

			h := &flob.HttpHandler{Stores: flob.NewOsStores(t.TempDir())}
			s := httptest.NewServer(h)
			t.Cleanup(s.Close)

			return mustHttpStores(t, s.Client(), s.URL)
		},
		"http target with prefix": func(t *testing.T) flob.Stores {
			t.Helper()

			mux := http.NewServeMux()
			mux.Handle("/prefix/", http.StripPrefix("/prefix", &flob.HttpHandler{Stores: flob.NewMemStores()}))

			s := httptest.NewServer(mux)
			t.Cleanup(s.Close)

			return mustHttpStores(t, s.Client(), s.URL+"/prefix")
		},
		"cache": func(t *testing.T) flob.Stores {
			t.Helper()
			return &flob.CacheStores{
				Primary: flob.NewMemStores(),
				Origin:  flob.NewMemStores(),
			}
		},
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			flobtest.Store(t, factory)
		})
	}
}

func TestLinkStore(t *testing.T) {
	factories := map[string]flobtest.NewStores{
		"memory": func(t *testing.T) flob.Stores { return flob.NewMemStores() },
		"os":     func(t *testing.T) flob.Stores { return flob.NewOsStores(t.TempDir()) },
		"s3":     func(t *testing.T) flob.Stores { return flob.NewMockS3Stores(t) },
	}
	for name, newStores := range factories {
		t.Run(name, func(t *testing.T) {
			flobtest.Link(t, newStores)
		})
	}
}

func TestPoolLinkStore(t *testing.T) {
	factories := map[string]flobtest.NewStores{
		"memory": func(t *testing.T) flob.Stores { return flob.NewMemStores() },
		"os":     func(t *testing.T) flob.Stores { return flob.NewOsStores(t.TempDir()) },
		"s3":     func(t *testing.T) flob.Stores { return flob.NewMockS3Stores(t) },
	}
	for name, newStores := range factories {
		t.Run(name, func(t *testing.T) {
			flobtest.PoolLink(t, newStores)
		})
	}
}

func walkTestFactories() map[string]flobtest.NewStores {
	return map[string]flobtest.NewStores{
		"memory": func(t *testing.T) flob.Stores { return flob.NewMemStores() },
		"os":     func(t *testing.T) flob.Stores { return flob.NewOsStores(t.TempDir()) },
		"s3":     func(t *testing.T) flob.Stores { return flob.NewMockS3Stores(t) },
	}
}

func TestWalkContract(t *testing.T) {
	for name, factory := range walkTestFactories() {
		t.Run(name, func(t *testing.T) {
			flobtest.Walk(t, factory)
		})
	}
}

func TestNamespacesContract(t *testing.T) {
	for name, factory := range walkTestFactories() {
		t.Run(name, func(t *testing.T) {
			flobtest.Namespaces(t, factory)
		})
	}
}

func TestEnumerationCancellation(t *testing.T) {
	for name, factory := range walkTestFactories() {
		t.Run(name, func(t *testing.T) {
			flobtest.EnumerationCancellation(t, factory)
		})
	}
}

func TestAddedContract(t *testing.T) {
	for name, factory := range walkTestFactories() {
		t.Run(name, func(t *testing.T) {
			flobtest.Added(t, factory)
			flobtest.AddedByCommit(t, factory)
		})
	}
}

func TestStat(t *testing.T) {
	factories := map[string]flobtest.NewStores{
		"memory": func(t *testing.T) flob.Stores { return flob.NewMemStores() },
		"os":     func(t *testing.T) flob.Stores { return flob.NewOsStores(t.TempDir()) },
		"s3":     func(t *testing.T) flob.Stores { return flob.NewMockS3Stores(t) },
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			flobtest.Stat(t, factory)
		})
	}
}

func TestNamespaceIsolation(t *testing.T) {
	factories := map[string]flobtest.NewStores{
		"os": func(t *testing.T) flob.Stores { return flob.NewOsStores(t.TempDir()) },
		"s3": func(t *testing.T) flob.Stores { return flob.NewMockS3Stores(t) },
		"http": func(t *testing.T) flob.Stores {
			mux := http.NewServeMux()
			mux.Handle("/", &flob.HttpHandler{Stores: flob.NewOsStores(t.TempDir())})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			return mustHttpStores(t, srv.Client(), srv.URL)
		},
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			flobtest.NamespaceIsolation(t, factory)
		})
	}
}
