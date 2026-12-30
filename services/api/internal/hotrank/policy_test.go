package hotrank

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func TestDefaultPolicyCanonicalJSONHashAndVersion(t *testing.T) {
	policy := DefaultPolicy()
	const canonical = `{"like":1,"favorite":2,"discussion":3,"windowHours":168,"halfLifeHours":48,"smoothingK":20,"compression":"none","candidateLimit":100,"newAccountDays":7,"newAccountWeight":0.3}`
	data, err := policy.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != canonical {
		t.Fatalf("canonical JSON = %s, want %s", data, canonical)
	}
	const wantHash = "9e1dc550d7456186cf46f80c2ab0f92d37a798ee91dff2c54b7ded48c53a2b05"
	if got := policy.PolicyHash(); got != wantHash {
		t.Fatalf("policy hash = %s, want %s", got, wantHash)
	}
	if got := Version(1798656000, wantHash); got != "001798656000:9e1dc550" {
		t.Fatalf("version = %s", got)
	}
	if got := Version(12345, wantHash); got != "000000012345:9e1dc550" {
		t.Fatalf("padded version = %s", got)
	}
}

func TestPolicyValidate(t *testing.T) {
	valid := []Policy{
		DefaultPolicy(),
		func() Policy {
			p := DefaultPolicy()
			p.Like = 1
			p.Favorite = 1
			p.Discussion = 1
			p.WindowHours = 1
			p.HalfLifeHours = 1
			p.SmoothingK = 0
			p.Compression = "ln"
			p.CandidateLimit = 1
			p.NewAccountDays = 0
			p.NewAccountWeight = 1
			return p
		}(),
		func() Policy {
			p := DefaultPolicy()
			p.Like = 100
			p.Favorite = 100
			p.Discussion = 100
			p.WindowHours = 336
			p.HalfLifeHours = 168
			p.SmoothingK = 1000
			p.Compression = "none"
			p.CandidateLimit = 100
			p.NewAccountDays = 30
			p.NewAccountWeight = 0.0001
			return p
		}(),
	}
	for i, policy := range valid {
		if err := policy.Validate(); err != nil {
			t.Fatalf("valid policy %d rejected: %v", i, err)
		}
	}
	cases := []struct {
		name   string
		change func(*Policy)
	}{
		{"like_zero", func(p *Policy) { p.Like = 0 }},
		{"like_high", func(p *Policy) { p.Like = 101 }},
		{"favorite_zero", func(p *Policy) { p.Favorite = 0 }},
		{"favorite_high", func(p *Policy) { p.Favorite = 101 }},
		{"discussion_zero", func(p *Policy) { p.Discussion = 0 }},
		{"discussion_high", func(p *Policy) { p.Discussion = 101 }},
		{"window_zero", func(p *Policy) { p.WindowHours = 0 }},
		{"window_high", func(p *Policy) { p.WindowHours = 337 }},
		{"half_life_zero", func(p *Policy) { p.HalfLifeHours = 0 }},
		{"half_life_high", func(p *Policy) { p.HalfLifeHours = 169 }},
		{"smoothing_negative", func(p *Policy) { p.SmoothingK = -1 }},
		{"smoothing_high", func(p *Policy) { p.SmoothingK = 1001 }},
		{"compression_empty", func(p *Policy) { p.Compression = "" }},
		{"compression_unknown", func(p *Policy) { p.Compression = "gzip" }},
		{"compression_case", func(p *Policy) { p.Compression = "LN" }},
		{"candidate_limit_zero", func(p *Policy) { p.CandidateLimit = 0 }},
		{"candidate_limit_high", func(p *Policy) { p.CandidateLimit = 101 }},
		{"new_account_days_negative", func(p *Policy) { p.NewAccountDays = -1 }},
		{"new_account_days_high", func(p *Policy) { p.NewAccountDays = 31 }},
		{"new_account_weight_zero", func(p *Policy) { p.NewAccountWeight = 0 }},
		{"new_account_weight_negative", func(p *Policy) { p.NewAccountWeight = -0.1 }},
		{"new_account_weight_high", func(p *Policy) { p.NewAccountWeight = 1.01 }},
		{"new_account_weight_nan", func(p *Policy) { p.NewAccountWeight = math.NaN() }},
		{"new_account_weight_inf", func(p *Policy) { p.NewAccountWeight = math.Inf(1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultPolicy()
			tc.change(&policy)
			if err := policy.Validate(); !errors.Is(err, ErrInvalidPolicy) {
				t.Fatalf("Validate() = %v, want ErrInvalidPolicy", err)
			}
		})
	}
	if (Policy{NewAccountWeight: math.NaN()}).PolicyHash() != "" {
		t.Fatal("non-finite policy produced a hash")
	}
}

func TestPolicyHashChangesWithEveryField(t *testing.T) {
	base := DefaultPolicy()
	baseHash := base.PolicyHash()
	if len(baseHash) != 64 || strings.Trim(baseHash, "0123456789abcdef") != "" {
		t.Fatalf("hash is not 64 lowercase hex characters: %q", baseHash)
	}
	mutations := []func(*Policy){
		func(p *Policy) { p.Like = 2 },
		func(p *Policy) { p.Favorite = 3 },
		func(p *Policy) { p.Discussion = 4 },
		func(p *Policy) { p.WindowHours = 100 },
		func(p *Policy) { p.HalfLifeHours = 24 },
		func(p *Policy) { p.SmoothingK = 21 },
		func(p *Policy) { p.Compression = "ln" },
		func(p *Policy) { p.CandidateLimit = 50 },
		func(p *Policy) { p.NewAccountDays = 8 },
		func(p *Policy) { p.NewAccountWeight = 0.5 },
	}
	for i, mutate := range mutations {
		policy := base
		mutate(&policy)
		if policy.PolicyHash() == baseHash {
			t.Fatalf("mutation %d did not change the policy hash", i)
		}
	}
}
