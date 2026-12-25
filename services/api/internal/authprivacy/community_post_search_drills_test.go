package authprivacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type searchDrillScenario struct {
	Name           string `json:"name"`
	Expected       string `json:"expected"`
	Mode           string `json:"mode"`
	DegradedReason string `json:"degradedReason,omitempty"`
	Passed         bool   `json:"passed"`
	Detail         string `json:"detail,omitempty"`
}

type searchDrillReport struct {
	Environment   string                `json:"environment"`
	ExecutedAt    string                `json:"executedAt"`
	Scenarios     []searchDrillScenario `json:"scenarios"`
	RealProvider  string                `json:"realProvider"`
	RollbackNotes string                `json:"rollbackNotes,omitempty"`
}

type failingVectorCache struct {
	gets atomic.Int64
	sets atomic.Int64
}

func (f *failingVectorCache) Get(context.Context, string) ([]float32, bool, error) {
	f.gets.Add(1)
	return nil, false, errors.New("redis unavailable")
}

func (f *failingVectorCache) Set(context.Context, string, []float32, time.Duration) error {
	f.sets.Add(1)
	return errors.New("redis unavailable")
}

func enableDrillSearchLab(t *testing.T, l *lab, cfg searchrelevance.Config, cache searchrelevance.VectorCache) {
	t.Helper()
	config := PostConfig{Environment: "text-post-lab", SearchEnvironment: "test", Search: &cfg, SearchCache: cache}
	for _, key := range []*[32]byte{&config.KeyKey, &config.FingerprintKey, &config.CursorKey} {
		value, err := random32()
		if err != nil {
			t.Fatal(err)
		}
		*key = value
	}
	var err error
	l.c, err = l.c.WithPosts(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
}

func seedDrillPosts(t *testing.T, l *lab, name string, terms ...string) SignupResult {
	t.Helper()
	owner := sessionTestAccount(t, l, name+"_owner")
	reader := sessionTestAccount(t, l, name+"_reader")
	channels := feedTestChannels(t, l)
	nickRunes := []rune(name)
	if len(nickRunes) > 6 {
		nickRunes = nickRunes[len(nickRunes)-6:]
	}
	identityResult, identityErr := l.c.ChangeOwnIdentity(context.Background(), IdentityChangeRequest{Bearer: owner.SessionToken, ChangeID: identityRequestKey(t), Operation: "CREATE", IdentityID: uuid.Nil, Nickname: "作者" + string(nickRunes)})
	if identityErr != nil || identityResult.State != "COMMITTED" || identityResult.IdentityID == uuid.Nil {
		t.Fatalf("identity create: state=%q code=%q err=%v", identityResult.State, identityResult.ErrorCode, identityErr)
	}
	identity := identityResult.IdentityID
	intent := postTestIntent(t, l, identity)
	for i, term := range terms {
		intent.ChannelID = channels[i%len(channels)]
		intent.Title = term + "演练"
		intent.Body = fmt.Sprintf("%s 演练正文 内容 %d", term, i)
		intent.Tags = []string{"演练"}
		created := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
		if created.State != "ACCEPTED" {
			t.Fatalf("seed command rejected: state=%s code=%s reason=%s", created.State, created.ErrorCode, created.Reason)
		}
	}
	postTestPublish(t, l)
	return reader
}

func runDrillSearch(t *testing.T, l *lab, token [32]byte, keyword, mode string, limit int, cursor string) (posts.FeedPage, string, error) {
	t.Helper()
	response, err := l.c.SearchPosts(context.Background(), token, posts.SearchQuery{Keyword: keyword, Mode: mode, Limit: limit, Cursor: cursor})
	if err != nil {
		return posts.FeedPage{}, response.SearchMode, err
	}
	page, ok := response.Value.(posts.FeedPage)
	if !ok {
		t.Fatal("missing search page")
	}
	return page, response.SearchMode, nil
}

func drillDegradedReason(l *lab, expected string) (string, bool) {
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.DegradedReason[expected] > 0 {
		return expected, true
	}
	reasons := make([]string, 0, len(snap.DegradedReason))
	for reason, n := range snap.DegradedReason {
		if n > 0 {
			reasons = append(reasons, reason)
		}
	}
	return fmt.Sprintf("%v", reasons), false
}

func TestHybridFaultInjectionAndRollbackDrillsPostgres(t *testing.T) {
	report := searchDrillReport{
		Environment:  "disposable PostgreSQL 16 + local httptest stub + local mock embeddings; no external provider",
		ExecutedAt:   time.Now().UTC().Format(time.RFC3339),
		RealProvider: "BLOCKED (no real external provider configured or contacted)",
	}
	record := func(t *testing.T, s searchDrillScenario) {
		t.Helper()
		report.Scenarios = append(report.Scenarios, s)
		t.Logf("drill %s: mode=%s reason=%s passed=%v detail=%s", s.Name, s.Mode, s.DegradedReason, s.Passed, s.Detail)
		if !s.Passed {
			t.Errorf("drill %s failed: expected=%s mode=%s reason=%s detail=%s", s.Name, s.Expected, s.Mode, s.DegradedReason, s.Detail)
		}
	}
	defer func() {
		if path := os.Getenv("SEARCH_DRILL_OUTPUT"); path != "" {
			raw, err := json.MarshalIndent(report, "", "  ")
			if err == nil {
				if writeErr := os.WriteFile(path, raw, 0600); writeErr != nil {
					t.Errorf("write drill report: %v", writeErr)
				}
			}
		}
	}()

	baseConfig := func() searchrelevance.Config {
		return searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "drill-model", EmbeddingDimension: 16}
	}

	t.Run("embedding_timeout", func(t *testing.T) {
		l := newLab(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(400 * time.Millisecond):
			}
		}))
		defer server.Close()
		cfg := baseConfig()
		cfg.EmbeddingClient, cfg.EmbeddingEndpoint, cfg.EmbeddingTimeoutMS = "http", server.URL, 50
		enableDrillSearchLab(t, l, cfg, nil)
		reader := seedDrillPosts(t, l, "drill_timeout", "drillterm")
		_, mode, err := runDrillSearch(t, l, reader.SessionToken, "drillterm", "", 20, "")
		reason, reasonOK := drillDegradedReason(l, "embedding_timeout")
		record(t, searchDrillScenario{Name: "embedding_timeout", Expected: "HTTP 200 lexical_fallback with embedding_timeout", Mode: mode, DegradedReason: reason,
			Passed: err == nil && mode == searchrelevance.ModeLexicalFallback && reasonOK, Detail: fmt.Sprintf("err=%v", err)})
	})

	t.Run("embedding_500", func(t *testing.T) {
		l := newLab(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream unavailable", http.StatusInternalServerError)
		}))
		defer server.Close()
		cfg := baseConfig()
		cfg.EmbeddingClient, cfg.EmbeddingEndpoint, cfg.EmbeddingTimeoutMS = "http", server.URL, 200
		enableDrillSearchLab(t, l, cfg, nil)
		reader := seedDrillPosts(t, l, "drill_500", "drillterm")
		_, mode, err := runDrillSearch(t, l, reader.SessionToken, "drillterm", "", 20, "")
		reason, reasonOK := drillDegradedReason(l, "embedding_error")
		record(t, searchDrillScenario{Name: "embedding_500", Expected: "HTTP 200 lexical_fallback with embedding_error", Mode: mode, DegradedReason: reason,
			Passed: err == nil && mode == searchrelevance.ModeLexicalFallback && reasonOK, Detail: fmt.Sprintf("err=%v", err)})
	})

	t.Run("embedding_network_failure", func(t *testing.T) {
		l := newLab(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "closed", http.StatusServiceUnavailable)
		}))
		endpoint := server.URL
		server.Close()
		cfg := baseConfig()
		cfg.EmbeddingClient, cfg.EmbeddingEndpoint, cfg.EmbeddingTimeoutMS = "http", endpoint, 200
		enableDrillSearchLab(t, l, cfg, nil)
		reader := seedDrillPosts(t, l, "drill_net", "drillterm")
		_, mode, err := runDrillSearch(t, l, reader.SessionToken, "drillterm", "", 20, "")
		reason, reasonOK := drillDegradedReason(l, "embedding_error")
		record(t, searchDrillScenario{Name: "embedding_network_failure", Expected: "HTTP 200 lexical_fallback with embedding_error", Mode: mode, DegradedReason: reason,
			Passed: err == nil && mode == searchrelevance.ModeLexicalFallback && reasonOK, Detail: fmt.Sprintf("endpoint=%s err=%v", endpoint, err)})
	})

	t.Run("redis_failure", func(t *testing.T) {
		l := newLab(t)
		cache := &failingVectorCache{}
		wrapped := searchrelevance.NewCachedVectorCache(cache, searchrelevance.NewLRUVectorCache(64))
		enableDrillSearchLab(t, l, baseConfig(), wrapped)
		reader := seedDrillPosts(t, l, "drill_redis", "drillterm")
		_, mode1, err1 := runDrillSearch(t, l, reader.SessionToken, "drillterm", "", 20, "")
		_, mode2, err2 := runDrillSearch(t, l, reader.SessionToken, "drillterm", "", 20, "")
		record(t, searchDrillScenario{Name: "redis_failure", Expected: "cache errors swallowed; search remains hybrid and LRU fallback works",
			Mode: mode2, Passed: err1 == nil && err2 == nil && mode1 == searchrelevance.ModeHybrid && mode2 == searchrelevance.ModeHybrid && cache.gets.Load() >= 2,
			Detail: fmt.Sprintf("get_calls=%d set_calls=%d", cache.gets.Load(), cache.sets.Load())})
	})

	t.Run("budget_exhausted", func(t *testing.T) {
		l := newLab(t)
		cfg := baseConfig()
		cfg.EmbeddingGlobalQPS, cfg.EmbeddingAccountQPS = 1, 1
		enableDrillSearchLab(t, l, cfg, nil)
		reader := seedDrillPosts(t, l, "drill_budget", "budgetterm")
		_, mode1, err1 := runDrillSearch(t, l, reader.SessionToken, "budgetterm", "", 20, "")
		_, mode2, err2 := runDrillSearch(t, l, reader.SessionToken, "budgetterm2", "", 20, "")
		reason, reasonOK := drillDegradedReason(l, "budget_exhausted")
		record(t, searchDrillScenario{Name: "budget_exhausted", Expected: "first hybrid; second lexical_fallback with budget_exhausted",
			Mode: mode2, DegradedReason: reason, Passed: err1 == nil && err2 == nil && mode1 == searchrelevance.ModeHybrid && mode2 == searchrelevance.ModeLexicalFallback && reasonOK,
			Detail: fmt.Sprintf("first_mode=%s err1=%v err2=%v", mode1, err1, err2)})
	})

	t.Run("global_rollback", func(t *testing.T) {
		l := newLab(t)
		ctx := context.Background()
		enableDrillSearchLab(t, l, baseConfig(), nil)
		var err error
		l.c, err = l.c.WithModeration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		admin := moderationActor(t, l, "drill_admin", "ADMIN")
		reader := seedDrillPosts(t, l, "drill_global", "rollbackterm", "rollbackterm")
		page, modeBefore, err := runDrillSearch(t, l, reader.SessionToken, "rollbackterm", "", 1, "")
		if err != nil || modeBefore != searchrelevance.ModeHybrid || page.NextCursor == nil {
			t.Fatalf("pre-rollback hybrid cursor: mode=%s err=%v cursor=%v", modeBefore, err, page.NextCursor)
		}
		cursor := *page.NextCursor
		if _, err := l.c.SetSearchRuntimeAudited(ctx, admin.SessionToken, false, 0, nil); err != nil {
			t.Fatalf("global rollback failed: %v", err)
		}
		_, modeAfter, errAfter := runDrillSearch(t, l, reader.SessionToken, "rollbackterm", "", 1, "")
		_, _, cursorErr := runDrillSearch(t, l, reader.SessionToken, "rollbackterm", "", 1, cursor)
		if _, err := l.c.SetSearchRuntimeAudited(ctx, admin.SessionToken, true, 100, nil); err != nil {
			t.Fatalf("rollback re-enable failed: %v", err)
		}
		_, modeRestored, errRestored := runDrillSearch(t, l, reader.SessionToken, "rollbackterm", "", 1, "")
		record(t, searchDrillScenario{Name: "global_rollback", Expected: "disable -> lexical_only; old hybrid cursor CURSOR_INVALID; re-enable -> hybrid",
			Mode: modeAfter, Passed: errAfter == nil && modeAfter == searchrelevance.ModeLexicalOnly && errors.Is(cursorErr, posts.ErrCursorInvalid) &&
				errRestored == nil && modeRestored == searchrelevance.ModeHybrid,
			Detail: fmt.Sprintf("before=%s after=%s cursorErr=%v restored=%s", modeBefore, modeAfter, cursorErr, modeRestored)})
		report.RollbackNotes = "global disable returned lexical_only, rejected the prior hybrid cursor with CURSOR_INVALID, and re-enable restored hybrid"
	})

	t.Run("request_rollback", func(t *testing.T) {
		l := newLab(t)
		enableDrillSearchLab(t, l, baseConfig(), nil)
		reader := seedDrillPosts(t, l, "drill_request", "rollbackterm")
		_, mode, err := runDrillSearch(t, l, reader.SessionToken, "rollbackterm", searchrelevance.RequestModeLexical, 20, "")
		record(t, searchDrillScenario{Name: "request_rollback", Expected: "mode=lexical returns lexical_only while global hybrid stays enabled",
			Mode: mode, Passed: err == nil && mode == searchrelevance.ModeLexicalOnly, Detail: fmt.Sprintf("err=%v", err)})
	})
}
