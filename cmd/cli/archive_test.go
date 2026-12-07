package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func ageFile(t *testing.T, path string, age time.Duration) {
	t.Helper()
	ts := time.Now().Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatal(err)
	}
}

// logDir creates two old rotated logs (one nested) and one fresh log.
func logDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "old.log"), "old log line\n")
	writeFile(t, filepath.Join(dir, "2026", "11", "old2.log"), "another old line\n")
	writeFile(t, filepath.Join(dir, "fresh.log"), "still being written\n")
	ageFile(t, filepath.Join(dir, "old.log"), 72*time.Hour)
	ageFile(t, filepath.Join(dir, "2026", "11", "old2.log"), 72*time.Hour)
	ageFile(t, filepath.Join(dir, "fresh.log"), time.Minute)
	return dir
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0": 0, "0s": 0, "90m": 90 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour,
	} {
		if got, err := parseAge(in); err != nil || got != want {
			t.Errorf("parseAge(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	var ue *usageError
	for _, bad := range []string{"", "abc", "-1h", "1.5d", "d"} {
		if _, err := parseAge(bad); !errors.As(err, &ue) {
			t.Errorf("parseAge(%q) should be a usage error, got %v", bad, err)
		}
	}
}

func TestSplitSyncFlags(t *testing.T) {
	so, rest, err := splitSyncFlags([]string{"--min-age", "24h", "./logs", "--remove-source", "b/p", "--dryrun"})
	if err != nil || so.minAge != 24*time.Hour || !so.minAgeSet || !so.removeSource {
		t.Fatalf("separate value: %+v %v", so, err)
	}
	if len(rest) != 3 || rest[0] != "./logs" || rest[1] != "b/p" || rest[2] != "--dryrun" {
		t.Fatalf("remaining args should be untouched, got %v", rest)
	}
	if so, _, err := splitSyncFlags([]string{"--min-age=7d", "a", "b"}); err != nil || so.minAge != 7*24*time.Hour {
		t.Fatalf("--min-age=VALUE: %+v %v", so, err)
	}
	if so, _, _ := splitSyncFlags([]string{"--min-age", "0s"}); !so.minAgeSet || so.minAge != 0 {
		t.Fatalf("0s must count as set: %+v", so)
	}
	if _, rest, _ := splitSyncFlags([]string{"--", "--remove-source"}); len(rest) != 2 || rest[1] != "--remove-source" {
		t.Fatalf("flags after -- are paths, got %v", rest)
	}
	var ue *usageError
	if _, _, err := splitSyncFlags([]string{"--min-age"}); !errors.As(err, &ue) {
		t.Fatalf("missing value: %v", err)
	}
	if _, _, err := splitSyncFlags([]string{"--min-age", "soon"}); !errors.As(err, &ue) {
		t.Fatalf("bad value: %v", err)
	}
}

func TestMinAgeSkipsRecentFiles(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	plan, err := c.planSyncUpWith(dir, remotePath{"b", "arch"}, syncOpts{minAge: 24 * time.Hour, minAgeSet: true})
	if err != nil || len(plan.jobs) != 2 || plan.tooNew != 1 || plan.removals != 0 {
		t.Fatalf("plan: jobs=%d tooNew=%d removals=%d err=%v", len(plan.jobs), plan.tooNew, plan.removals, err)
	}
	if err := c.runJobs(plan.jobs, false); err != nil {
		t.Fatal(err)
	}
	if !f.has("b/arch/old.log") || !f.has("b/arch/2026/11/old2.log") || f.has("b/arch/fresh.log") {
		t.Fatalf("wrong objects in the bucket: %v", f.objs)
	}
	for _, p := range []string{"old.log", "fresh.log"} { // without --remove-source nothing is deleted locally
		if !fileExists(filepath.Join(dir, p)) {
			t.Fatalf("%s was removed without --remove-source", p)
		}
	}
}

func TestArchiveMovesOldFilesAndKeepsFreshOnes(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	if err := c.sync([]string{"--min-age", "24h", "--remove-source", dir, "b/arch"}); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dir, "old.log")) || fileExists(filepath.Join(dir, "2026", "11", "old2.log")) {
		t.Fatal("archived files should be gone locally")
	}
	if !fileExists(filepath.Join(dir, "fresh.log")) || f.has("b/arch/fresh.log") {
		t.Fatal("the fresh file must stay local and must not be uploaded")
	}
	if got := string(f.objs["b/arch/2026/11/old2.log"]); got != "another old line\n" {
		t.Fatalf("archived content = %q", got)
	}
}

func TestArchiveKeepsLocalFileWhenUploadFailsVerification(t *testing.T) {
	c, f := newFake(t)
	f.badPutSHA = true
	dir := logDir(t)
	if err := c.sync([]string{"--min-age", "24h", "--remove-source", dir, "b/arch"}); err == nil {
		t.Fatal("expected a failure")
	}
	if !fileExists(filepath.Join(dir, "old.log")) || !fileExists(filepath.Join(dir, "2026", "11", "old2.log")) {
		t.Fatal("local files must survive a failed upload")
	}
}

func TestArchiveRecoversFromInterruptedRunAndIsIdempotent(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	// An earlier run uploaded old.log but crashed before deleting it.
	f.put("b/arch/old.log", "old log line\n", "text/plain")

	plan, err := c.planSyncUpWith(dir, remotePath{"b", "arch"}, syncOpts{minAge: 24 * time.Hour, minAgeSet: true, removeSource: true})
	if err != nil || plan.removals != 1 || len(plan.jobs) != 2 { // 1 removal-only + 1 upload
		t.Fatalf("plan: jobs=%d removals=%d err=%v", len(plan.jobs), plan.removals, err)
	}
	if err := c.runJobs(plan.jobs, false); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dir, "old.log")) {
		t.Fatal("the already-archived file should have been removed locally")
	}

	// Running again finds nothing left to do.
	plan, err = c.planSyncUpWith(dir, remotePath{"b", "arch"}, syncOpts{minAge: 24 * time.Hour, minAgeSet: true, removeSource: true})
	if err != nil || len(plan.jobs) != 0 || plan.tooNew != 1 {
		t.Fatalf("second run: jobs=%d tooNew=%d err=%v", len(plan.jobs), plan.tooNew, err)
	}
}

func TestChangedFileIsReuploadedAndMoved(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	f.put("b/arch/old.log", "an older, different version\n", "text/plain")
	if err := c.sync([]string{"--min-age", "24h", "--remove-source", dir, "b/arch"}); err != nil {
		t.Fatal(err)
	}
	if got := string(f.objs["b/arch/old.log"]); got != "old log line\n" {
		t.Fatalf("the bucket should hold the newer content, got %q", got)
	}
	if fileExists(filepath.Join(dir, "old.log")) {
		t.Fatal("local file should be removed after the verified re-upload")
	}
}

func TestRemoveArchivedJobKeepsAFileThatChanged(t *testing.T) {
	c, _ := newFake(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "a.log")
	writeFile(t, p, "content at archive time\n")
	sum, err := fileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	job := c.removeArchivedJob(p, ObjectInfo{Key: "a.log", SHA256: sum})

	writeFile(t, p, "someone appended to it afterwards\n")
	if err := job.run(); err == nil {
		t.Fatal("expected the job to refuse")
	}
	if !fileExists(p) {
		t.Fatal("a changed file must be kept")
	}

	writeFile(t, p, "content at archive time\n") // back to what was archived
	if err := job.run(); err != nil || fileExists(p) {
		t.Fatalf("unchanged file should be removed: %v", err)
	}
}

func TestRemoveSourceNeedsMinAge(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	var ue *usageError
	if err := c.sync([]string{"--remove-source", dir, "b/arch"}); !errors.As(err, &ue) {
		t.Fatalf("expected a usage error, got %v", err)
	}
	if !fileExists(filepath.Join(dir, "old.log")) || len(f.objs) != 0 {
		t.Fatal("nothing may happen when the command is refused")
	}
	// Explicitly allowing any age works, including the fresh file.
	if err := c.sync([]string{"--min-age", "0s", "--remove-source", dir, "b/arch"}); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dir, "fresh.log")) || !f.has("b/arch/fresh.log") {
		t.Fatal("--min-age 0s should archive every file")
	}
}

func TestArchiveFlagsOnlyApplyToUploads(t *testing.T) {
	c, f := newFake(t)
	f.put("b/arch/x", "x", "text/plain")
	var ue *usageError
	for _, flag := range [][]string{{"--min-age", "1h"}, {"--min-age", "0s", "--remove-source"}} {
		args := append(append([]string{}, flag...), "b/arch", t.TempDir())
		if err := c.sync(args); !errors.As(err, &ue) {
			t.Errorf("%v: expected a usage error, got %v", flag, err)
		}
	}
	if !f.has("b/arch/x") {
		t.Fatal("the bucket must be untouched")
	}
}

func TestArchiveDryRunChangesNothing(t *testing.T) {
	c, f := newFake(t)
	dir := logDir(t)
	if err := c.sync([]string{"--dryrun", "--min-age", "24h", "--remove-source", dir, "b/arch"}); err != nil {
		t.Fatal(err)
	}
	if len(f.objs) != 0 || !fileExists(filepath.Join(dir, "old.log")) {
		t.Fatal("a dry run must not upload or delete anything")
	}
}
