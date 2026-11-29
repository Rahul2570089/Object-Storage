package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeServer struct {
	mu         sync.Mutex
	objs       map[string][]byte
	types      map[string]string
	corruptGet bool
	badPutSHA  bool
}

func newFake(t *testing.T) (*CLI, *fakeServer) {
	t.Helper()
	f := &fakeServer{objs: map[string][]byte{}, types: map[string]string{}}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return NewCLI(&Config{ServerUrl: ts.URL, Quiet: true}), f
}

func (f *fakeServer) info(id string) ObjectInfo {
	data := f.objs[id]
	m, s := md5.Sum(data), sha256.Sum256(data)
	_, key, _ := strings.Cut(id, "/")
	return ObjectInfo{Key: key, Size: int64(len(data)), ContentType: f.types[id],
		ETag: hex.EncodeToString(m[:]), SHA256: hex.EncodeToString(s[:]), LastModified: time.Now()}
}

func (f *fakeServer) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objs[id]
	return ok
}

func (f *fakeServer) put(id, content, ctype string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[id], f.types[id] = []byte(content), ctype
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.URL.Path == "/buckets" {
		json.NewEncoder(w).Encode([]BucketInfo{{Name: "b"}, {Name: "c"}})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/objects/")
	bucket, key, hasKey := strings.Cut(rest, "/")
	if !hasKey { // list
		out := []ObjectInfo{}
		for id := range f.objs {
			if strings.HasPrefix(id, bucket+"/") {
				out = append(out, f.info(id))
			}
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	id := bucket + "/" + key
	switch r.Method {
	case http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objs[id], f.types[id] = data, r.Header.Get("Content-Type")
		meta := f.info(id)
		if f.badPutSHA {
			meta.SHA256 = strings.Repeat("0", 64)
		}
		json.NewEncoder(w).Encode(meta)
	case http.MethodGet, http.MethodHead:
		data, ok := f.objs[id]
		if !ok {
			http.Error(w, "Object not found", http.StatusNotFound)
			return
		}
		meta := f.info(id)
		w.Header().Set("X-Content-SHA256", meta.SHA256)
		w.Header().Set("ETag", meta.ETag)
		w.Header().Set("Content-Type", f.types[id])
		if f.corruptGet {
			data = append([]byte("X"), data[1:]...)
		}
		w.Write(data)
	case http.MethodDelete:
		delete(f.objs, id)
		delete(f.types, id)
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUploadDownloadRoundTrip(t *testing.T) {
	c, f := newFake(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "hello")

	if err := c.uploadFile(filepath.Join(dir, "a.txt"), remotePath{"b", "x/my file #1.txt"}); err != nil {
		t.Fatal(err)
	}
	if !f.has("b/x/my file #1.txt") { // spaces and # must survive URL escaping
		t.Fatalf("object not stored; have %v", f.objs)
	}
	if _, err := c.downloadObject(remotePath{"b", "x/my file #1.txt"}, filepath.Join(dir, "out", "a.txt")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "out", "a.txt")); got != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestEmptyFileUpload(t *testing.T) {
	c, f := newFake(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "empty"), "")
	if err := c.uploadFile(filepath.Join(dir, "empty"), remotePath{"b", "empty"}); err != nil {
		t.Fatal(err)
	}
	if !f.has("b/empty") {
		t.Fatal("empty object not stored")
	}
}

func TestDownloadChecksumMismatchKeepsExistingFile(t *testing.T) {
	c, f := newFake(t)
	f.put("b/k", "good data", "text/plain")
	f.corruptGet = true

	dir := t.TempDir()
	dest := filepath.Join(dir, "out.txt")
	writeFile(t, dest, "precious original")

	_, err := c.downloadObject(remotePath{"b", "k"}, dest)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if got := readFile(t, dest); got != "precious original" {
		t.Fatalf("existing file was modified: %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestUploadDetectsServerHashMismatch(t *testing.T) {
	c, f := newFake(t)
	f.badPutSHA = true
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "data")
	err := c.uploadFile(filepath.Join(dir, "a"), remotePath{"b", "a"})
	if err == nil || !strings.Contains(err.Error(), "verification failed") {
		t.Fatalf("expected verification failure, got %v", err)
	}
}

func TestMoveSucceedsAndPreservesContentType(t *testing.T) {
	c, f := newFake(t)
	f.put("b/a.gz", "payload", "application/gzip")
	if err := c.move([]string{"b/a.gz", "s3://c/old/a.gz"}); err != nil {
		t.Fatal(err)
	}
	if f.has("b/a.gz") || !f.has("c/old/a.gz") {
		t.Fatalf("move incomplete: %v", f.objs)
	}
	if got := f.types["c/old/a.gz"]; got != "application/gzip" {
		t.Fatalf("content type changed to %q", got)
	}
}

func TestMoveKeepsSourceWhenCopyFails(t *testing.T) {
	c, f := newFake(t)
	f.put("b/a.txt", "payload", "text/plain")
	f.badPutSHA = true
	if err := c.move([]string{"b/a.txt", "s3://c/a.txt"}); err == nil {
		t.Fatal("expected an error")
	}
	if !f.has("b/a.txt") {
		t.Fatal("source was deleted even though the copy failed verification")
	}
	if f.has("c/a.txt") {
		t.Fatal("unverified copy should have been removed")
	}
}

func TestMoveOntoItselfIsRefused(t *testing.T) {
	c, f := newFake(t)
	f.put("b/a.txt", "payload", "text/plain")
	if err := c.move([]string{"b/a.txt", "s3://b/a.txt"}); err == nil {
		t.Fatal("expected an error")
	}
	if !f.has("b/a.txt") {
		t.Fatal("object was deleted by a self-move")
	}
}

func TestRecursiveRemoveUsesFolderSemantics(t *testing.T) {
	c, f := newFake(t)
	f.put("b/logs/app/1", "x", "")
	f.put("b/logs/app/sub/2", "x", "")
	f.put("b/logs/app2/3", "x", "")
	if err := c.remove([]string{"-r", "b/logs/app"}); err != nil {
		t.Fatal(err)
	}
	if f.has("b/logs/app/1") || f.has("b/logs/app/sub/2") {
		t.Fatal("objects under the prefix were not removed")
	}
	if !f.has("b/logs/app2/3") {
		t.Fatal("rm -r logs/app must not touch logs/app2")
	}
}

func TestRemoveRequiresKeyWithoutRecursive(t *testing.T) {
	c, _ := newFake(t)
	err := c.remove([]string{"b"})
	var ue *usageError
	if !errors.As(err, &ue) {
		t.Fatalf("expected a usage error, got %v", err)
	}
}

func TestSyncUpOnlyTransfersChanges(t *testing.T) {
	c, _ := newFake(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "aaaa")
	writeFile(t, filepath.Join(dir, "sub", "b.txt"), "bbbb")
	dst := remotePath{"b", "data"}

	jobs, skipped, err := c.planSyncUp(dir, dst)
	if err != nil || len(jobs) != 2 || skipped != 0 {
		t.Fatalf("first sync: jobs=%d skipped=%d err=%v", len(jobs), skipped, err)
	}
	if err := c.runJobs(jobs, false); err != nil {
		t.Fatal(err)
	}

	jobs, skipped, err = c.planSyncUp(dir, dst)
	if err != nil || len(jobs) != 0 || skipped != 2 {
		t.Fatalf("second sync should be a no-op: jobs=%d skipped=%d err=%v", len(jobs), skipped, err)
	}

	writeFile(t, filepath.Join(dir, "a.txt"), "AAAA")
	jobs, skipped, err = c.planSyncUp(dir, dst)
	if err != nil || len(jobs) != 1 || skipped != 1 {
		t.Fatalf("changed file: jobs=%d skipped=%d err=%v", len(jobs), skipped, err)
	}
}

func TestSyncDownOnlyTransfersChanges(t *testing.T) {
	c, f := newFake(t)
	f.put("b/data/a.txt", "aaaa", "")
	f.put("b/data/sub/b.txt", "bbbb", "")
	dir := t.TempDir()
	src := remotePath{"b", "data"}

	jobs, skipped, err := c.planSyncDown(src, dir)
	if err != nil || len(jobs) != 2 || skipped != 0 {
		t.Fatalf("first sync: jobs=%d skipped=%d err=%v", len(jobs), skipped, err)
	}
	if err := c.runJobs(jobs, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "sub", "b.txt")); got != "bbbb" {
		t.Fatalf("got %q", got)
	}
	jobs, skipped, _ = c.planSyncDown(src, dir)
	if len(jobs) != 0 || skipped != 2 {
		t.Fatalf("second sync should be a no-op: jobs=%d skipped=%d", len(jobs), skipped)
	}
}

func TestFolderSemanticsHelpers(t *testing.T) {
	cases := []struct {
		key, prefix string
		under       bool
		rel         string
	}{
		{"logs/a", "logs", true, "a"},
		{"logs/a", "logs/", true, "a"},
		{"logs2/a", "logs", false, "logs2/a"},
		{"logs", "logs", true, "logs"},
		{"a/b/c", "", true, "a/b/c"},
		{"logs/x/y", "logs", true, "x/y"},
	}
	for _, c := range cases {
		if got := under(c.key, c.prefix); got != c.under {
			t.Errorf("under(%q,%q) = %v", c.key, c.prefix, got)
		}
		if c.under {
			if got := relTo(c.key, c.prefix); got != c.rel {
				t.Errorf("relTo(%q,%q) = %q, want %q", c.key, c.prefix, got, c.rel)
			}
		}
	}
	for _, c := range []struct{ prefix, rel, want string }{
		{"", "a", "a"}, {"p", "a", "p/a"}, {"p/", "a", "p/a"}, {"p/q", "a/b", "p/q/a/b"},
	} {
		if got := joinKey(c.prefix, c.rel); got != c.want {
			t.Errorf("joinKey(%q,%q) = %q, want %q", c.prefix, c.rel, got, c.want)
		}
	}
}

func TestParseOpts(t *testing.T) {
	o, rest, err := parseOpts([]string{"b/x", "-r", "--dryrun", "./dst"})
	if err != nil || !o.recursive || !o.dryRun || len(rest) != 2 || rest[0] != "b/x" || rest[1] != "./dst" {
		t.Fatalf("flags after paths: %+v %v %v", o, rest, err)
	}
	if _, rest, _ := parseOpts([]string{"--", "-weird-name"}); len(rest) != 1 || rest[0] != "-weird-name" {
		t.Fatalf("-- should end option parsing, got %v", rest)
	}
	var ue *usageError
	if _, _, err := parseOpts([]string{"--bogus"}); !errors.As(err, &ue) {
		t.Fatalf("unknown option should be a usage error, got %v", err)
	}
}

func TestParseRemote(t *testing.T) {
	for in, want := range map[string]remotePath{
		"b":            {"b", ""},
		"b/k":          {"b", "k"},
		"b/dir/k.txt":  {"b", "dir/k.txt"},
		"s3://b/dir/k": {"b", "dir/k"},
		"s3://b/":      {"b", ""},
	} {
		got, err := parseRemote(in)
		if err != nil || got != want {
			t.Errorf("parseRemote(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	if _, err := parseRemote(""); err == nil {
		t.Error("empty path should be rejected")
	}
}

func TestClassifyPair(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "file.txt"), "x")
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	cases := []struct {
		src, dst string
		srcLocal bool
		dstLocal bool
	}{
		{"file.txt", "b/file.txt", true, false}, // upload
		{"b/file.txt", "out.txt", false, true},  // download to a plain file name
		{"b/file.txt", "./out/", false, true},   // explicit local destination
		{"b/a", "s3://c/a", false, false},       // bucket to bucket
	}
	for _, c := range cases {
		s, d, err := classifyPair(c.src, c.dst)
		if err != nil {
			t.Errorf("classifyPair(%q,%q): %v", c.src, c.dst, err)
			continue
		}
		if (s.local != "") != c.srcLocal || (d.local != "") != c.dstLocal {
			t.Errorf("classifyPair(%q,%q): srcLocal=%v dstLocal=%v", c.src, c.dst, s.local != "", d.local != "")
		}
	}
	if _, _, err := classifyPair("./a", "./b"); err == nil {
		t.Error("local-to-local should be rejected")
	}
	if s, d, err := classifyPair("s3://docs/x", "out.txt"); err != nil || s.remote == nil || d.local != "out.txt" {
		t.Errorf("s3:// should force remote: %+v %+v %v", s, d, err)
	}
	// A path that exists on disk is local even though it contains a slash.
	writeFile(t, filepath.Join(dir, "docs", "x.txt"), "x")
	if s, d, err := classifyPair("docs/x.txt", "b/x.txt"); err != nil || s.local == "" || d.remote == nil {
		t.Errorf("existing local path should be the source: %+v %+v %v", s, d, err)
	}
}
