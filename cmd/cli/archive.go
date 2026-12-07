package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// syncOpts turn `sync` (local dir -> bucket) into an archiver:
//
//	--min-age D       only archive files not modified for at least D (skips logs still being written)
//	--remove-source   delete each local file once its copy in the bucket is verified
type syncOpts struct {
	minAge       time.Duration
	minAgeSet    bool
	removeSource bool
}

type syncPlan struct {
	jobs     []job
	skipped  int // already in the bucket and identical
	tooNew   int // modified more recently than --min-age
	removals int // jobs that only delete a local file that is already archived
}

// parseAge is parseExpire, except that 0 / 0s is allowed ("no minimum age").
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "0" || s == "0s" {
		return 0, nil
	}
	d, err := parseExpire(s)
	if err != nil {
		return 0, usagef("invalid --min-age %q (examples: 24h, 7d, 0s)", s)
	}
	return d, nil
}

// splitSyncFlags pulls the archiver flags out of args (anywhere before "--") and
// returns the rest for parseOpts.
func splitSyncFlags(args []string) (syncOpts, []string, error) {
	var so syncOpts
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return so, append(rest, args[i:]...), nil
		case a == "--remove-source":
			so.removeSource = true
		case a == "--min-age" || strings.HasPrefix(a, "--min-age="):
			v := strings.TrimPrefix(a, "--min-age=")
			if a == "--min-age" {
				i++
				if i >= len(args) {
					return so, nil, usagef("--min-age needs a value (examples: 24h, 7d, 0s)")
				}
				v = args[i]
			}
			d, err := parseAge(v)
			if err != nil {
				return so, nil, err
			}
			so.minAge, so.minAgeSet = d, true
		default:
			rest = append(rest, a)
		}
	}
	return so, rest, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// removeArchivedJob deletes a local file whose identical copy is already in the
// bucket (for example because an earlier run was interrupted after uploading).
// The SHA-256 is re-checked right before deleting, so a file that changed since
// the plan was made is kept.
func (c *CLI) removeArchivedJob(local string, ob ObjectInfo) job {
	return job{desc: fmt.Sprintf("remove: %s (already archived)", local), run: func() error {
		if ob.SHA256 != "" {
			sum, err := fileSHA256(local)
			if err != nil {
				return err
			}
			if sum != ob.SHA256 {
				return fmt.Errorf("the file changed since the archived copy was made; keeping it")
			}
		}
		return os.Remove(local)
	}}
}

// planSyncUpWith plans an upload sync, honouring the archiver options. With
// removeSource, uploads become verified moves, and files that are already
// archived are removed locally.
func (c *CLI) planSyncUpWith(localDir string, dst remotePath, so syncOpts) (syncPlan, error) {
	var plan syncPlan
	if !isDir(localDir) {
		return plan, usagef("'%s' is not a directory", localDir)
	}
	remoteObjs, err := c.fetchUnder(dst)
	if err != nil {
		return plan, err
	}
	existing := make(map[string]ObjectInfo, len(remoteObjs))
	for _, ob := range remoteObjs {
		existing[relTo(ob.Key, dst.Key)] = ob
	}

	err = filepath.WalkDir(localDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			c.errorf("warning: skipping non-regular file %s\n", p)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if so.minAge > 0 && time.Since(fi.ModTime()) < so.minAge {
			plan.tooNew++
			c.debugf("skip: %s (modified less than %s ago)\n", p, so.minAge)
			return nil
		}
		rel, err := filepath.Rel(localDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		target := remotePath{dst.Bucket, joinKey(dst.Key, rel)}

		if ob, ok := existing[rel]; ok {
			same, herr := sameContent(p, fi.Size(), ob)
			if herr != nil {
				plan.jobs = append(plan.jobs, failJob("upload: "+p, herr))
				return nil
			}
			if same {
				if so.removeSource {
					plan.jobs = append(plan.jobs, c.removeArchivedJob(p, ob))
					plan.removals++
				} else {
					plan.skipped++
					c.debugf("skip: %s (unchanged)\n", p)
				}
				return nil
			}
		}
		plan.jobs = append(plan.jobs, c.uploadJob(p, target, so.removeSource))
		return nil
	})
	return plan, err
}
