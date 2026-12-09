// Package ratelimit provides sliding-window rate limiting with pluggable
// backing stores (bounded in-memory, Redis/Garnet, and dependency-switched
// Redis-to-memory fallback), validated policy catalogs, and Gin middleware.
package ratelimit

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DefaultPolicyName is the fallback bucket used when no exact policy matches.
const DefaultPolicyName = "default"

// FailMode controls how a limiter responds when its backing store errors.
type FailMode string

const (
	// FailOpen allows requests when the limiter backend errors.
	FailOpen FailMode = "open"
	// FailClosed denies requests when the limiter backend errors.
	FailClosed FailMode = "closed"
)

var (
	// ErrPolicyNotFound means no exact or default policy exists for a bucket.
	ErrPolicyNotFound = errors.New("rate limit policy not found")
	// ErrInvalidPolicy means a policy is missing required fields or has invalid values.
	ErrInvalidPolicy = errors.New("invalid rate limit policy")
	// ErrInvalidKey means the caller supplied an empty rate-limit key.
	ErrInvalidKey = errors.New("invalid rate limit key")
)

// Policy describes a named sliding-window rate-limit bucket.
type Policy struct {
	Name     string
	Limit    int
	Window   time.Duration
	FailMode FailMode
}

// BucketSpec is an alias for Policy.
type BucketSpec = Policy

// Normalize trims and validates p, defaulting an empty FailMode to FailClosed.
func (p Policy) Normalize() (Policy, error) {
	return normalizePolicy(p)
}

func normalizePolicy(p Policy) (Policy, error) {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return Policy{}, fmt.Errorf("%w: name is required", ErrInvalidPolicy)
	}
	if p.Limit <= 0 {
		return Policy{}, fmt.Errorf("%w: limit must be greater than zero", ErrInvalidPolicy)
	}
	if p.Window < time.Millisecond {
		return Policy{}, fmt.Errorf("%w: window must be at least 1ms", ErrInvalidPolicy)
	}
	switch p.FailMode {
	case "":
		p.FailMode = FailClosed
	case FailOpen, FailClosed:
	default:
		return Policy{}, fmt.Errorf("%w: unsupported fail mode %q", ErrInvalidPolicy, p.FailMode)
	}
	return p, nil
}

// PolicyOverride represents a runtime override for a named policy in a Catalog.
// When FailMode is empty, MergeOverrides preserves the existing catalog
// policy's FailMode and defaults new policies to FailClosed.
type PolicyOverride struct {
	Limit    int
	Window   time.Duration
	FailMode FailMode
}

// Catalog is an immutable, validated collection of named rate-limit policies.
type Catalog struct {
	policies map[string]Policy
}

// NewCatalog validates and indexes policies by Name. If multiple policies share
// a Name, the later policy wins.
func NewCatalog(policies ...Policy) (*Catalog, error) {
	m := make(map[string]Policy, len(policies))
	for _, p := range policies {
		clean, err := normalizePolicy(p)
		if err != nil {
			return nil, err
		}
		m[clean.Name] = clean
	}
	return &Catalog{policies: m}, nil
}

// Merge returns a new Catalog with overrides validated and applied on top of c.
func (c *Catalog) Merge(overrides ...Policy) (*Catalog, error) {
	baseLen := 0
	if c != nil {
		baseLen = len(c.policies)
	}
	merged := make(map[string]Policy, baseLen+len(overrides))
	if c != nil {
		for k, v := range c.policies {
			merged[k] = v
		}
	}
	for _, p := range overrides {
		clean, err := normalizePolicy(p)
		if err != nil {
			return nil, err
		}
		merged[clean.Name] = clean
	}
	return &Catalog{policies: merged}, nil
}

// MergeOverrides returns a new Catalog with config overrides validated and
// applied on top of c. When an override leaves FailMode empty, an existing
// policy keeps its FailMode and a new policy defaults to FailClosed.
func (c *Catalog) MergeOverrides(overrides map[string]PolicyOverride) (*Catalog, error) {
	baseLen := 0
	if c != nil {
		baseLen = len(c.policies)
	}
	merged := make(map[string]Policy, baseLen+len(overrides))
	if c != nil {
		for k, v := range c.policies {
			merged[k] = v
		}
	}
	for rawName, ov := range overrides {
		name := strings.TrimSpace(rawName)
		failMode := ov.FailMode
		if failMode == "" {
			if existing, ok := merged[name]; ok {
				failMode = existing.FailMode
			} else {
				failMode = FailClosed
			}
		}
		clean, err := normalizePolicy(Policy{
			Name:     name,
			Limit:    ov.Limit,
			Window:   ov.Window,
			FailMode: failMode,
		})
		if err != nil {
			return nil, err
		}
		merged[clean.Name] = clean
	}
	return &Catalog{policies: merged}, nil
}

// Policy returns the exact policy for bucket, falling back to DefaultPolicyName.
func (c *Catalog) Policy(bucket string) (Policy, bool) {
	if c == nil {
		return Policy{}, false
	}
	bucket = strings.TrimSpace(bucket)
	if p, ok := c.policies[bucket]; ok {
		return p, true
	}
	p, ok := c.policies[DefaultPolicyName]
	return p, ok
}

// Exact returns the policy registered under bucket without falling back to
// DefaultPolicyName.
func (c *Catalog) Exact(bucket string) (Policy, bool) {
	if c == nil {
		return Policy{}, false
	}
	p, ok := c.policies[strings.TrimSpace(bucket)]
	return p, ok
}

// Policies returns all policies in the catalog sorted by Name.
func (c *Catalog) Policies() []Policy {
	if c == nil || len(c.policies) == 0 {
		return nil
	}
	out := make([]Policy, 0, len(c.policies))
	for _, p := range c.policies {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Policy) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Len returns the number of policies in the catalog.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.policies)
}
