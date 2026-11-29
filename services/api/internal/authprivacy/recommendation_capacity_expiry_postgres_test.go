package authprivacy_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func recoPublicErrorCode(t *testing.T, r recoHTTPResult) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("public error body: %v; %s", err, r.body)
	}
	return body.Error.Code
}

func assertCapacityExpiryWithholdsContext(t *testing.T, s *recoHTTPS, intent []byte) {
	t.Helper()
	r := s.check(s.request("GET", "/api/v1/feed", s.lab.Reader.SessionToken, nil), 200)
	if r.headers.Get("Recommendation-Version") != "1" || r.headers.Get("Recommendation-Available") != "false" {
		t.Fatalf("expired measurement advertised a context: %v", r.headers)
	}
	for _, header := range []string{"Recommendation-Context", "Recommendation-Issued-At", "Recommendation-Create-Before"} {
		if r.headers.Get(header) != "" {
			t.Fatalf("expired measurement leaked %s", header)
		}
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(r.body, &body) != nil || body["items"] == nil || body["nextCursor"] == nil {
		t.Fatalf("chronological feed body changed: %s", r.body)
	}

	refused := s.check(s.request("POST", "/api/v1/feed/recommendation/start", s.lab.Reader.SessionToken, intent), 503)
	if code := recoPublicErrorCode(t, refused); code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("start after measurement expiry: %s", code)
	}
	if s.lab.Rounds(t) != 0 {
		t.Fatal("expired measurement committed a round")
	}
}

// An expired measurement withholds the Feed context before any round starts.
// The response body stays the committed chronological feed.
func TestRecommendationCapacityExpiryWithholdsContextPostgres(t *testing.T) {
	s := newRecoHTTPS(t, 3)
	s.lab.SetCapacityWindow(t, time.Minute, time.Minute)
	intent := s.bootstrap()
	s.lab.Advance(t, 2*time.Minute)

	assertCapacityExpiryWithholdsContext(t, s, jsonBytes(intent))
}

// The prepared-feed plan checks the same final authorization transaction, so
// an expired measurement withholds its context as well.
func TestRecommendationCapacityExpiryPreparedFeedPostgres(t *testing.T) {
	s := newRecoHTTPS(t, 3)
	s.lab.UsePreparedFeed()
	s.lab.SetCapacityWindow(t, time.Minute, time.Minute)
	intent := s.bootstrap()
	s.lab.Advance(t, 2*time.Minute)

	assertCapacityExpiryWithholdsContext(t, s, jsonBytes(intent))
}

// A round committed while the measurement was valid keeps its intent replay,
// page reads and exposure feedback after the measurement expires. Only a new
// round is refused.
func TestRecommendationCapacityExpiryKeepsCommittedRoundPostgres(t *testing.T) {
	s := newRecoHTTPS(t, 12)
	s.lab.SetCapacityWindow(t, time.Minute, time.Minute)
	intent := s.bootstrap()
	page := s.start(jsonBytes(intent))
	if page.NextCursor == nil || page.FeedbackReceipt == nil {
		t.Fatal("missing committed round references")
	}
	s.lab.Advance(t, 2*time.Minute)

	replay := s.start(jsonBytes(intent))
	if !reflect.DeepEqual(pageIDs(replay), pageIDs(page)) {
		t.Fatalf("committed intent replayed a different round: %v vs %v", pageIDs(replay), pageIDs(page))
	}
	next := s.page(s.check(s.request("POST", "/api/v1/feed/recommendation/page", s.lab.Reader.SessionToken, jsonBytes(map[string]any{"cursor": *page.NextCursor})), 200))
	if len(next.Items) == 0 {
		t.Fatal("existing round lost its next page")
	}

	first := pageIDs(page)[0]
	if s.lab.Exposures(t, first) != 0 {
		t.Fatal("unexpected exposure before feedback")
	}
	fb := s.check(s.request("POST", "/api/v1/feed/recommendation/feedback", s.lab.Reader.SessionToken, jsonBytes(map[string]any{"receipt": *page.FeedbackReceipt, "postIds": []string{first}})), 200)
	if string(fb.body) != "{\"accepted\":true}\n" || s.lab.Exposures(t, first) == 0 {
		t.Fatalf("existing round lost exposure feedback: %s", fb.body)
	}

	fresh := intent
	fresh.Nonce = uuid.NewString()
	refused := s.check(s.request("POST", "/api/v1/feed/recommendation/start", s.lab.Reader.SessionToken, jsonBytes(fresh)), 503)
	if code := recoPublicErrorCode(t, refused); code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("new round after measurement expiry: %s", code)
	}
}
