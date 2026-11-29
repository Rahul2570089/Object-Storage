package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeleteBucket(t *testing.T) {
	s := NewObjectStorage(t.TempDir())

	if err := s.DeleteBucket("missing"); !errors.Is(err, ErrBucketNotFound) {
		t.Fatalf("missing bucket: got %v", err)
	}
	if err := s.DeleteBucket("../x"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid name: got %v", err)
	}

	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutObject("b", "dir/sub/k.txt", strings.NewReader("data"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket("b"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("non-empty bucket: got %v", err)
	}
	// The failed delete must not have removed anything.
	if f, _, err := s.GetObject("b", "dir/sub/k.txt"); err != nil {
		t.Fatalf("object lost after refused delete: %v", err)
	} else {
		f.Close()
	}

	// Deleting the only object leaves empty directories behind; the bucket
	// still counts as empty and can be removed.
	if err := s.DeleteObject("b", "dir/sub/k.txt"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket("b"); err != nil {
		t.Fatalf("empty bucket: %v", err)
	}
	if buckets, _ := s.ListBuckets(); len(buckets) != 0 {
		t.Fatalf("bucket still listed: %v", buckets)
	}
	for _, p := range []string{
		filepath.Join(s.dataDir, "b"),
		filepath.Join(s.metadataDir, "b"),
		filepath.Join(s.metadataDir, "b.json"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should be gone (err=%v)", p, err)
		}
	}
	if err := s.CreateBucket("b"); err != nil { // name is reusable
		t.Fatal(err)
	}
}

func TestDeleteObjectRemovesMetadata(t *testing.T) {
	s := newTestStorage(t)
	if _, err := s.PutObject("b", "k", strings.NewReader("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteObject("b", "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.metadataDir, "b", "k.json")); !os.IsNotExist(err) {
		t.Fatalf("metadata file left behind (err=%v)", err)
	}
	if _, _, err := s.GetObject("b", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted object still readable: %v", err)
	}
}

func do(h http.HandlerFunc, method, target string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, body)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestBucketHandlerStatusCodes(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))

	if w := do(srv.handleBucket, "PUT", "/buckets/b", nil, nil); w.Code != http.StatusCreated {
		t.Fatalf("create: %d", w.Code)
	}
	srv.storage.PutObject("b", "k", strings.NewReader("x"), "text/plain")
	if w := do(srv.handleBucket, "DELETE", "/buckets/b", nil, nil); w.Code != http.StatusConflict {
		t.Fatalf("non-empty delete should be 409, got %d", w.Code)
	}
	if w := do(srv.handleBucket, "DELETE", "/buckets/nope", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("missing delete should be 404, got %d", w.Code)
	}
	srv.storage.DeleteObject("b", "k")
	if w := do(srv.handleBucket, "DELETE", "/buckets/b", nil, nil); w.Code != http.StatusNoContent {
		t.Fatalf("empty delete should be 204, got %d", w.Code)
	}
	if w := do(srv.handleBucket, "POST", "/buckets/b", nil, nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST should be 405, got %d", w.Code)
	}
}

func TestListObjectsHandler(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))
	if w := do(srv.handleListObjects, "GET", "/objects/nope", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("missing bucket should be 404, got %d", w.Code)
	}
	srv.storage.CreateBucket("b")
	w := do(srv.handleListObjects, "GET", "/objects/b", nil, nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty bucket should list as [], got %d %q", w.Code, w.Body)
	}
}

// Regression: the stored Content-Type must come back on GET and HEAD instead of
// being sniffed from the bytes, otherwise cp/mv silently change content types.
func TestGetObjectHeaders(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))
	srv.storage.CreateBucket("b")
	payload := "these bytes are not gzip, but the stored type says they are"
	w := do(srv.handlePutObject, "PUT", "/objects/b/a.gz", strings.NewReader(payload),
		map[string]string{"Content-Type": "application/gzip"})
	if w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}

	sum := sha256.Sum256([]byte(payload))
	for _, method := range []string{"GET", "HEAD"} {
		w := do(srv.handleGetObject, method, "/objects/b/a.gz", nil, nil)
		if got := w.Header().Get("Content-Type"); got != "application/gzip" {
			t.Errorf("%s Content-Type = %q, want application/gzip", method, got)
		}
		if got := w.Header().Get("X-Content-SHA256"); got != hex.EncodeToString(sum[:]) {
			t.Errorf("%s X-Content-SHA256 = %q", method, got)
		}
		if w.Header().Get("ETag") == "" {
			t.Errorf("%s: missing ETag", method)
		}
	}
}
