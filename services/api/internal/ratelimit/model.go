// Package ratelimit implements bounded, shared admission. Inputs are purpose-
// separated digests; HTTP credentials and business content never enter Redis.
package ratelimit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync/atomic"
	"time"
)

type Mode string

const (
	Off     Mode = "off"
	Observe Mode = "observe"
	Enforce Mode = "enforce"
)

var (
	ErrPolicyMismatch = errors.New("shared admission policy does not match durable namespace")
	ErrUnavailable    = errors.New("shared admission unavailable")
	ErrLost           = errors.New("shared admission state lost")
	ErrCapacity       = errors.New("shared admission capacity exhausted")
	ErrConflict       = errors.New("shared admission fingerprint conflict")
	ErrStaleProof     = errors.New("shared admission proof belongs to a closed generation")
)

// Limits are integer units and milliseconds. A rule has either exact sliding
// windows or a fixed-point token bucket, never both.
type Window struct {
	Milliseconds int64 `json:"ms"`
	Limit        int64 `json:"limit"`
}
type Bucket struct {
	Capacity  int64 `json:"capacity"`
	PerSecond int64 `json:"perSecond"`
}
type Rule struct {
	Action  string   `json:"action"`
	Mode    Mode     `json:"mode"`
	Windows []Window `json:"windows,omitempty"`
	Bucket  *Bucket  `json:"bucket,omitempty"`
	Failure string   `json:"failure"` // reject, local-read, verified-db
}
type Charge struct {
	Action string `json:"action"`
	Cost   int64  `json:"cost"`
}
type Proof struct {
	ExpectedGeneration int64  `json:"expectedGeneration,omitempty"`
	Operation          string `json:"operation,omitempty"`
	Fingerprint        string `json:"fingerprint,omitempty"`
	Nonce              string `json:"nonce,omitempty"`
	Incarnation        string `json:"incarnation,omitempty"`
	Deadline           int64  `json:"deadline,omitempty"`
}
type Decision struct {
	Allowed     bool
	Replay      bool
	WouldDeny   bool
	RetryAfter  int
	Incarnation string
	Generation  int64
	Reserved    int64
}

// A durable store is deliberately outside Redis. Recovery atomically increments
// its generation once and persists a barrier before replacing an empty cache.
// Initial initialization is an explicit administrative operation.
type Namespace struct {
	PolicyHash     string
	RecoveryWindow time.Duration
	Evicted        int64 // transient observed Redis counter, committed in the sentinel
	Generation     int64
	RunID          string
	State          string
	BarrierUntil   time.Time
	DirtyUntil     *time.Time
}
type NamespaceStore interface {
	Load(context.Context) (Namespace, error)
	Recover(context.Context, int64, string, time.Duration) (Namespace, error)
	Activate(context.Context, int64, string) (Namespace, error)
}
type Metric struct {
	Requests, Allowed, Denied, WouldDeny, Errors, Fallbacks uint64
	Nanoseconds                                             uint64
}
type Metrics struct {
	// The action map is populated before the controller starts serving.
	actions map[string]*metricCounters
}

type metricCounters struct {
	allowed, denied, wouldDeny, errors, fallbacks atomic.Uint64
	other, nanoseconds                            atomic.Uint64
}

func newMetrics(rules []Rule) Metrics {
	actions := make(map[string]*metricCounters, len(rules)+2)
	actions[metadataLoadAction] = &metricCounters{}
	actions[metadataRecoverAction] = &metricCounters{}
	for _, rule := range rules {
		actions[rule.Action] = &metricCounters{}
	}
	return Metrics{actions: actions}
}

func (m *Metrics) add(action, outcome string, elapsed time.Duration) {
	v := m.actions[action]
	if v == nil {
		return
	}
	v.nanoseconds.Add(uint64(elapsed))
	switch outcome {
	case "allow":
		v.allowed.Add(1)
	case "deny":
		v.denied.Add(1)
	case "would-deny":
		v.wouldDeny.Add(1)
	case "error":
		v.errors.Add(1)
	case "fallback":
		v.fallbacks.Add(1)
	default:
		v.other.Add(1)
	}
}

// Snapshot samples each monitoring counter independently.
func (m *Metrics) Snapshot() map[string]Metric {
	out := make(map[string]Metric, len(m.actions))
	for action, v := range m.actions {
		metric := Metric{
			Allowed: v.allowed.Load(), Denied: v.denied.Load(),
			WouldDeny: v.wouldDeny.Load(), Errors: v.errors.Load(), Fallbacks: v.fallbacks.Load(),
			Nanoseconds: v.nanoseconds.Load(),
		}
		metric.Requests = metric.Allowed + metric.Denied + metric.WouldDeny + metric.Errors + metric.Fallbacks + v.other.Load()
		if metric.Requests > 0 {
			out[action] = metric
		}
	}
	return out
}

// Digest has distinct domain, purpose and value frames. The value is never
// returned or retained, nor exposed as an observable metrics label.
func Digest(key [32]byte, domain, purpose, value string) string {
	h := hmac.New(sha256.New, key[:])
	h.Write([]byte("HNUHOLE/SHARED-LIMIT/V1\x00" + domain + "\x00" + purpose + "\x00" + value))
	return hex.EncodeToString(h.Sum(nil))
}
