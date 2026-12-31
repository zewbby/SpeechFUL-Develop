package authprivacy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/hotrank"
)

func TestHotRankCursorEncodingValidationAndBounds(t *testing.T) {
	policy := hotrank.DefaultPolicy()
	hash := policy.PolicyHash()
	bucket := int64(1798656000)
	version := hotrank.Version(bucket, hash)
	raw := encodeHotRankCursor(version, 17)
	decoded, err := decodeHotRankCursor(raw, hash)
	if err != nil || decoded.Version != version || decoded.LastRank != 17 {
		t.Fatalf("cursor roundtrip = %+v, %v", decoded, err)
	}
	if !HotRankCursorMatches(raw, version, 17) || HotRankCursorMatches(raw, version, 18) {
		t.Fatal("cursor match check incorrect")
	}
	for name, candidate := range map[string]string{
		"empty":            "",
		"not_base64":       "not*base64",
		"padded":           base64.URLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":1}`)),
		"unknown_field":    base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":1,"x":1}`)),
		"trailing_json":    base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":1}{}`)),
		"last_rank_zero":   base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":0}`)),
		"last_rank_high":   base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":101}`)),
		"bad_version":      base64.RawURLEncoding.EncodeToString([]byte(`{"version":"bad","last_rank":1}`)),
		"wrong_policy":     encodeHotRankCursor(hotrank.Version(bucket, strings.Repeat("a", 64)), 1),
		"wrong_bucket_len": base64.RawURLEncoding.EncodeToString([]byte(`{"version":"00000000001:` + hash[:8] + `","last_rank":1}`)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeHotRankCursor(candidate, hash); !errors.Is(err, errHotRankCursorInvalid) {
				t.Fatalf("invalid cursor accepted: %v", err)
			}
		})
	}
	// Policy change invalidates an otherwise valid cursor.
	changed := policy
	changed.Like = 9
	if _, err := decodeHotRankCursor(raw, changed.PolicyHash()); !errors.Is(err, errHotRankCursorInvalid) {
		t.Fatalf("cursor survived policy change: %v", err)
	}
}

func TestHotRankCandidateAndSnapshotValidation(t *testing.T) {
	first := uuid.NewString()
	second := uuid.NewString()
	items := []hotrank.Item{
		{ChannelID: "all", Rank: 1, PostID: first},
		{ChannelID: "all", Rank: 2, PostID: second},
	}
	candidates, ok := candidatesFromItems(items, "all")
	if !ok || len(candidates) != 2 || candidates[0].Rank != 1 || candidates[1].PostID != second {
		t.Fatalf("candidates = %+v, %v", candidates, ok)
	}
	for name, bad := range map[string][]hotrank.Item{
		"rank_gap":       {{ChannelID: "all", Rank: 2, PostID: first}},
		"duplicate_post": {{ChannelID: "all", Rank: 1, PostID: first}, {ChannelID: "all", Rank: 2, PostID: first}},
		"bad_post_id":    {{ChannelID: "all", Rank: 1, PostID: "bad"}},
		"wrong_channel":  {{ChannelID: "other", Rank: 1, PostID: first}},
		"uppercase_uuid": {{ChannelID: "all", Rank: 1, PostID: strings.ToUpper(first)}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := candidatesFromItems(bad, "all"); ok {
				t.Fatal("invalid candidates accepted")
			}
		})
	}
	policy := hotrank.DefaultPolicy()
	hash := policy.PolicyHash()
	bucket := int64(1798656000)
	snapshot := hotrank.Snapshot{
		Version: hotrank.Version(bucket, hash), BucketUnix: bucket, PolicyHash: hash,
	}
	if !validHotRankSnapshot(snapshot, hash, bucket+900, 900) {
		t.Fatal("900s snapshot rejected")
	}
	if validHotRankSnapshot(snapshot, hash, bucket+901, 900) ||
		validHotRankSnapshot(snapshot, hash, bucket-1, 900) ||
		validHotRankSnapshot(snapshot, strings.Repeat("0", 64), bucket, 900) ||
		validHotRankSnapshot(hotrank.Snapshot{Version: "001798656001:" + hash[:8], BucketUnix: bucket, PolicyHash: hash}, hash, bucket, 900) {
		t.Fatal("invalid snapshot accepted")
	}
}

func TestHotRankUnconfiguredReturnsUnavailable(t *testing.T) {
	_, err := (&Community{}).ReadHotRank(context.Background(), [32]byte{}, HotRankQuery{})
	var failure *PostError
	if !errors.As(err, &failure) || failure.Code != "HOT_RANK_UNAVAILABLE" || failure.Status != 503 || failure.RetryAfter != 5 {
		t.Fatalf("unconfigured hot rank error = %v", err)
	}
}

func TestHotRankCursorPayloadIsStableJSON(t *testing.T) {
	raw := encodeHotRankCursor("001798656000:9e1dc550", 3)
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err = json.Unmarshal(decoded, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload) != 2 || payload["version"] != "001798656000:9e1dc550" || payload["last_rank"] != float64(3) {
		t.Fatalf("unexpected cursor payload: %s", decoded)
	}
}
