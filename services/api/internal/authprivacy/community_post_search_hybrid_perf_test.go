package authprivacy

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type hybridPerfCase struct {
	Category  string                      `json:"category"`
	Keyword   string                      `json:"keyword"`
	Literal   searchrelevance.PerfLatency `json:"literal"`
	CacheHit  searchrelevance.PerfLatency `json:"hybridCacheHit"`
	CacheMiss searchrelevance.PerfLatency `json:"hybridCacheMiss"`
}

type hybridPerfRawSample struct {
	Phase    string  `json:"phase"`
	Category string  `json:"category"`
	Mode     string  `json:"mode"`
	Round    int     `json:"round"`
	Index    int     `json:"index"`
	Ms       float64 `json:"ms"`
}

type hybridPerfReport struct {
	Rows            int                         `json:"rows"`
	Rounds          int                         `json:"rounds"`
	Samples         int                         `json:"samplesPerRound"`
	Postgres        string                      `json:"postgres"`
	Environment     string                      `json:"environment"`
	CacheMissMethod string                      `json:"cacheMissMethod"`
	Completed       bool                        `json:"completed"`
	Accepted        bool                        `json:"accepted"`
	TotalLiteral    searchrelevance.PerfLatency `json:"totalLiteral"`
	TotalCacheHit   searchrelevance.PerfLatency `json:"totalCacheHit"`
	TotalCacheMiss  searchrelevance.PerfLatency `json:"totalCacheMiss"`
	Cases           []hybridPerfCase            `json:"cases"`
	Notes           []string                    `json:"notes"`
	Phase2          bool                        `json:"phase2,omitempty"`
	Phase2Accepted  bool                        `json:"phase2Accepted,omitempty"`
	Phase2Cases     []hybridPerfCase            `json:"phase2Cases,omitempty"`
	Phase2TotalHit  searchrelevance.PerfLatency `json:"phase2TotalHit,omitempty"`
	Phase2TotalMiss searchrelevance.PerfLatency `json:"phase2TotalMiss,omitempty"`
	LatestLexical   searchrelevance.PerfLatency `json:"latestLexical,omitempty"`
	LatestPhase2    searchrelevance.PerfLatency `json:"latestPhase2,omitempty"`
	LatestAccepted  bool                        `json:"latestAccepted,omitempty"`
	Phase2Notes     []string                    `json:"phase2Notes,omitempty"`
	RawSamples      []hybridPerfRawSample       `json:"rawSamples,omitempty"`
}

func hybridPerfP95(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	x := append([]float64(nil), values...)
	sort.Float64s(x)
	idx := int(math.Ceil(float64(len(x))*0.95)) - 1
	if idx < 0 {
		idx = 0
	}
	return x[idx]
}

func hybridPerfQuantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	x := append([]float64(nil), values...)
	sort.Float64s(x)
	idx := int(math.Ceil(float64(len(x))*q)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(x) {
		idx = len(x) - 1
	}
	return x[idx]
}

func hybridPerfLatency(values []float64) searchrelevance.PerfLatency {
	return searchrelevance.PerfLatency{Count: len(values), P50: hybridPerfQuantile(values, 0.50), P95: hybridPerfQuantile(values, 0.95), P99: hybridPerfQuantile(values, 0.99)}
}

func deterministicPerfVector(seed uint64, dim int) []float32 {
	v := make([]float32, dim)
	x := seed
	var norm float64
	for i := range v {
		x += 0x9e3779b97f4a7c15
		x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 27)) * 0x94d049bb133111eb
		x ^= x >> 31
		u := float64(x>>11) / float64(uint64(1)<<53)
		v[i] = float32(2*u - 1)
		norm += float64(v[i]) * float64(v[i])
	}
	inv := float32(1 / math.Sqrt(norm))
	for i := range v {
		v[i] *= inv
	}
	return v
}

func hybridPerfAcceptance(cases []hybridPerfCase) (selectiveOK, broadOK bool) {
	selectiveOK, broadOK = true, true
	for _, c := range cases {
		switch c.Category {
		case "selective_rare", "selective_ascii", "semantic_space":
			if c.CacheHit.P95 > c.Literal.P95+30 || c.CacheHit.P95 > 100 || c.CacheMiss.P95 > c.Literal.P95+250 {
				selectiveOK = false
			}
		case "high_hit", "short":
			if c.CacheHit.P95 > c.Literal.P95*1.10 {
				broadOK = false
			}
		}
	}
	return selectiveOK, broadOK
}

func TestHybridPerfAcceptanceGate(t *testing.T) {
	// A selective query above baseline+30ms or 100ms must fail acceptance.
	selective, broad := hybridPerfAcceptance([]hybridPerfCase{
		{Category: "selective_rare", Literal: searchrelevance.PerfLatency{P95: 10}, CacheHit: searchrelevance.PerfLatency{P95: 45}, CacheMiss: searchrelevance.PerfLatency{P95: 100}},
	})
	if selective || !broad {
		t.Fatalf("selective threshold gate: selective=%v broad=%v", selective, broad)
	}
	selective, broad = hybridPerfAcceptance([]hybridPerfCase{
		{Category: "semantic_space", Literal: searchrelevance.PerfLatency{P95: 10}, CacheHit: searchrelevance.PerfLatency{P95: 101}, CacheMiss: searchrelevance.PerfLatency{P95: 100}},
	})
	if selective || !broad {
		t.Fatalf("absolute threshold gate: selective=%v broad=%v", selective, broad)
	}
	// Broad/short queries above baseline*1.10 must fail acceptance.
	selective, broad = hybridPerfAcceptance([]hybridPerfCase{
		{Category: "short", Literal: searchrelevance.PerfLatency{P95: 100}, CacheHit: searchrelevance.PerfLatency{P95: 111}},
	})
	if !selective || broad {
		t.Fatalf("broad threshold gate: selective=%v broad=%v", selective, broad)
	}
	selective, broad = hybridPerfAcceptance([]hybridPerfCase{
		{Category: "selective_ascii", Literal: searchrelevance.PerfLatency{P95: 10}, CacheHit: searchrelevance.PerfLatency{P95: 40}, CacheMiss: searchrelevance.PerfLatency{P95: 259}},
		{Category: "high_hit", Literal: searchrelevance.PerfLatency{P95: 100}, CacheHit: searchrelevance.PerfLatency{P95: 110}},
	})
	if !selective || !broad {
		t.Fatalf("passing cases rejected: selective=%v broad=%v", selective, broad)
	}
}

// TestHybridSearchPerformancePostgres is the opt-in real PostgreSQL 100k
// three-round performance measurement. It seeds the fixed synthetic corpus,
// persisted vectors/sign codes and runs real SearchPosts through the C Gate.
func TestHybridSearchPerformancePostgres(t *testing.T) {
	if os.Getenv("SEARCH_HYBRID_PERF") != "1" {
		t.Skip("opt-in real PostgreSQL 100k hybrid performance acceptance")
	}
	rows := 100000
	if raw := os.Getenv("SEARCH_HYBRID_PERF_ROWS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 100 {
			t.Fatal("invalid SEARCH_HYBRID_PERF_ROWS")
		}
		rows = n
	}
	rounds, samples := 3, 20
	if os.Getenv("SEARCH_HYBRID_PERF_QUICK") == "1" {
		rounds, samples = 1, 2
	}
	control := newGateControl(t)
	l, ctx := control.lab, context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 1024, WorkerMaxAttempts: 3, EmbeddingGlobalQPS: 100000, EmbeddingAccountQPS: 100000}
	// Use the established literal document index (0049) so the baseline
	// reflects the production selective-query path rather than a full scan.
	config := enableSearchLab(t, l, cfg, nil)
	l.c.posts.searchDocuments = true
	if err := l.c.checkPostSearchDocumentSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "hybrid_perf_owner")
	reader := sessionTestAccount(t, l, "hybrid_perf_reader")
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "混合性能作者").IdentityID
	channels := feedTestChannels(t, l)
	// Bind the permanent post protocol keys through one real command before
	// direct synthetic seeding (the finalizer rejects historical posts without
	// bound protocol keys).
	intent := postTestIntent(t, l, identity)
	intent.Title = "性能基线"
	intent.Body = "学校校园生活"
	if accepted := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent); accepted.State != "ACCEPTED" {
		t.Fatal("performance fixture command rejected")
	}
	postTestPublish(t, l)
	report := hybridPerfReport{Rows: rows, Rounds: rounds, Samples: samples, Environment: "wsl2-postgres-16-disposable; real SearchPosts+Gate; mock dense embeddings", CacheMissMethod: "same keyword query with in-process query-vector cache cleared before each cold sample"}
	defer func() {
		selectiveOK, broadOK := hybridPerfAcceptance(report.Cases)
		report.Accepted = report.Completed && !t.Failed() && selectiveOK && broadOK
		if path := os.Getenv("SEARCH_HYBRID_PERF_OUTPUT"); path != "" {
			raw, err := json.MarshalIndent(report, "", "  ")
			if err == nil {
				_ = os.WriteFile(path, raw, 0600)
			}
		}
		t.Logf("hybrid perf: literal p95=%.2fms hit p95=%.2fms miss p95=%.2fms accepted=%v", report.TotalLiteral.P95, report.TotalCacheHit.P95, report.TotalCacheMiss.P95, report.Accepted)
		if !report.Accepted && os.Getenv("SEARCH_HYBRID_PERF_DIAGNOSTIC") != "1" {
			t.Errorf("hybrid performance acceptance failed (see report): selectiveOK=%v broadOK=%v completed=%v", selectiveOK, broadOK, report.Completed)
		}
	}()
	if err := l.cp.QueryRow(ctx, `SELECT version()`).Scan(&report.Postgres); err != nil {
		t.Fatal(err)
	}
	// Seed the fixed synthetic post corpus with source triggers disabled only
	// inside this private fixture; all source constraints still commit.
	tx, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, sql := range []string{
		`UPDATE c_posts.post_search_document_state SET ready=false,last_post_id='00000000-0000-0000-0000-000000000000'`,
		`ALTER TABLE c_posts.posts DISABLE TRIGGER post_search_document_post`,
		`ALTER TABLE c_posts.posts DISABLE TRIGGER post_search_embedding_state_post`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE hybrid_perf_seed ON COMMIT DROP AS
 SELECT n,md5('req005.post.'||n)::uuid AS post_id,md5('req005.task.'||n)::uuid AS task_id,
 ($1::uuid[])[1+n%cardinality($1::uuid[])] AS channel_id,$2::timestamptz-n*interval '1 millisecond' AS at,
 CASE WHEN n%997=0 THEN '稀有词' ELSE '校园生活'||(n%97) END AS title,
 repeat('学校校园生活学习交流，固定种子里的普通讨论。',8)||md5(n::text)||
 CASE WHEN n%701=0 THEN ' needle' ELSE '' END AS body,
 ARRAY['校园',CASE WHEN n%571=0 THEN 'Lab研究' ELSE '日常' END]::text[] AS tags
 FROM generate_series(1,$3) n`, channels, control.clock.now(), rows-1); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO c_posts.posts(post_id,owner_account_id,channel_id) SELECT post_id,$1,channel_id FROM hybrid_perf_seed`, []any{owner.AccountID}},
		{`INSERT INTO c_posts.post_identity_bindings(account_id,post_id,identity_id,bound_at) SELECT $1,post_id,$2,at FROM hybrid_perf_seed`, []any{owner.AccountID, identity}},
		{`INSERT INTO c_posts.publication_tasks(task_id,post_id,owner_account_id,identity_id,channel_id,latest_attempt_version) SELECT task_id,post_id,$1,$2,channel_id,1 FROM hybrid_perf_seed`, []any{owner.AccountID, identity}},
		{`INSERT INTO c_posts.publication_attempts(task_id,version,accepted_stop_generation,state,accepted_at,acceptance_ordinal,terminal_at) SELECT task_id,1,0,'PUBLISHED',at,nextval('c_posts.acceptance_ordinal_seq'),at FROM hybrid_perf_seed`, nil},
		{`INSERT INTO c_posts.attempt_contents(task_id,version,title,body,request_digest,tags) SELECT task_id,1,title,body,decode(repeat('11',32),'hex'),tags FROM hybrid_perf_seed`, nil},
		{`UPDATE c_posts.posts p SET visibility='PUBLISHED',published_attempt_version=1,published_at=s.at,publication_ordinal=nextval('c_posts.publication_ordinal_seq') FROM hybrid_perf_seed s WHERE s.post_id=p.post_id`, nil},
		{`SET CONSTRAINTS ALL IMMEDIATE`, nil},
		{`ALTER TABLE c_posts.posts ENABLE TRIGGER post_search_embedding_state_post`, nil},
		{`ALTER TABLE c_posts.posts ENABLE TRIGGER post_search_document_post`, nil},
	} {
		if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// Persist valid state rows and dense vectors/sign codes for every seeded
	// post. This is fixture data; runtime writes only through the conditional RPC.
	if _, err := l.cp.Exec(ctx, `INSERT INTO c_posts.post_search_embedding_state(post_id,content_hash,format_version,updated_at)
 SELECT post_id, repeat(md5(post_id::text),2), 'v1', now() FROM c_posts.posts WHERE visibility='PUBLISHED'
 ON CONFLICT(post_id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	next := 1
	rowSource := pgx.CopyFromFunc(func() ([]any, error) {
		if next > rows-1 {
			return nil, nil
		}
		n := next
		next++
		sum := md5.Sum([]byte(fmt.Sprintf("req005.post.%d", n)))
		postID, err := uuid.FromBytes(sum[:])
		if err != nil {
			return nil, err
		}
		hashSum := md5.Sum([]byte(postID.String()))
		hashHex := hex.EncodeToString(hashSum[:])
		vec := deterministicPerfVector(uint64(n)*2654435761+17, 1024)
		raw, err := searchrelevance.EncodeVector(vec, 1024)
		if err != nil {
			return nil, err
		}
		return []any{postID, hashHex + hashHex, "mock-model", 1024, raw, searchrelevance.QuantizeInt8(vec), searchrelevance.QuantizeInt16(vec), searchrelevance.SignBitsBytes(vec), time.Now().UTC()}, nil
	})
	if _, err := l.cp.CopyFrom(ctx, pgx.Identifier{"c_posts", "post_search_embeddings"},
		[]string{"post_id", "content_hash", "embedding_model", "dimension", "embedding", "embedding_i8", "embedding_i16", "sign_bits", "updated_at"}, rowSource); err != nil {
		t.Fatal(err)
	}
	if count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings`) != rows-1 {
		t.Fatal("wrong embedding population")
	}
	for {
		var n int
		if err := l.cp.QueryRow(ctx, `SELECT c_posts.backfill_post_search_documents(1000)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n < 0 {
			t.Fatal("unexpected busy post during perf fixture backfill")
		}
		if n == 0 {
			break
		}
	}
	mustExec(t, l.cp, `SELECT c_posts.validate_post_search_documents()`)
	for _, rel := range []string{"c_posts.posts", "c_posts.post_search_documents", "c_posts.post_search_embeddings", "c_posts.post_search_embedding_state"} {
		mustExec(t, l.cp, `ANALYZE `+rel)
	}
	if err := l.c.RefreshSignIndex(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d posts/embeddings in real PostgreSQL", rows-1)

	// Fixed query cases: exact/short/high-hit/identifier/paraphrase.
	cases := []struct {
		category, keyword string
	}{
		{"selective_rare", "稀有词"},
		{"selective_ascii", "needle"},
		{"high_hit", "校园生活"},
		{"short", "学"},
		{"semantic_space", "图书馆 自习 复习"},
	}
	var allLiteral, allHit, allMiss []float64
	for _, tc := range cases {
		result := hybridPerfCase{Category: tc.category, Keyword: tc.keyword}
		var literalSamples, hitSamples, missSamples []float64
		runtime.GC()
		for round := 0; round < rounds; round++ {
			// Literal baseline via real SearchPosts mode=lexical.
			for i := 0; i < samples; i++ {
				start := time.Now()
				if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20, Mode: searchrelevance.RequestModeLexical}); err != nil {
					t.Fatal(err)
				}
				ms := float64(time.Since(start).Microseconds()) / 1000
				literalSamples = append(literalSamples, ms)
				report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "phase1", Category: tc.category, Mode: "literal", Round: round, Index: i, Ms: ms})
			}
			// Warm query-vector cache and run hybrid cache-hit samples.
			if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < samples; i++ {
				start := time.Now()
				resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20})
				if err != nil {
					t.Fatal(err)
				}
				if resp.SearchMode != searchrelevance.ModeHybrid {
					t.Fatalf("expected hybrid mode, got %s", resp.SearchMode)
				}
				ms := float64(time.Since(start).Microseconds()) / 1000
				hitSamples = append(hitSamples, ms)
				report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "phase1", Category: tc.category, Mode: "hit", Round: round, Index: i, Ms: ms})
			}
			// Same query as the cache-hit measurement, but clear the in-process
			// query-vector cache before every cold sample so literal/semantic
			// inputs are identical and only the cache state differs.
			for i := 0; i < samples; i++ {
				l.c.ClearSearchQueryCache()
				start := time.Now()
				resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20})
				if err != nil {
					t.Fatal(err)
				}
				if resp.SearchMode != searchrelevance.ModeHybrid {
					t.Fatalf("expected hybrid mode on cold sample, got %s", resp.SearchMode)
				}
				ms := float64(time.Since(start).Microseconds()) / 1000
				missSamples = append(missSamples, ms)
				report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "phase1", Category: tc.category, Mode: "miss", Round: round, Index: i, Ms: ms})
			}
		}
		result.Literal = hybridPerfLatency(literalSamples)
		result.CacheHit = hybridPerfLatency(hitSamples)
		result.CacheMiss = hybridPerfLatency(missSamples)
		report.Cases = append(report.Cases, result)
		allLiteral = append(allLiteral, literalSamples...)
		allHit = append(allHit, hitSamples...)
		allMiss = append(allMiss, missSamples...)
		t.Logf("%s: literal p95=%.2fms hit p95=%.2fms miss p95=%.2fms", tc.category, result.Literal.P95, result.CacheHit.P95, result.CacheMiss.P95)
	}
	report.TotalLiteral = hybridPerfLatency(allLiteral)
	report.TotalCacheHit = hybridPerfLatency(allHit)
	report.TotalCacheMiss = hybridPerfLatency(allMiss)
	report.Notes = append(report.Notes, "Vectors are deterministic dense mock vectors; this measures real PostgreSQL/Gate/index path latency, not real-model relevance.")
	report.Completed = true

	if os.Getenv("SEARCH_PHASE2_PERF") == "1" {
		report.Phase2 = true
		phase2Cfg := cfg
		phase2Cfg.UnderstandingEnabled = true
		phase2Cfg.DictionaryEnabled = true
		phase2Cfg.RerankEnabled = true
		phase2Cfg.RerankClient = "local"
		phase2Cfg.RerankModel = "local-cross-encoder-stub-v1"
		phase2Cfg.RerankTimeoutMS = 120
		phase2Cfg.RerankTopN = 80
		phase2Cfg.RerankScoreScale = 0.05
		phase2Cfg.DiversityEnabled = true
		phase2Cfg.DiversityTemplateCap = 2
		phase2Cfg.DiversityAuthorCap = 3
		phase2Cfg.FeedbackEnabled = true
		config.Search = &phase2Cfg
		var err error
		l.c, err = l.c.WithPosts(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		l.c.posts.searchDocuments = true
		if err := l.c.RefreshSignIndex(ctx); err != nil {
			t.Fatal(err)
		}
		var p2Hit, p2Miss []float64
		for _, tc := range cases {
			result := hybridPerfCase{Category: "phase2_" + tc.category, Keyword: tc.keyword}
			var hitSamples, missSamples []float64
			runtime.GC()
			if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20}); err != nil {
				t.Fatal(err)
			}
			for round := 0; round < rounds; round++ {
				for i := 0; i < samples; i++ {
					start := time.Now()
					resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20})
					if err != nil {
						t.Fatal(err)
					}
					if resp.SearchMode != searchrelevance.ModeHybrid {
						t.Fatalf("phase2 expected hybrid mode, got %s", resp.SearchMode)
					}
					ms := float64(time.Since(start).Microseconds()) / 1000
					hitSamples = append(hitSamples, ms)
					report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "phase2", Category: tc.category, Mode: "hit", Round: round, Index: i, Ms: ms})
				}
				for i := 0; i < samples; i++ {
					l.c.ClearSearchQueryCache()
					start := time.Now()
					resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: tc.keyword, Limit: 20})
					if err != nil {
						t.Fatal(err)
					}
					if resp.SearchMode != searchrelevance.ModeHybrid {
						t.Fatalf("phase2 expected hybrid mode on cold sample, got %s", resp.SearchMode)
					}
					ms := float64(time.Since(start).Microseconds()) / 1000
					missSamples = append(missSamples, ms)
					report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "phase2", Category: tc.category, Mode: "miss", Round: round, Index: i, Ms: ms})
				}
			}
			result.CacheHit = hybridPerfLatency(hitSamples)
			result.CacheMiss = hybridPerfLatency(missSamples)
			report.Phase2Cases = append(report.Phase2Cases, result)
			p2Hit = append(p2Hit, hitSamples...)
			p2Miss = append(p2Miss, missSamples...)
			t.Logf("phase2 %s: hit p95=%.2fms miss p95=%.2fms", tc.category, result.CacheHit.P95, result.CacheMiss.P95)
		}
		report.Phase2TotalHit = hybridPerfLatency(p2Hit)
		report.Phase2TotalMiss = hybridPerfLatency(p2Miss)
		// Budget: overall phase2 p95 must be within phase-one overall p95 + 150ms.
		phase1P95 := report.TotalCacheHit.P95
		if report.TotalLiteral.P95 > phase1P95 {
			phase1P95 = report.TotalLiteral.P95
		}
		report.Phase2Accepted = report.Phase2TotalHit.P95 <= phase1P95+150
		// sort=latest must remain phase-one lexical and add no regression.
		var latestLex, latestP2 []float64
		var refIDs []string
		runtime.GC()
		for round := 0; round < rounds; round++ {
			for i := 0; i < samples; i++ {
				start := time.Now()
				resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "校园生活", Sort: posts.SearchLatest, Limit: 20, Mode: searchrelevance.RequestModeLexical})
				if err != nil {
					t.Fatal(err)
				}
				ms := float64(time.Since(start).Microseconds()) / 1000
				latestLex = append(latestLex, ms)
				report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "latest", Category: "latest", Mode: "lexical", Round: round, Index: i, Ms: ms})
				page := resp.Value.(posts.FeedPage)
				if refIDs == nil {
					for _, item := range page.Items {
						refIDs = append(refIDs, item.PostID)
					}
				} else if len(refIDs) != len(page.Items) {
					t.Fatal("sort=latest phase2 result count changed")
				}
			}
			for i := 0; i < samples; i++ {
				start := time.Now()
				resp, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "校园生活", Sort: posts.SearchLatest, Limit: 20})
				if err != nil {
					t.Fatal(err)
				}
				if resp.SearchMode != searchrelevance.ModeLexicalOnly {
					t.Fatalf("sort=latest must remain lexical_only, got %s", resp.SearchMode)
				}
				ms := float64(time.Since(start).Microseconds()) / 1000
				latestP2 = append(latestP2, ms)
				report.RawSamples = append(report.RawSamples, hybridPerfRawSample{Phase: "latest", Category: "latest", Mode: "phase2", Round: round, Index: i, Ms: ms})
				page := resp.Value.(posts.FeedPage)
				if len(page.Items) != len(refIDs) {
					t.Fatal("sort=latest phase2 result changed")
				}
				for j, item := range page.Items {
					if item.PostID != refIDs[j] {
						t.Fatal("sort=latest phase2 ordering changed")
					}
				}
			}
		}
		report.LatestLexical = hybridPerfLatency(latestLex)
		report.LatestPhase2 = hybridPerfLatency(latestP2)
		report.LatestAccepted = report.LatestPhase2.P95 <= report.LatestLexical.P95*1.10+2
		report.Phase2Notes = append(report.Phase2Notes, "Phase-two rerank uses the local deterministic cross-encoder stub; feedback writes to anonymized events are enabled; vectors remain mock dense embeddings; per-sample latency values are retained in rawSamples.")
		if (!report.Phase2Accepted || !report.LatestAccepted) && os.Getenv("SEARCH_HYBRID_PERF_DIAGNOSTIC") != "1" {
			t.Errorf("phase2 performance acceptance failed: phase2P95=%.2fms phase1P95=%.2fms latestLex=%.2fms latestP2=%.2fms", report.Phase2TotalHit.P95, phase1P95, report.LatestLexical.P95, report.LatestPhase2.P95)
		}
	}
}
