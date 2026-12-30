// Package hotrank implements the PostgreSQL computation layer for Hot Rank v2:
// policy hashing, scoring SQL, immutable snapshot storage, retention cleanup and
// the background refresh worker. Redis publication and online reads are later
// phases and deliberately absent here.
package hotrank

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

const (
	// BucketSeconds is the 5-minute bucket alignment used by versions.
	BucketSeconds = int64(300)
	// DefaultFreshnessSeconds is the maximum accepted snapshot age (15 minutes).
	DefaultFreshnessSeconds = int64(900)
	// DefaultCandidateLimit is the per-channel and global candidate cap.
	DefaultCandidateLimit = 100
	// MaxCandidateLimit bounds candidate_limit so every snapshot stays small.
	MaxCandidateLimit = 100
)

// ErrInvalidPolicy marks policy validation failures.
var ErrInvalidPolicy = errors.New("invalid hot rank policy")

// Policy is the complete scoring policy. Struct field order is the canonical
// JSON field order used by PolicyHash, so do not reorder fields.
type Policy struct {
	Like             int     `json:"like"`
	Favorite         int     `json:"favorite"`
	Discussion       int     `json:"discussion"`
	WindowHours      int     `json:"windowHours"`
	HalfLifeHours    int     `json:"halfLifeHours"`
	SmoothingK       int     `json:"smoothingK"`
	Compression      string  `json:"compression"`
	CandidateLimit   int     `json:"candidateLimit"`
	NewAccountDays   int     `json:"newAccountDays"`
	NewAccountWeight float64 `json:"newAccountWeight"`
}

// DefaultPolicy returns the approved Hot Rank v2 defaults.
func DefaultPolicy() Policy {
	return Policy{
		Like:             1,
		Favorite:         2,
		Discussion:       3,
		WindowHours:      168,
		HalfLifeHours:    48,
		SmoothingK:       20,
		Compression:      "none",
		CandidateLimit:   DefaultCandidateLimit,
		NewAccountDays:   7,
		NewAccountWeight: 0.3,
	}
}

// Validate rejects out-of-range or non-finite policy parameters.
func (p Policy) Validate() error {
	if p.Like < 1 || p.Like > 100 {
		return fmt.Errorf("%w: like must be between 1 and 100", ErrInvalidPolicy)
	}
	if p.Favorite < 1 || p.Favorite > 100 {
		return fmt.Errorf("%w: favorite must be between 1 and 100", ErrInvalidPolicy)
	}
	if p.Discussion < 1 || p.Discussion > 100 {
		return fmt.Errorf("%w: discussion must be between 1 and 100", ErrInvalidPolicy)
	}
	if p.WindowHours < 1 || p.WindowHours > 336 {
		return fmt.Errorf("%w: windowHours must be between 1 and 336", ErrInvalidPolicy)
	}
	if p.HalfLifeHours < 1 || p.HalfLifeHours > 168 {
		return fmt.Errorf("%w: halfLifeHours must be between 1 and 168", ErrInvalidPolicy)
	}
	if p.SmoothingK < 0 || p.SmoothingK > 1000 {
		return fmt.Errorf("%w: smoothingK must be between 0 and 1000", ErrInvalidPolicy)
	}
	if p.Compression != "none" && p.Compression != "ln" {
		return fmt.Errorf("%w: compression must be none or ln", ErrInvalidPolicy)
	}
	if p.CandidateLimit < 1 || p.CandidateLimit > MaxCandidateLimit {
		return fmt.Errorf("%w: candidateLimit must be between 1 and %d", ErrInvalidPolicy, MaxCandidateLimit)
	}
	if p.NewAccountDays < 0 || p.NewAccountDays > 30 {
		return fmt.Errorf("%w: newAccountDays must be between 0 and 30", ErrInvalidPolicy)
	}
	if math.IsNaN(p.NewAccountWeight) || math.IsInf(p.NewAccountWeight, 0) ||
		p.NewAccountWeight <= 0 || p.NewAccountWeight > 1 {
		return fmt.Errorf("%w: newAccountWeight must be finite and in (0, 1]", ErrInvalidPolicy)
	}
	return nil
}

// CanonicalJSON returns the compact, fixed-field-order policy encoding.
func (p Policy) CanonicalJSON() ([]byte, error) {
	return json.Marshal(p)
}

// PolicyHash is the lowercase SHA-256 hex of CanonicalJSON. An invalid or
// non-finite policy produces the empty string; call Validate first.
func (p Policy) PolicyHash() string {
	data, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Version formats "<bucket_unix 12-digit zero padded>:<first 8 policy hash>".
func Version(bucketUnix int64, policyHash string) string {
	n := min(len(policyHash), 8)
	return fmt.Sprintf("%012d:%s", bucketUnix, policyHash[:n])
}
