package searchrelevance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhase2RerankMaxInFlightAndAccountQPS(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	block := atomic.Bool{}
	block.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if block.Load() {
			close(started)
			<-release
		}
		var req struct {
			Documents []struct {
				ID string `json:"id"`
			} `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		results := make([]map[string]any, 0, len(req.Documents))
		for i, d := range req.Documents {
			results = append(results, map[string]any{"id": d.ID, "index": i, "relevance_score": float64(i + 1)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()
	cfg := Config{
		Enabled: true, RerankEnabled: true, RerankClient: "http", RerankEndpoint: server.URL,
		RerankTimeoutMS: 300, RerankMaxInFlight: 1, RerankGlobalQPS: 10, RerankAccountQPS: 1,
	}.Effective()
	metrics := NewMetrics()
	svc, err := NewRerankerService(cfg, nil, metrics)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	svc.budget.SetClock(func() time.Time { return clock })
	svc.breaker.SetClock(func() time.Time { return clock })
	makeReq := func(query, account string) RerankRequest {
		return RerankRequest{
			Query:      AnalyzeQuery(query, DefaultDictionary(), cfg, clock),
			Candidates: []RerankCandidate{{PostID: "a", Title: "a"}, {PostID: "b", Title: "b"}},
			AccountID:  account,
		}
	}
	firstDone := make(chan RerankOutput, 1)
	go func() { firstDone <- svc.Rerank(context.Background(), makeReq("台灯", "acct-a")) }()
	<-started
	// MaxInFlight=1: a second distinct call immediately degrades without contacting upstream.
	second := svc.Rerank(context.Background(), makeReq("自行车", "acct-b"))
	if second.Status != RerankStatusBudget || second.Reason != "rerank_budget" || calls.Load() != 1 {
		t.Fatalf("max-in-flight not enforced: %+v calls=%d", second, calls.Load())
	}
	close(release)
	if first := <-firstDone; first.Status != RerankStatusOK {
		t.Fatalf("first concurrent call failed: %+v", first)
	}
	// Per-account QPS: same account second miss in the same second is rejected;
	// a different account with global budget available succeeds.
	block.Store(false)
	clock = clock.Add(1100 * time.Millisecond)
	if got := svc.Rerank(context.Background(), makeReq("台灯一", "acct-a")); got.Status != RerankStatusOK {
		t.Fatalf("first account qps call: %+v", got)
	}
	if got := svc.Rerank(context.Background(), makeReq("台灯二", "acct-a")); got.Status != RerankStatusBudget {
		t.Fatalf("per-account qps not enforced: %+v", got)
	}
	if got := svc.Rerank(context.Background(), makeReq("台灯三", "acct-b")); got.Status != RerankStatusOK {
		t.Fatalf("different account blocked by account budget: %+v", got)
	}
	snap := metrics.Snapshot()
	if snap.RerankByStatus[RerankStatusBudget] < 2 || snap.RerankByStatus[RerankStatusOK] < 3 {
		t.Fatalf("budget metrics missing: %+v", snap.RerankByStatus)
	}
}
