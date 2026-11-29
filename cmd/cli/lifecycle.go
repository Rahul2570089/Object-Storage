package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type lifecycleRule struct {
	ID          string `json:"id"`
	Prefix      string `json:"prefix"`
	ExpireAfter string `json:"expire_after"`
}

type lifecycleConfig struct {
	Rules []lifecycleRule `json:"rules"`
}

const lifecycleUsage = `usage:
  storage-cli lifecycle get <bucket>
  storage-cli lifecycle add <bucket> <prefix|-> <after> [--id ID]    (after: 30d, 36h, 90m, 30s; "-" = whole bucket)
  storage-cli lifecycle rm <bucket> [id]`

// parseExpire accepts Go durations plus a "d" suffix for days.
func parseExpire(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, usagef("invalid expiry %q (examples: 30d, 36h, 90m)", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, usagef("invalid expiry %q (examples: 30d, 36h, 90m)", s)
	}
	return d, nil
}

// splitIDFlag pulls --id out of args so it can appear anywhere.
func splitIDFlag(args []string) (id string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--id":
			if i+1 >= len(args) {
				return "", nil, usagef("--id needs a value")
			}
			id = args[i+1]
			i++
		case strings.HasPrefix(a, "--id="):
			id = strings.TrimPrefix(a, "--id=")
		default:
			rest = append(rest, a)
		}
	}
	return id, rest, nil
}

func defaultRuleID(prefix, after string) string {
	name := strings.NewReplacer("/", "-").Replace(strings.Trim(prefix, "/"))
	if name == "" {
		name = "all"
	}
	return "expire-" + name + "-" + after
}

func (c *CLI) lifecycleURL(bucket string) string { return c.bucketURL(bucket) + "/lifecycle" }

func (c *CLI) fetchLifecycle(bucket string) ([]lifecycleRule, error) {
	resp, err := c.client.Get(c.lifecycleURL(bucket))
	if err != nil {
		return nil, fmt.Errorf("failed to get lifecycle rules: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("bucket '%s' not found", bucket)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, httpError(resp, "failed to get lifecycle rules")
	}
	var cfg lifecycleConfig
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return cfg.Rules, nil
}

func (c *CLI) putLifecycle(bucket string, rules []lifecycleRule) error {
	body, err := json.Marshal(lifecycleConfig{Rules: rules})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, c.lifecycleURL(bucket), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to set lifecycle rules: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("bucket '%s' not found", bucket)
	}
	if resp.StatusCode != http.StatusOK {
		return httpError(resp, "failed to set lifecycle rules")
	}
	return nil
}

func (c *CLI) lifecycle(args []string) error {
	if len(args) == 0 {
		return usagef("%s", lifecycleUsage)
	}
	switch args[0] {
	case "get":
		return c.lifecycleGet(args[1:])
	case "add":
		return c.lifecycleAdd(args[1:])
	case "rm", "remove":
		return c.lifecycleRemove(args[1:])
	default:
		return usagef("%s", lifecycleUsage)
	}
}

func (c *CLI) lifecycleGet(args []string) error {
	if len(args) != 1 {
		return usagef("%s", lifecycleUsage)
	}
	bucket := strings.TrimSuffix(strings.TrimPrefix(args[0], remoteScheme), "/")
	rules, err := c.fetchLifecycle(bucket)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		fmt.Printf("No lifecycle rules on bucket '%s'.\n", bucket)
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RULE ID\tPREFIX\tEXPIRE AFTER")
	fmt.Fprintln(w, "-------\t------\t------------")
	for _, r := range rules {
		prefix := r.Prefix
		if prefix == "" {
			prefix = "(whole bucket)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", r.ID, prefix, r.ExpireAfter)
	}
	return w.Flush()
}

// lifecycleAdd adds a rule, or replaces the rule with the same id, so running
// the same command twice is harmless.
func (c *CLI) lifecycleAdd(args []string) error {
	id, rest, err := splitIDFlag(args)
	if err != nil {
		return err
	}
	if len(rest) != 3 {
		return usagef("%s", lifecycleUsage)
	}
	bucket := strings.TrimSuffix(strings.TrimPrefix(rest[0], remoteScheme), "/")
	prefix := rest[1]
	if prefix == "-" {
		prefix = ""
	}
	d, err := parseExpire(rest[2])
	if err != nil {
		return err
	}
	if id == "" {
		id = defaultRuleID(prefix, rest[2])
	}

	rules, err := c.fetchLifecycle(bucket)
	if err != nil {
		return err
	}
	rule := lifecycleRule{ID: id, Prefix: prefix, ExpireAfter: d.String()}
	replaced := false
	for i := range rules {
		if rules[i].ID == id {
			rules[i], replaced = rule, true
		}
	}
	if !replaced {
		rules = append(rules, rule)
	}
	if err := c.putLifecycle(bucket, rules); err != nil {
		return err
	}

	where := "under '" + prefix + "'"
	if prefix == "" {
		where = "in the whole bucket"
	}
	c.infof("Rule '%s' set on bucket '%s': objects %s expire %s after upload.\n", id, bucket, where, d)
	return nil
}

func (c *CLI) lifecycleRemove(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usagef("%s", lifecycleUsage)
	}
	bucket := strings.TrimSuffix(strings.TrimPrefix(args[0], remoteScheme), "/")

	if len(args) == 1 { // remove every rule
		req, err := http.NewRequest(http.MethodDelete, c.lifecycleURL(bucket), nil)
		if err != nil {
			return fmt.Errorf("failed to create request: %w", err)
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to remove lifecycle rules: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("bucket '%s' not found", bucket)
		}
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			return httpError(resp, "failed to remove lifecycle rules")
		}
		c.infof("All lifecycle rules removed from bucket '%s'.\n", bucket)
		return nil
	}

	rules, err := c.fetchLifecycle(bucket)
	if err != nil {
		return err
	}
	var kept []lifecycleRule
	for _, r := range rules {
		if r.ID != args[1] {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(rules) {
		return fmt.Errorf("bucket '%s' has no rule '%s'", bucket, args[1])
	}
	if err := c.putLifecycle(bucket, kept); err != nil {
		return err
	}
	c.infof("Rule '%s' removed from bucket '%s'.\n", args[1], bucket)
	return nil
}
