package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func newTestStorage(t *testing.T) *ObjectStorage {
	t.Helper()
	s := NewObjectStorage(t.TempDir())
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	s := newTestStorage(t)
	payload := bytes.Repeat([]byte("log line\n"), 1000)
	meta, err := s.PutObject("b", "app/a.log", bytes.NewReader(payload), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	if meta.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("sha256 mismatch")
	}
	f, _, err := s.GetObject("b", "app/a.log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if !bytes.Equal(got, payload) {
		t.Fatal("content mismatch")
	}
	if err := s.Verify("b", "app/a.log"); err != nil {
		t.Fatal(err)
	}
}

func TestFailedUploadLeavesNothing(t *testing.T) {
	s := newTestStorage(t)
	_, err := s.PutObject("b", "k.txt",
		io.MultiReader(strings.NewReader("partial"), errReader{}), "text/plain")
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, _, err := s.GetObject("b", "k.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("object should not exist, got %v", err)
	}
	if entries, _ := os.ReadDir(s.tmpDir); len(entries) != 0 {
		t.Fatalf("%d temp files left behind", len(entries))
	}
}

func TestFailedOverwriteKeepsOldObject(t *testing.T) {
	s := newTestStorage(t)
	if _, err := s.PutObject("b", "k", strings.NewReader("version one"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	_, err := s.PutObject("b", "k",
		io.MultiReader(strings.NewReader("ver"), errReader{}), "text/plain")
	if err == nil {
		t.Fatal("expected an error")
	}
	f, _, err := s.GetObject("b", "k")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, _ := io.ReadAll(f); string(got) != "version one" {
		t.Fatalf("old object damaged: %q", got)
	}
}

func TestVerifyDetectsCorruption(t *testing.T) {
	s := newTestStorage(t)
	if _, err := s.PutObject("b", "k", strings.NewReader("hello world"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.dataDir, "b", "k")
	raw, _ := os.ReadFile(p)
	raw[0] ^= 0xFF // flip bits, same size
	os.WriteFile(p, raw, 0644)
	if err := s.Verify("b", "k"); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}

func TestConcurrentWritersSameKey(t *testing.T) {
	s := newTestStorage(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		payload := bytes.Repeat([]byte{byte('a' + i)}, 64*1024)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.PutObject("b", "same", bytes.NewReader(payload), "text/plain"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := s.Verify("b", "same"); err != nil {
		t.Fatalf("data and metadata disagree after concurrent writes: %v", err)
	}
}

// logLines returns realistic, compressible log text of roughly n lines.
func logLines(n int) []byte {
	var b bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "2026-11-21 06:%02d:%02d INFO request id=%08x user=u%d path=/api/v1/items/%d status=%d\n",
			(i/60)%60, i%60, uint32(i)*2654435761, i%97, i%1013, 200+(i%3)*100)
	}
	return b.Bytes()
}

func mustGet(t *testing.T, s *ObjectStorage, bucket, key string) []byte {
	t.Helper()
	f, _, err := s.GetObject(bucket, key)
	if err != nil {
		t.Fatalf("GetObject(%s): %v", key, err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return got
}

// ---- compression ---------------------------------------------------------------

func TestCompressionRoundTrip(t *testing.T) {
	s := newTestStorage(t)
	payload := logLines(5000)
	meta, err := s.PutObject("b", "app/a.log", bytes.NewReader(payload), "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Compression != "zstd" {
		t.Fatalf("expected zstd, got %q", meta.Compression)
	}
	if meta.Size != int64(len(payload)) || meta.StoredSize >= meta.Size/2 {
		t.Fatalf("size=%d stored=%d: logs should compress well", meta.Size, meta.StoredSize)
	}
	// The file on disk really is the compressed one.
	fi, err := os.Stat(filepath.Join(s.dataDir, "b", "app", "a.log"))
	if err != nil || fi.Size() != meta.StoredSize {
		t.Fatalf("on-disk size %v, want %d (err=%v)", fi, meta.StoredSize, err)
	}
	// SHA-256 and ETag describe the original bytes.
	sum := sha256.Sum256(payload)
	if meta.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("sha256 must be of the original bytes")
	}
	if !bytes.Equal(mustGet(t, s, "b", "app/a.log"), payload) {
		t.Fatal("round trip changed the data")
	}
	if err := s.Verify("b", "app/a.log"); err != nil {
		t.Fatal(err)
	}
}

func TestSkipsIncompressibleData(t *testing.T) {
	s := newTestStorage(t)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(logLines(2000))
	zw.Close()
	random := make([]byte, 200<<10)
	rand.Read(random)

	cases := []struct {
		name, key, ctype string
		data             []byte
	}{
		{"gzip magic, unhelpful type", "blob1", "application/octet-stream", gz.Bytes()},
		{"extension", "a.zip", "application/octet-stream", logLines(100)},
		{"content type", "pic", "image/png", logLines(100)},
		{"random bytes (trial compression)", "blob2", "application/octet-stream", random},
		{"empty object", "empty", "text/plain", nil},
	}
	for _, c := range cases {
		meta, err := s.PutObject("b", c.key, bytes.NewReader(c.data), c.ctype)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if meta.Compression != "" || meta.StoredSize != meta.Size {
			t.Errorf("%s: should be stored as-is, got compression=%q stored=%d size=%d",
				c.name, meta.Compression, meta.StoredSize, meta.Size)
		}
		if !bytes.Equal(mustGet(t, s, "b", c.key), c.data) {
			t.Errorf("%s: data mismatch", c.name)
		}
	}
}

func TestCompressionCanBeDisabled(t *testing.T) {
	s := NewObjectStorageWithOptions(t.TempDir(), StorageOptions{Compression: false})
	s.CreateBucket("b")
	payload := logLines(500)
	meta, err := s.PutObject("b", "k.log", bytes.NewReader(payload), "text/plain")
	if err != nil || meta.Compression != "" {
		t.Fatalf("meta=%+v err=%v", meta, err)
	}
	raw, _ := os.ReadFile(filepath.Join(s.dataDir, "b", "k.log"))
	if !bytes.Equal(raw, payload) {
		t.Fatal("with compression off the file on disk must be the original bytes")
	}
}

// Objects written with compression off stay readable after it is turned on.
func TestMixedCompressedAndPlainObjects(t *testing.T) {
	dir := t.TempDir()
	old := NewObjectStorageWithOptions(dir, StorageOptions{Compression: false})
	old.CreateBucket("b")
	payload := logLines(300)
	if _, err := old.PutObject("b", "old.log", bytes.NewReader(payload), "text/plain"); err != nil {
		t.Fatal(err)
	}

	s := NewObjectStorage(dir)
	if _, err := s.PutObject("b", "new.log", bytes.NewReader(payload), "text/plain"); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"old.log", "new.log"} {
		if !bytes.Equal(mustGet(t, s, "b", k), payload) {
			t.Fatalf("%s unreadable", k)
		}
		if err := s.Verify("b", k); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	objs, err := s.ListObjects("b")
	if err != nil || len(objs) != 2 {
		t.Fatalf("list: %v %v", objs, err)
	}
	for _, o := range objs {
		if o.Key == "old.log" && o.StoredSize != o.Size {
			t.Fatalf("plain object should report stored_size == size, got %d/%d", o.StoredSize, o.Size)
		}
	}
}

func TestSeekOnCompressedObject(t *testing.T) {
	s := newTestStorage(t)
	payload := logLines(3000)
	s.PutObject("b", "k.log", bytes.NewReader(payload), "text/plain")

	f, _, err := s.GetObject("b", "k.log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	read := func(off int64, n int) []byte {
		t.Helper()
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(f, buf); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	if !bytes.Equal(read(1000, 50), payload[1000:1050]) {
		t.Fatal("forward seek")
	}
	if !bytes.Equal(read(5, 50), payload[5:55]) { // backwards: decoder restarts
		t.Fatal("backward seek")
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil || end != int64(len(payload)) {
		t.Fatalf("SeekEnd = %d, %v", end, err)
	}
	if n, err := f.Read(make([]byte, 8)); n != 0 || err != io.EOF {
		t.Fatalf("read at end: %d, %v", n, err)
	}
}

func TestRangeAndHeadOnCompressedObject(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))
	srv.storage.CreateBucket("b")
	payload := logLines(4000)
	meta, err := srv.storage.PutObject("b", "r.log", bytes.NewReader(payload), "text/plain")
	if err != nil || meta.Compression != "zstd" {
		t.Fatalf("meta=%+v err=%v", meta, err)
	}

	w := do(srv.handleGetObject, "GET", "/objects/b/r.log", nil, map[string]string{"Range": "bytes=100-199"})
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), payload[100:200]) {
		t.Fatalf("range: %d, %d bytes", w.Code, w.Body.Len())
	}

	w = do(srv.handleGetObject, "HEAD", "/objects/b/r.log", nil, nil)
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("HEAD Content-Length = %q, want the original size %d", got, len(payload))
	}
	if w.Header().Get("X-Content-Compression") != "zstd" ||
		w.Header().Get("X-Stored-Size") != strconv.FormatInt(meta.StoredSize, 10) {
		t.Fatalf("missing storage headers: %v", w.Header())
	}

	w = do(srv.handleGetObject, "GET", "/objects/b/r.log", nil, nil)
	sum := sha256.Sum256(payload)
	if !bytes.Equal(w.Body.Bytes(), payload) || w.Header().Get("X-Content-SHA256") != hex.EncodeToString(sum[:]) {
		t.Fatal("full GET must return the original bytes and their SHA-256")
	}
}

func TestVerifyDetectsCorruptionInCompressedObject(t *testing.T) {
	s := newTestStorage(t)
	s.PutObject("b", "k.log", bytes.NewReader(logLines(3000)), "text/plain")
	p := filepath.Join(s.dataDir, "b", "k.log")
	raw, _ := os.ReadFile(p)
	raw[len(raw)/2] ^= 0xFF // same size, damaged content
	os.WriteFile(p, raw, 0644)

	if err := s.Verify("b", "k.log"); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}

func TestTruncatedCompressedObjectIsRejected(t *testing.T) {
	s := newTestStorage(t)
	s.PutObject("b", "k.log", bytes.NewReader(logLines(3000)), "text/plain")
	p := filepath.Join(s.dataDir, "b", "k.log")
	raw, _ := os.ReadFile(p)
	os.WriteFile(p, raw[:len(raw)-10], 0644)
	if _, _, err := s.GetObject("b", "k.log"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("size mismatch should be ErrCorrupt, got %v", err)
	}
}

func TestParseStorageOptions(t *testing.T) {
	if o, err := ParseStorageOptions("none", "default"); err != nil || o.Compression {
		t.Fatalf("none: %+v %v", o, err)
	}
	if o, err := ParseStorageOptions("zstd", "best"); err != nil || !o.Compression {
		t.Fatalf("zstd: %+v %v", o, err)
	}
	if _, err := ParseStorageOptions("lz4", "default"); err == nil {
		t.Fatal("unknown compression should be rejected")
	}
	if _, err := ParseStorageOptions("zstd", "turbo"); err == nil {
		t.Fatal("unknown level should be rejected")
	}
}

// ---- lifecycle -----------------------------------------------------------------

func exists(s *ObjectStorage, key string) bool {
	f, _, err := s.GetObject("b", key)
	if err == nil {
		f.Close()
	}
	return err == nil
}

func TestLifecycleExpiresOnlyMatchingOldObjects(t *testing.T) {
	s := newTestStorage(t)
	for _, k := range []string{"app/a.log", "app/sub/b.log", "app2/c.log", "other.txt"} {
		if _, err := s.PutObject("b", k, strings.NewReader("data "+k), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	err := s.SetBucketLifecycle("b", []LifecycleRule{{ID: "r1", Prefix: "app", ExpireAfter: "1h"}})
	if err != nil {
		t.Fatal(err)
	}

	if st := s.RunLifecycleOnce(time.Now().Add(30 * time.Minute)); st.Expired != 0 {
		t.Fatalf("nothing is old enough yet, but %d expired", st.Expired)
	}
	st := s.RunLifecycleOnce(time.Now().Add(2 * time.Hour))
	if st.Expired != 2 || st.Errors != 0 {
		t.Fatalf("stats = %+v, want 2 expired", st)
	}
	for k, want := range map[string]bool{
		"app/a.log": false, "app/sub/b.log": false, // under the prefix
		"app2/c.log": true, // "app" is a folder, not a string prefix
		"other.txt":  true, // no rule
	} {
		if exists(s, k) != want {
			t.Errorf("exists(%s) = %v, want %v", k, !want, want)
		}
	}
	// Metadata must be gone too, not just the data file.
	if _, err := os.Stat(filepath.Join(s.metadataDir, "b", "app", "a.log.json")); !os.IsNotExist(err) {
		t.Fatalf("metadata left behind: %v", err)
	}
}

func TestLifecycleShortestMatchingRuleWins(t *testing.T) {
	s := newTestStorage(t)
	s.PutObject("b", "app/a.log", strings.NewReader("x"), "text/plain")
	s.SetBucketLifecycle("b", []LifecycleRule{
		{ID: "all", Prefix: "", ExpireAfter: "720h"},
		{ID: "app", Prefix: "app/", ExpireAfter: "1h"},
	})
	if st := s.RunLifecycleOnce(time.Now().Add(2 * time.Hour)); st.Expired != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

// A scan can be slow; an object overwritten after it must not be deleted.
func TestExpireSkipsObjectRewrittenAfterScan(t *testing.T) {
	s := newTestStorage(t)
	meta, _ := s.PutObject("b", "k", strings.NewReader("fresh"), "text/plain")

	if ok, err := s.expireIfOlder("b", "k", meta.LastModified.Add(-time.Hour)); ok || err != nil {
		t.Fatalf("fresh object was expired: %v %v", ok, err)
	}
	if !exists(s, "k") {
		t.Fatal("object was deleted")
	}
	if ok, err := s.expireIfOlder("b", "k", meta.LastModified.Add(time.Second)); !ok || err != nil {
		t.Fatalf("old object was not expired: %v %v", ok, err)
	}
	if ok, err := s.expireIfOlder("b", "k", time.Now()); ok || err != nil { // already gone
		t.Fatalf("missing object: %v %v", ok, err)
	}
}

func TestLifecycleValidation(t *testing.T) {
	s := newTestStorage(t)
	bad := map[string][]LifecycleRule{
		"no id":           {{Prefix: "a", ExpireAfter: "1h"}},
		"duplicate id":    {{ID: "x", ExpireAfter: "1h"}, {ID: "x", ExpireAfter: "2h"}},
		"bad duration":    {{ID: "x", ExpireAfter: "soon"}},
		"zero duration":   {{ID: "x", ExpireAfter: "0s"}},
		"sub-second":      {{ID: "x", ExpireAfter: "500ms"}},
		"path traversal":  {{ID: "x", Prefix: "../etc", ExpireAfter: "1h"}},
		"empty path part": {{ID: "x", Prefix: "a//b", ExpireAfter: "1h"}},
	}
	for name, rules := range bad {
		if err := s.SetBucketLifecycle("b", rules); !errors.Is(err, ErrInvalidLifecycle) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if err := s.SetBucketLifecycle("missing", nil); !errors.Is(err, ErrBucketNotFound) {
		t.Errorf("missing bucket: %v", err)
	}
	if err := s.SetBucketLifecycle("../x", nil); !errors.Is(err, ErrInvalidName) {
		t.Errorf("invalid bucket: %v", err)
	}
	tooMany := make([]LifecycleRule, maxLifecycleRules+1)
	for i := range tooMany {
		tooMany[i] = LifecycleRule{ID: fmt.Sprint(i), ExpireAfter: "1h"}
	}
	if err := s.SetBucketLifecycle("b", tooMany); !errors.Is(err, ErrInvalidLifecycle) {
		t.Errorf("too many rules: %v", err)
	}
}

func TestLifecycleSurvivesBucketRecreateAndIsRemovedWithBucket(t *testing.T) {
	s := newTestStorage(t)
	s.SetBucketLifecycle("b", []LifecycleRule{{ID: "x", Prefix: "a", ExpireAfter: "1h"}})

	if err := s.CreateBucket("b"); err != nil { // PUT /buckets/b again
		t.Fatal(err)
	}
	rules, err := s.GetBucketLifecycle("b")
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules lost when the bucket was created again: %v %v", rules, err)
	}

	if err := s.DeleteBucket("b"); err != nil {
		t.Fatal(err)
	}
	s.CreateBucket("b")
	if rules, _ := s.GetBucketLifecycle("b"); len(rules) != 0 {
		t.Fatalf("old rules came back with a new bucket: %v", rules)
	}
}

func TestLifecycleHandler(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))
	srv.storage.CreateBucket("b")
	const url = "/buckets/b/lifecycle"

	w := do(srv.handleBucket, "GET", url, nil, nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"rules":[]}` {
		t.Fatalf("empty config: %d %q", w.Code, w.Body)
	}

	body := `{"rules":[{"id":"x","prefix":"app/","expire_after":"24h"}]}`
	w = do(srv.handleBucket, "PUT", url, strings.NewReader(body), nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"expire_after":"24h0m0s"`) {
		t.Fatalf("put: %d %q", w.Code, w.Body)
	}
	if w = do(srv.handleBucket, "GET", url, nil, nil); !strings.Contains(w.Body.String(), `"id":"x"`) {
		t.Fatalf("get after put: %q", w.Body)
	}

	for name, bad := range map[string]string{
		"not json":      `nope`,
		"unknown field": `{"rules":[{"id":"x","expire_days":3}]}`,
		"bad duration":  `{"rules":[{"id":"x","expire_after":"later"}]}`,
	} {
		if w := do(srv.handleBucket, "PUT", url, strings.NewReader(bad), nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, w.Code)
		}
	}
	if w := do(srv.handleBucket, "GET", "/buckets/nope/lifecycle", nil, nil); w.Code != http.StatusNotFound {
		t.Errorf("missing bucket: %d", w.Code)
	}
	if w := do(srv.handleBucket, "POST", url, nil, nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
	if w := do(srv.handleBucket, "GET", "/buckets/b/other", nil, nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown sub-resource: %d", w.Code)
	}

	if w := do(srv.handleBucket, "DELETE", url, nil, nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	if w = do(srv.handleBucket, "GET", url, nil, nil); strings.TrimSpace(w.Body.String()) != `{"rules":[]}` {
		t.Fatalf("rules not removed: %q", w.Body)
	}
}

// ---- metrics -------------------------------------------------------------------

func TestOperationFor(t *testing.T) {
	cases := []struct{ method, path, want string }{
		{"GET", "/buckets", "list_buckets"},
		{"PUT", "/buckets/b", "create_bucket"},
		{"DELETE", "/buckets/b", "delete_bucket"},
		{"GET", "/buckets/b/lifecycle", "get_lifecycle"},
		{"PUT", "/buckets/b/lifecycle", "put_lifecycle"},
		{"DELETE", "/buckets/b/lifecycle", "delete_lifecycle"},
		{"GET", "/objects/b", "list_objects"},
		{"PUT", "/objects/b/k/x", "put_object"},
		{"GET", "/objects/b/k", "get_object"},
		{"HEAD", "/objects/b/k", "head_object"},
		{"DELETE", "/objects/b/k", "delete_object"},
		{"GET", "/health", "health"},
		{"GET", "/metrics", "metrics"},
		{"BREW", "/objects/b/k", "other"}, // clients must not be able to mint label values
		{"GET", "/whatever/123", "other"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, c.path, nil)
		r.Method = c.method
		if got := operationFor(r); got != c.want {
			t.Errorf("%s %s = %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestMetricsEndpoint(t *testing.T) {
	srv := NewStorageServer(NewObjectStorage(t.TempDir()))
	h := metricsMiddleware(newMux(srv))
	call := func(method, target, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
		return w
	}

	call("PUT", "/buckets/m", "")
	if w := call("PUT", "/objects/m/a.log", string(logLines(500))); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	call("GET", "/objects/m/a.log", "")
	call("GET", "/objects/m/missing", "")

	body := call("GET", "/metrics", "").Body.String()
	for _, want := range []string{
		`storage_http_requests_total{code="200",operation="put_object"}`,
		`storage_http_requests_total{code="404",operation="get_object"}`,
		`storage_http_request_duration_seconds_count{operation="put_object"}`,
		`storage_ingested_logical_bytes_total`,
		`storage_ingested_stored_bytes_total`,
		`storage_checksum_failures_total{source="verify"}`,
		`storage_lifecycle_runs_total`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics is missing %s", want)
		}
	}
	if strings.Contains(body, `operation="metrics"`) {
		t.Error("scrapes should not be counted")
	}
}
