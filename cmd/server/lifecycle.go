package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

var ErrInvalidLifecycle = errors.New("invalid lifecycle configuration")

const maxLifecycleRules = 100

// LifecycleRule expires objects whose last-modified time is older than
// ExpireAfter. Prefix is matched like a folder: "app" matches "app" and
// "app/...", never "app2/...". An empty prefix matches the whole bucket.
type LifecycleRule struct {
	ID          string `json:"id"`
	Prefix      string `json:"prefix"`
	ExpireAfter string `json:"expire_after"` // Go duration, e.g. "168h"
}

type LifecycleConfig struct {
	Rules []LifecycleRule `json:"rules"`
}

type LifecycleStats struct {
	Expired int
	Bytes   int64
	Errors  int
}

func validateLifecycle(rules []LifecycleRule) ([]LifecycleRule, error) {
	if len(rules) > maxLifecycleRules {
		return nil, fmt.Errorf("%w: at most %d rules", ErrInvalidLifecycle, maxLifecycleRules)
	}
	seen := make(map[string]bool, len(rules))
	out := make([]LifecycleRule, 0, len(rules))
	for i, r := range rules {
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" || len(r.ID) > 255 {
			return nil, fmt.Errorf("%w: rule %d needs an id (1-255 characters)", ErrInvalidLifecycle, i+1)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("%w: duplicate rule id %q", ErrInvalidLifecycle, r.ID)
		}
		seen[r.ID] = true

		r.Prefix = strings.TrimPrefix(r.Prefix, "/")
		if r.Prefix != "" && !validKey(strings.TrimSuffix(r.Prefix, "/")) {
			return nil, fmt.Errorf("%w: rule %q has an invalid prefix", ErrInvalidLifecycle, r.ID)
		}

		d, err := time.ParseDuration(r.ExpireAfter)
		if err != nil || d < time.Second {
			return nil, fmt.Errorf("%w: rule %q: expire_after must be a duration of at least 1s, like \"168h\"", ErrInvalidLifecycle, r.ID)
		}
		r.ExpireAfter = d.String()
		out = append(out, r)
	}
	return out, nil
}

// keyUnderPrefix has folder semantics, the same as the CLI's recursive commands.
func keyUnderPrefix(key, prefix string) bool {
	p := strings.TrimSuffix(prefix, "/")
	return p == "" || key == p || strings.HasPrefix(key, p+"/")
}

// SetBucketLifecycle replaces the bucket's rules. Passing no rules removes the
// configuration. Rules are stored in the bucket's metadata file.
func (storage *ObjectStorage) SetBucketLifecycle(bucketName string, rules []LifecycleRule) error {
	if !validBucket(bucketName) {
		return ErrInvalidName
	}
	clean, err := validateLifecycle(rules)
	if err != nil {
		return err
	}

	storage.bucketMu.RLock() // DeleteBucket takes the write lock
	defer storage.bucketMu.RUnlock()
	storage.lifecycleMu.Lock() // serialize load-modify-save of the bucket file
	defer storage.lifecycleMu.Unlock()

	if !storage.bucketExists(bucketName) {
		return ErrBucketNotFound
	}
	bucket, err := storage.loadBucketMetadata(bucketName)
	if err != nil {
		return err
	}
	bucket.Lifecycle = clean
	return storage.saveBucketMetaData(bucket)
}

func (storage *ObjectStorage) GetBucketLifecycle(bucketName string) ([]LifecycleRule, error) {
	if !validBucket(bucketName) {
		return nil, ErrInvalidName
	}
	if !storage.bucketExists(bucketName) {
		return nil, ErrBucketNotFound
	}
	bucket, err := storage.loadBucketMetadata(bucketName)
	if err != nil {
		return nil, err
	}
	if bucket.Lifecycle == nil {
		return []LifecycleRule{}, nil
	}
	return bucket.Lifecycle, nil
}

// expireIfOlder deletes the object only if it still hasn't been modified since
// cutoff. The check happens under the object's lock: a scan can take a while,
// and an overwrite that lands in between must not be deleted.
func (storage *ObjectStorage) expireIfOlder(bucketName, objectKey string, cutoff time.Time) (bool, error) {
	mu := storage.lockFor(bucketName, objectKey)
	mu.Lock()
	defer mu.Unlock()

	meta, err := storage.loadObjectMetadata(bucketName, objectKey)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // already gone
	}
	if err != nil {
		return false, err
	}
	if meta.LastModified.After(cutoff) {
		return false, nil // rewritten since the scan
	}
	if err := storage.removeObjectFiles(bucketName, objectKey); err != nil {
		return false, err
	}
	return true, nil
}

// RunLifecycleOnce applies every bucket's rules as of `now`.
func (storage *ObjectStorage) RunLifecycleOnce(now time.Time) LifecycleStats {
	var stats LifecycleStats
	buckets, err := storage.ListBuckets()
	if err != nil {
		log.Printf("lifecycle: listing buckets: %v", err)
		stats.Errors++
		return stats
	}
	for _, b := range buckets {
		if len(b.Lifecycle) > 0 {
			storage.expireBucket(b, now, &stats)
		}
	}
	lifecycleRuns.Inc()
	lifecycleLastRun.SetToCurrentTime()
	return stats
}

func (storage *ObjectStorage) expireBucket(b Bucket, now time.Time, stats *LifecycleStats) {
	type rule struct {
		prefix string
		after  time.Duration
	}
	rules := make([]rule, 0, len(b.Lifecycle))
	for _, r := range b.Lifecycle {
		if d, err := time.ParseDuration(r.ExpireAfter); err == nil {
			rules = append(rules, rule{r.Prefix, d})
		}
	}

	objs, err := storage.ListObjects(b.Name)
	if err != nil {
		log.Printf("lifecycle: listing %s: %v", b.Name, err)
		stats.Errors++
		return
	}
	for _, o := range objs {
		var after time.Duration
		matched := false
		for _, r := range rules { // if several rules match, the shortest wins
			if keyUnderPrefix(o.Key, r.prefix) && (!matched || r.after < after) {
				after, matched = r.after, true
			}
		}
		if !matched {
			continue
		}
		cutoff := now.Add(-after)
		if o.LastModified.After(cutoff) {
			continue
		}
		expired, err := storage.expireIfOlder(b.Name, o.Key, cutoff)
		if err != nil {
			log.Printf("lifecycle: expiring %s/%s: %v", b.Name, o.Key, err)
			stats.Errors++
			continue
		}
		if expired {
			stats.Expired++
			stats.Bytes += o.Size
			objectsExpired.WithLabelValues(b.Name).Inc()
		}
	}
}

// StartLifecycle runs a pass immediately (so a restarted server catches up on
// overdue objects), then once per interval until ctx is cancelled.
func (storage *ObjectStorage) StartLifecycle(ctx context.Context, interval time.Duration) {
	go func() {
		run := func() {
			s := storage.RunLifecycleOnce(time.Now())
			if s.Expired > 0 || s.Errors > 0 {
				log.Printf("lifecycle: expired %d objects (%d bytes), %d errors", s.Expired, s.Bytes, s.Errors)
			}
		}
		run()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				run()
			}
		}
	}()
}
