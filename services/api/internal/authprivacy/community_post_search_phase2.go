package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// checkPostSearchPhase2Schema verifies migration 0061 before any phase-two
// search capability is used. Phase-one behavior never requires these objects.
func (c *Community) checkPostSearchPhase2Schema(ctx context.Context) error {
	if c == nil || c.pool == nil {
		return errPostSchema
	}
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 to_regclass('c_posts.post_search_dictionary_entries') IS NOT NULL
 AND to_regclass('c_posts.post_search_dictionary_versions') IS NOT NULL
 AND to_regclass('c_posts.post_search_alias_documents') IS NOT NULL
 AND to_regclass('c_posts.post_search_alias_document_state') IS NOT NULL
 AND to_regclass('c_posts.post_search_feedback_events') IS NOT NULL
 AND to_regclass('c_posts.post_search_pinyin_chars') IS NOT NULL
 AND to_regprocedure('c_posts.post_search_pinyin(text,boolean)') IS NOT NULL
 AND to_regprocedure('c_posts.refresh_post_search_alias_document(uuid)') IS NOT NULL
 AND to_regprocedure('c_posts.sync_post_search_alias_document()') IS NOT NULL
 AND to_regprocedure('c_posts.backfill_post_search_alias_documents(integer)') IS NOT NULL
 AND to_regprocedure('c_posts.reset_post_search_alias_document_state()') IS NOT NULL`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

func (c *Community) loadSearchDictionary(ctx context.Context) (*searchrelevance.Dictionary, error) {
	var version int64
	if err := c.pool.QueryRow(ctx, `SELECT COALESCE((SELECT max(version) FROM c_posts.post_search_dictionary_versions),0)`).Scan(&version); err != nil {
		return nil, err
	}
	rows, err := c.pool.Query(ctx, `SELECT entry_id,standard,aliases,pinyin,initials,course_code,category,enabled,COALESCE(version,0)
 FROM c_posts.post_search_dictionary_entries ORDER BY entry_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	custom := make([]searchrelevance.DictionaryEntry, 0, 16)
	for rows.Next() {
		var e searchrelevance.DictionaryEntry
		if err := rows.Scan(&e.ID, &e.Standard, &e.Aliases, &e.Pinyin, &e.Initials, &e.CourseCode, &e.Category, &e.Enabled, &e.Version); err != nil {
			return nil, err
		}
		custom = append(custom, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	label := searchrelevance.DefaultDictionaryVersion
	if version > 0 {
		label = fmt.Sprintf("db-%d", version)
	}
	return searchrelevance.BuildDictionary(label, custom), nil
}

func (c *Community) reloadSearchDictionary(ctx context.Context) error {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return ErrAuthorizationUnavailable
	}
	dict, err := c.loadSearchDictionary(ctx)
	if err != nil {
		return err
	}
	c.posts.search.setDictionary(dict)
	return nil
}

func (s *searchServices) setDictionary(dict *searchrelevance.Dictionary) {
	if s == nil || dict == nil {
		return
	}
	s.dictMu.Lock()
	changed := s.dictionary == nil || s.dictionary.Digest != dict.Digest
	s.dictionary = dict
	reranker := s.reranker
	s.dictMu.Unlock()
	if changed && reranker != nil {
		reranker.ClearCache()
	}
}

func (s *searchServices) dictionarySnapshot() *searchrelevance.Dictionary {
	if s == nil {
		return searchrelevance.DefaultDictionary()
	}
	s.dictMu.RLock()
	dict := s.dictionary
	s.dictMu.RUnlock()
	if dict == nil {
		return searchrelevance.DefaultDictionary()
	}
	return dict
}

// configForAccount returns the effective search config for one account,
// applying A/B experiment membership and the per-request freshness bucket.
// Control accounts run the phase-one hybrid configuration unchanged.
func (s *searchServices) configForAccount(accountID string, at time.Time) (searchrelevance.Config, string) {
	cfg := s.effectiveConfig()
	cfg.DictionaryVersion = s.dictionarySnapshot().DictDigestForVersion()
	if cfg.FreshnessEnabled && cfg.FreshnessBucketSecs > 0 {
		cfg.FreshnessBucketKey = at.Unix() / int64(cfg.FreshnessBucketSecs)
	}
	group, treatment := s.experimentAssignment(accountID, cfg)
	if !treatment {
		cfg.UnderstandingEnabled = false
		cfg.DictionaryEnabled = false
		cfg.RerankEnabled = false
		cfg.DiversityEnabled = false
		cfg.FreshnessEnabled = false
		cfg.FreshnessBucketKey = 0
	}
	return cfg, group
}

func (s *searchServices) experimentAssignment(accountID string, cfg searchrelevance.Config) (string, bool) {
	if s == nil {
		return "", true
	}
	s.experimentMu.RLock()
	enabled := s.experimentEnabled
	rollback := s.experimentRollback
	name := s.experimentName
	percent := s.experimentTreatmentPercent
	whitelisted := s.experimentAccounts[accountID]
	s.experimentMu.RUnlock()
	// An explicit ADMIN disable is a one-click rollback to phase-one: every
	// account runs control (phase-one hybrid). Unconfigured startup state keeps
	// the pre-experiment full phase-two path for deployments that never enable
	// an experiment.
	if rollback {
		return "control", false
	}
	if !enabled {
		return "", true
	}
	if name == "" {
		name = "phase2"
	}
	if whitelisted {
		return "treatment", true
	}
	if percent >= 100 {
		return "treatment", true
	}
	if percent <= 0 || accountID == "" {
		return "control", false
	}
	sum := sha256.Sum256([]byte("HNUHOLE/SEARCH-EXPERIMENT/V1\x00" + name + "\x00" + accountID))
	bucket := int(sum[0])<<8 | int(sum[1])
	if bucket%100 < percent {
		return "treatment", true
	}
	return "control", false
}

type lastSearchState struct {
	hash string
	at   time.Time
}

type miningCandidate struct {
	Term     string
	Count    int
	Zero     int
	ReSearch int
}

// noteMiningCandidate keeps a bounded transient in-memory tally of normalized
// zero-result / re-search queries for operator dictionary mining. Nothing is
// persisted or logged; an ADMIN reviews candidates via search-dictionary
// action=candidates and must explicitly upsert/publish confirmed entries.
func (s *searchServices) noteMiningCandidate(keyword string, zero, reSearch bool) {
	if s == nil || (!zero && !reSearch) {
		return
	}
	term := searchrelevance.NormalizeQuery(keyword)
	if term == "" || utf8.RuneCountInString(term) > 24 || strings.ContainsAny(term, "\x00\r\n\t") {
		return
	}
	s.miningMu.Lock()
	defer s.miningMu.Unlock()
	if s.miningTerms == nil {
		s.miningTerms = make(map[string]miningCandidate)
	}
	if _, exists := s.miningTerms[term]; !exists && len(s.miningTerms) >= 256 {
		return
	}
	c := s.miningTerms[term]
	c.Term = term
	c.Count++
	if zero {
		c.Zero++
	}
	if reSearch {
		c.ReSearch++
	}
	s.miningTerms[term] = c
}

func (s *searchServices) miningSnapshot(limit int) []miningCandidate {
	if s == nil {
		return nil
	}
	s.miningMu.Lock()
	out := make([]miningCandidate, 0, len(s.miningTerms))
	for _, c := range s.miningTerms {
		out = append(out, c)
	}
	s.miningMu.Unlock()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Term < out[j].Term
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SetSearchExperimentAudited updates the process-local phase-two A/B
// experiment assignment for new searches (treatment vs phase-one control).
func (c *Community) SetSearchExperimentAudited(ctx context.Context, bearer [32]byte, enabled bool, treatmentPercent int, accounts []string, name string) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if treatmentPercent < 0 || treatmentPercent > 100 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "phase2"
	}
	if len(name) > 64 || strings.ContainsAny(name, "\x00\r\n\t") || len(accounts) > 1000 {
		return PostResponse{}, posts.ErrInvalidIntent
	}
	cleanAccounts := make([]string, 0, len(accounts))
	for _, id := range accounts {
		if _, err := uuid.Parse(id); err != nil {
			return PostResponse{}, posts.ErrInvalidIntent
		}
		cleanAccounts = append(cleanAccounts, id)
	}
	return c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		if err := c.auditSearchDebug(ctx, tx, account, "", "set_experiment", map[string]any{
			"enabled": enabled, "treatmentPercent": treatmentPercent, "accounts": len(cleanAccounts), "experiment": name,
		}); err != nil {
			return nil, err
		}
		s := c.posts.search
		next := make(map[string]bool, len(cleanAccounts))
		for _, id := range cleanAccounts {
			next[id] = true
		}
		s.experimentMu.Lock()
		s.experimentEnabled = enabled
		s.experimentRollback = !enabled
		s.experimentName = name
		s.experimentTreatmentPercent = treatmentPercent
		s.experimentAccounts = next
		s.experimentMu.Unlock()
		return map[string]any{"enabled": enabled, "treatmentPercent": treatmentPercent, "accountCount": len(cleanAccounts), "name": name}, nil
	})
}

// SearchDictionaryInput is the admin dictionary maintenance request.
type SearchDictionaryInput struct {
	Action      string
	EntryID     string
	Standard    string
	Aliases     []string
	Pinyin      []string
	Initials    []string
	CourseCode  string
	Category    string
	Enabled     *bool
	Description string
}

var dictionaryEntryIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
var dictionaryPinyinPattern = regexp.MustCompile(`^[a-z0-9]+$`)

func validateSearchDictionaryInput(in SearchDictionaryInput) error {
	if in.Action != "list" && in.Action != "upsert" && in.Action != "publish" && in.Action != "candidates" {
		return posts.ErrInvalidIntent
	}
	if len(in.Description) > 512 {
		return posts.ErrInvalidIntent
	}
	if in.Action != "upsert" {
		return nil
	}
	if !dictionaryEntryIDPattern.MatchString(strings.ToLower(strings.TrimSpace(in.EntryID))) {
		return posts.ErrInvalidIntent
	}
	if strings.TrimSpace(in.Standard) == "" || utf8.RuneCountInString(in.Standard) > 128 || strings.ContainsAny(in.Standard, "\x00\r\n\t") {
		return posts.ErrInvalidIntent
	}
	for _, list := range [][]string{in.Aliases, in.Pinyin, in.Initials} {
		if len(list) > 64 {
			return posts.ErrInvalidIntent
		}
	}
	for _, a := range in.Aliases {
		if strings.TrimSpace(a) == "" || utf8.RuneCountInString(a) > 128 || strings.ContainsAny(a, "\x00\r\n\t") {
			return posts.ErrInvalidIntent
		}
	}
	for _, p := range in.Pinyin {
		if len(p) > 32 || !dictionaryPinyinPattern.MatchString(p) {
			return posts.ErrInvalidIntent
		}
	}
	for _, p := range in.Initials {
		if len(p) < 2 || len(p) > 32 || !dictionaryPinyinPattern.MatchString(p) {
			return posts.ErrInvalidIntent
		}
	}
	if len(in.CourseCode) > 32 || len(in.Category) > 64 || strings.ContainsAny(in.CourseCode+in.Category, "\x00\r\n\t") {
		return posts.ErrInvalidIntent
	}
	return nil
}

// ManageSearchDictionary is the audited ADMIN dictionary maintenance entry:
// action=list returns maintained entries and current version; upsert writes a
// versioned entry immediately; publish records a new version snapshot and
// refreshes the runtime dictionary snapshot.
func (c *Community) ManageSearchDictionary(ctx context.Context, bearer [32]byte, in SearchDictionaryInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if err := validateSearchDictionaryInput(in); err != nil {
		return PostResponse{}, err
	}
	response, err := c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		role, err := moderationRole(ctx, tx, account)
		if err != nil {
			return nil, err
		}
		if role != "ADMIN" {
			return nil, errSearchDebugDenied
		}
		switch in.Action {
		case "list":
			if err := c.auditSearchDebug(ctx, tx, account, "", "debug_search", map[string]any{"view": "dictionary"}); err != nil {
				return nil, err
			}
			rows, err := tx.Query(ctx, `SELECT entry_id,standard,aliases,pinyin,initials,course_code,category,enabled,version
 FROM c_posts.post_search_dictionary_entries ORDER BY entry_id`)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			entries := make([]map[string]any, 0, 16)
			for rows.Next() {
				var e searchrelevance.DictionaryEntry
				if err := rows.Scan(&e.ID, &e.Standard, &e.Aliases, &e.Pinyin, &e.Initials, &e.CourseCode, &e.Category, &e.Enabled, &e.Version); err != nil {
					return nil, err
				}
				entries = append(entries, map[string]any{
					"id": e.ID, "standard": e.Standard, "aliases": e.Aliases, "pinyin": e.Pinyin,
					"initials": e.Initials, "courseCode": e.CourseCode, "category": e.Category,
					"enabled": e.Enabled, "version": e.Version,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			snap := c.posts.search.dictionarySnapshot()
			return map[string]any{"action": "list", "dictionaryVersion": snap.DictDigestForVersion(), "entries": entries}, nil
		case "upsert":
			enabled := true
			if in.Enabled != nil {
				enabled = *in.Enabled
			}
			entryID := strings.ToLower(strings.TrimSpace(in.EntryID))
			aliases := append([]string(nil), in.Aliases...)
			pinyin := append([]string(nil), in.Pinyin...)
			initials := append([]string(nil), in.Initials...)
			if aliases == nil {
				aliases = []string{}
			}
			if pinyin == nil {
				pinyin = []string{}
			}
			if initials == nil {
				initials = []string{}
			}
			var version int64
			if err := tx.QueryRow(ctx, `SELECT nextval('c_posts.post_search_dictionary_version_seq')`).Scan(&version); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_dictionary_entries
 (entry_id,standard,aliases,pinyin,initials,course_code,category,enabled,version,updated_by,updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,now())
 ON CONFLICT(entry_id) DO UPDATE SET standard=EXCLUDED.standard,aliases=EXCLUDED.aliases,pinyin=EXCLUDED.pinyin,
  initials=EXCLUDED.initials,course_code=EXCLUDED.course_code,category=EXCLUDED.category,enabled=EXCLUDED.enabled,
  version=EXCLUDED.version,updated_by=EXCLUDED.updated_by,updated_at=now()`,
				entryID, strings.TrimSpace(in.Standard), aliases, pinyin, initials,
				strings.ToUpper(strings.TrimSpace(in.CourseCode)), strings.TrimSpace(in.Category), enabled, version, account); err != nil {
				return nil, err
			}
			entryCount := 0
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM c_posts.post_search_dictionary_entries`).Scan(&entryCount); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_dictionary_versions(version,description,entry_count,published_by)
 VALUES($1,$2,$3,$4)`, version, strings.TrimSpace(in.Description), entryCount, account); err != nil {
				return nil, err
			}
			if err := resetAliasDocumentStateTx(ctx, tx); err != nil {
				return nil, err
			}
			if err := c.auditSearchDebug(ctx, tx, account, "", "dictionary_upsert", map[string]any{
				"entryId": entryID, "version": version, "enabled": enabled,
			}); err != nil {
				return nil, err
			}
			return map[string]any{"action": "upsert", "entryId": entryID, "version": version, "entryCount": entryCount, "enabled": enabled}, nil
		case "candidates":
			if err := c.auditSearchDebug(ctx, tx, account, "", "debug_search", map[string]any{"view": "dictionary_candidates"}); err != nil {
				return nil, err
			}
			snap := c.posts.search.miningSnapshot(25)
			items := make([]map[string]any, 0, len(snap))
			for _, item := range snap {
				items = append(items, map[string]any{"term": item.Term, "count": item.Count, "zeroResult": item.Zero, "reSearch": item.ReSearch})
			}
			return map[string]any{"action": "candidates", "candidates": items, "dictionaryVersion": c.posts.search.dictionarySnapshot().DictDigestForVersion()}, nil
		default: // publish
			var version int64
			if err := tx.QueryRow(ctx, `SELECT nextval('c_posts.post_search_dictionary_version_seq')`).Scan(&version); err != nil {
				return nil, err
			}
			entryCount := 0
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM c_posts.post_search_dictionary_entries WHERE enabled`).Scan(&entryCount); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_dictionary_versions(version,description,entry_count,published_by)
 VALUES($1,$2,$3,$4)`, version, strings.TrimSpace(in.Description), entryCount, account); err != nil {
				return nil, err
			}
			if err := resetAliasDocumentStateTx(ctx, tx); err != nil {
				return nil, err
			}
			if err := c.auditSearchDebug(ctx, tx, account, "", "dictionary_publish", map[string]any{
				"version": version, "entryCount": entryCount,
			}); err != nil {
				return nil, err
			}
			return map[string]any{"action": "publish", "version": version, "entryCount": entryCount}, nil
		}
	})
	if err != nil {
		return PostResponse{}, err
	}
	if in.Action == "upsert" || in.Action == "publish" {
		if reloadErr := c.reloadSearchDictionary(ctx); reloadErr != nil {
			return PostResponse{}, reloadErr
		}
	}
	return response, nil
}

// SearchFeedbackInput is the optional click/dwell/page feedback payload. The
// raw keyword is hashed, never persisted or logged.
type SearchFeedbackInput struct {
	Event    string
	Keyword  string
	Mode     string
	PostID   string
	Position *int
	DwellMs  *int
}

func validateSearchFeedbackInput(in SearchFeedbackInput) (string, int, error) {
	if in.Event != "click" && in.Event != "dwell" && in.Event != "page" {
		return "", 0, posts.ErrInvalidIntent
	}
	keyword, err := posts.NormalizeSearchKeyword(in.Keyword)
	if err != nil {
		return "", 0, posts.ErrInvalidIntent
	}
	if in.Mode != "" && !searchrelevance.ValidateRequestMode(in.Mode) {
		return "", 0, posts.ErrInvalidIntent
	}
	if in.PostID != "" {
		if _, err := posts.ParseResourceID(in.PostID); err != nil {
			return "", 0, posts.ErrInvalidIntent
		}
	}
	if in.Position != nil && (*in.Position < 0 || *in.Position > 100) {
		return "", 0, posts.ErrInvalidIntent
	}
	if in.DwellMs != nil && (*in.DwellMs < 0 || *in.DwellMs > 24*3600*1000) {
		return "", 0, posts.ErrInvalidIntent
	}
	return keyword, utf8.RuneCountInString(keyword), nil
}

// RecordSearchFeedback stores an anonymized click/dwell/page feedback event in
// the authenticated C Gate session. Only the query SHA-256 and bounded
// metadata are stored.
func (c *Community) RecordSearchFeedback(ctx context.Context, bearer [32]byte, in SearchFeedbackInput) (PostResponse, error) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return PostResponse{}, ErrAuthorizationUnavailable
	}
	if !c.posts.search.effectiveConfig().FeedbackEnabled {
		return PostResponse{}, postError("SEARCH_FEEDBACK_DISABLED", 409)
	}
	keyword, queryLen, err := validateSearchFeedbackInput(in)
	if err != nil {
		return PostResponse{}, err
	}
	hash := sha256.Sum256([]byte(searchrelevance.NormalizeQuery(keyword)))
	queryHash := hex.EncodeToString(hash[:])
	response, err := c.withPostSession(ctx, bearer, func(tx pgx.Tx, account uuid.UUID, _ AuthorizationDecision, _ restriction) (any, error) {
		_, group := c.posts.search.configForAccount(account.String(), time.Now().UTC())
		_, err := tx.Exec(ctx, `INSERT INTO c_posts.post_search_feedback_events
 (event_type,query_sha256,query_len,mode,experiment_group,post_id,position,dwell_ms)
 VALUES($1,$2,$3,$4,$5,NULLIF($6::text,'')::uuid,$7,$8)`,
			in.Event, queryHash, queryLen, in.Mode, group, in.PostID, nullableInt(in.Position), nullableInt(in.DwellMs))
		if err != nil {
			return nil, err
		}
		return posts.SearchFeedbackAck{Recorded: true}, nil
	})
	if err == nil && c.posts.search != nil {
		c.posts.search.metrics.RecordFeedback(in.Event)
	}
	return response, err
}

func nullableInt(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}

type searchFeedbackEvent struct {
	queryHash    string
	queryLen     int
	mode         string
	route        string
	group        string
	rerankStatus string
	resultCount  int
	continuation bool
	reSearch     bool
	latencyMS    float64
	// Phase-three opt-in operations aggregates. Only the normalized query term
	// and aggregate flags are queued; no account or session identifier.
	trendTerm string
	candidate bool
}

// recordSearchEventForAccount enqueues an anonymized search event into the
// bounded in-process writer queue. Search responses never wait on DB writes;
// a full queue or slow/failed writer drops events and increments a metric.
func (c *Community) recordSearchEventForAccount(account string, query posts.SearchQuery, mode, route, group, rerankStatus string, resultCount int, zero, continuation bool, latencyMS float64) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return
	}
	s := c.posts.search
	cfg := s.effectiveConfig()
	feedbackActive := cfg.FeedbackEnabled || cfg.FeedbackOpsEnabled || cfg.SuggestionsEnabled
	if !feedbackActive {
		return
	}
	keyword := query.Keyword
	normalized := searchrelevance.NormalizeQuery(keyword)
	hash := sha256.Sum256([]byte(normalized))
	queryHash := hex.EncodeToString(hash[:])
	reSearch := false
	if !continuation && s.detectReSearch(account, queryHash) {
		reSearch = true
		s.metrics.RecordReSearch()
	}
	s.noteMiningCandidate(keyword, zero, reSearch)
	trendTerm := ""
	if (cfg.FeedbackOpsEnabled || cfg.SuggestionsEnabled) && searchOpsTermValid(normalized) {
		trendTerm = normalized
	}
	candidate := cfg.FeedbackOpsEnabled && trendTerm != "" && (zero || reSearch)
	ev := searchFeedbackEvent{
		queryHash: queryHash, queryLen: utf8.RuneCountInString(keyword),
		mode: mode, route: route, group: group, rerankStatus: rerankStatus,
		resultCount: resultCount, continuation: continuation, reSearch: reSearch, latencyMS: latencyMS,
		trendTerm: trendTerm, candidate: candidate,
	}
	if s.feedbackCh == nil {
		s.metrics.RecordFeedbackDrop()
		return
	}
	select {
	case s.feedbackCh <- ev:
	default:
		s.metrics.RecordFeedbackDrop()
		logPhase2Warning("post_search_feedback_dropped", "queue_full")
	}
}

// runSearchFeedbackWriter drains the bounded feedback queue asynchronously.
// It exists for the lifetime of the search service; per-event writes have a
// hard timeout and failures/drops are observable via metrics.
func (c *Community) runSearchFeedbackWriter(s *searchServices) {
	if c == nil || c.pool == nil || s == nil {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case ev, ok := <-s.feedbackCh:
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_, err := c.pool.Exec(ctx, `INSERT INTO c_posts.post_search_feedback_events
 (event_type,query_sha256,query_len,mode,route,experiment_group,rerank_status,result_count,page_continuation,re_search,latency_ms)
 VALUES('search',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				ev.queryHash, ev.queryLen, ev.mode, ev.route, ev.group, ev.rerankStatus, ev.resultCount, ev.continuation, ev.reSearch, ev.latencyMS)
			if err == nil && ev.trendTerm != "" {
				_, err = c.pool.Exec(ctx, `INSERT INTO c_posts.post_search_query_trends
 (query_sha256,term,day,search_count,zero_count,research_count,page_count)
 VALUES($1,$2,(now() AT TIME ZONE 'UTC')::date,1,$3,$4,$5)
 ON CONFLICT(query_sha256,day) DO UPDATE SET
  term=EXCLUDED.term,
  search_count=post_search_query_trends.search_count+1,
  zero_count=post_search_query_trends.zero_count+$3,
  research_count=post_search_query_trends.research_count+$4,
  page_count=post_search_query_trends.page_count+$5`,
					ev.queryHash, ev.trendTerm, boolToInt(ev.resultCount == 0), boolToInt(ev.reSearch), boolToInt(ev.continuation))
				if err == nil && ev.candidate {
					_, err = c.pool.Exec(ctx, `INSERT INTO c_posts.post_search_query_candidates
 (query_sha256,term,total_count,zero_count,research_count,last_seen_at)
 VALUES($1,$2,1,$3,$4,now())
 ON CONFLICT(query_sha256) DO UPDATE SET
  term=EXCLUDED.term,
  total_count=post_search_query_candidates.total_count+1,
  zero_count=post_search_query_candidates.zero_count+$3,
  research_count=post_search_query_candidates.research_count+$4,
  last_seen_at=now()`,
						ev.queryHash, ev.trendTerm, boolToInt(ev.resultCount == 0), boolToInt(ev.reSearch))
				}
			}
			cancel()
			if err != nil {
				s.metrics.RecordFeedbackDrop()
				logPhase2Warning("post_search_feedback_dropped", "write_failed")
				continue
			}
			s.metrics.RecordFeedback("search")
		case <-ticker.C:
			c.pruneSearchFeedbackIfDue(context.Background())
		}
	}
}

func resetAliasDocumentStateTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT c_posts.reset_post_search_alias_document_state()`)
	return err
}

// PruneSearchFeedback enforces feedbackRetentionDays across all anonymized
// feedback state: event rows by created_at, UTC-day query trend aggregates by
// day bucket, and query candidates by last_seen_at (pending/reviewed/published
// candidates without new occurrences within the retention window are dropped;
// dictionary entries promoted from candidates are separate maintained state).
func (c *Community) PruneSearchFeedback(ctx context.Context, retentionDays int) (int64, error) {
	if c == nil || c.pool == nil {
		return 0, ErrAuthorizationUnavailable
	}
	if retentionDays <= 0 {
		retentionDays = c.posts.search.effectiveConfig().FeedbackRetentionDays
	}
	if retentionDays < 1 || retentionDays > 3650 {
		retentionDays = 30
	}
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `DELETE FROM c_posts.post_search_feedback_events WHERE created_at < now() - make_interval(days => $1)`, retentionDays)
	if err != nil {
		return 0, err
	}
	deleted := tag.RowsAffected()
	tag, err = tx.Exec(ctx, `DELETE FROM c_posts.post_search_query_trends WHERE day < ((now() AT TIME ZONE 'UTC')::date - $1::int)`, retentionDays)
	if err != nil {
		return 0, err
	}
	deleted += tag.RowsAffected()
	tag, err = tx.Exec(ctx, `DELETE FROM c_posts.post_search_query_candidates WHERE last_seen_at < now() - make_interval(days => $1)`, retentionDays)
	if err != nil {
		return 0, err
	}
	deleted += tag.RowsAffected()
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return deleted, nil
}

func (c *Community) pruneSearchFeedbackIfDue(ctx context.Context) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return
	}
	s := c.posts.search
	cfg := s.effectiveConfig()
	if !cfg.FeedbackEnabled && !cfg.FeedbackOpsEnabled && !cfg.SuggestionsEnabled {
		return
	}
	s.feedbackPruneMu.Lock()
	if time.Since(s.lastFeedbackPrune) < time.Hour {
		s.feedbackPruneMu.Unlock()
		return
	}
	s.lastFeedbackPrune = time.Now()
	s.feedbackPruneMu.Unlock()
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := c.PruneSearchFeedback(pctx, s.effectiveConfig().FeedbackRetentionDays); err != nil {
		logPhase2Warning("post_search_feedback_prune_failed", "retention_cleanup")
	}
}

func (s *searchServices) detectReSearch(accountKey, queryHash string) bool {
	if s == nil || accountKey == "" || queryHash == "" {
		return false
	}
	now := time.Now()
	s.reSearchMu.Lock()
	defer s.reSearchMu.Unlock()
	if s.lastSearches == nil {
		s.lastSearches = make(map[string]lastSearchState)
	}
	if len(s.lastSearches) > 4096 {
		for k, v := range s.lastSearches {
			if now.Sub(v.at) > 10*time.Minute {
				delete(s.lastSearches, k)
			}
		}
		if len(s.lastSearches) > 4096 {
			s.lastSearches = make(map[string]lastSearchState)
		}
	}
	prev, ok := s.lastSearches[accountKey]
	s.lastSearches[accountKey] = lastSearchState{hash: queryHash, at: now}
	return ok && prev.hash == queryHash && now.Sub(prev.at) <= 10*time.Minute
}

// SearchFeedbackSummary is the anonymized feedback aggregate exposed in the
// admin metrics/dashboard view.
type SearchFeedbackSummary struct {
	Searches         int64   `json:"searches"`
	Clicks           int64   `json:"clicks"`
	Dwells           int64   `json:"dwells"`
	Pages            int64   `json:"pages"`
	ZeroResults      int64   `json:"zeroResults"`
	Continuations    int64   `json:"continuations"`
	ReSearches       int64   `json:"reSearches"`
	AvgDwellMS       float64 `json:"avgDwellMs"`
	ClickRate        float64 `json:"clickRate"`
	ZeroResultRate   float64 `json:"zeroResultRate"`
	ContinuationRate float64 `json:"continuationRate"`
	ReSearchRate     float64 `json:"reSearchRate"`
}

type ExperimentGroupMetrics struct {
	Searches         int64   `json:"searches"`
	Clicks           int64   `json:"clicks"`
	ClickRate        float64 `json:"clickRate"`
	ZeroResultRate   float64 `json:"zeroResultRate"`
	ContinuationRate float64 `json:"continuationRate"`
	ReSearchRate     float64 `json:"reSearchRate"`
	AvgLatencyMS     float64 `json:"avgLatencyMs"`
}

func (c *Community) readSearchFeedbackSummary(ctx context.Context) (SearchFeedbackSummary, map[string]ExperimentGroupMetrics) {
	var s SearchFeedbackSummary
	groups := map[string]ExperimentGroupMetrics{}
	if c == nil || c.pool == nil {
		return s, groups
	}
	err := c.pool.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE event_type='search'),
 count(*) FILTER (WHERE event_type='click'),
 count(*) FILTER (WHERE event_type='dwell'),
 count(*) FILTER (WHERE event_type='page'),
 count(*) FILTER (WHERE event_type='search' AND result_count=0),
 count(*) FILTER (WHERE event_type='search' AND page_continuation),
 count(*) FILTER (WHERE event_type='search' AND re_search),
 COALESCE(avg(dwell_ms) FILTER (WHERE event_type='dwell'),0)
 FROM c_posts.post_search_feedback_events`).Scan(
		&s.Searches, &s.Clicks, &s.Dwells, &s.Pages, &s.ZeroResults, &s.Continuations, &s.ReSearches, &s.AvgDwellMS)
	if err != nil {
		return s, groups
	}
	if s.Searches > 0 {
		s.ClickRate = float64(s.Clicks) / float64(s.Searches)
		s.ZeroResultRate = float64(s.ZeroResults) / float64(s.Searches)
		s.ContinuationRate = float64(s.Continuations) / float64(s.Searches)
		s.ReSearchRate = float64(s.ReSearches) / float64(s.Searches)
	}
	rows, err := c.pool.Query(ctx, `SELECT COALESCE(experiment_group,''),
 count(*) FILTER (WHERE event_type='search'),
 count(*) FILTER (WHERE event_type='click'),
 count(*) FILTER (WHERE event_type='search' AND result_count=0),
 count(*) FILTER (WHERE event_type='search' AND page_continuation),
 count(*) FILTER (WHERE event_type='search' AND re_search),
 COALESCE(avg(latency_ms) FILTER (WHERE event_type='search'),0)
 FROM c_posts.post_search_feedback_events GROUP BY experiment_group`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var group string
			var searches, clicks, zero, cont, re float64
			var avgLat float64
			if err := rows.Scan(&group, &searches, &clicks, &zero, &cont, &re, &avgLat); err != nil {
				break
			}
			gm := ExperimentGroupMetrics{Searches: int64(searches), Clicks: int64(clicks), AvgLatencyMS: avgLat}
			if searches > 0 {
				gm.ClickRate = clicks / searches
				gm.ZeroResultRate = zero / searches
				gm.ContinuationRate = cont / searches
				gm.ReSearchRate = re / searches
			}
			groups[group] = gm
		}
	}
	return s, groups
}

// --- Phase-two hybrid SQL helpers ---

const phase2ContentSQL = `
SELECT p.post_id,
 COALESCE(to_jsonb(p)->>'edited_title',x.title),
 left(COALESCE(to_jsonb(p)->>'edited_body',x.body), 4000),
 COALESCE(to_jsonb(p)->'tags','[]'::jsonb),
 p.owner_account_id
FROM c_posts.posts p
JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
WHERE p.post_id = ANY($1::uuid[])
 AND p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
 AND p.publication_ordinal <= $2
 AND ($3::uuid IS NULL OR p.channel_id=$3)
 AND NOT (p.channel_id = ANY($4::uuid[]))
 AND NOT c_posts.accounts_blocked($5,p.owner_account_id)`

type phase2Content struct {
	title, body string
	tags        []string
	authorID    string
}

func (c *Community) loadPhase2Content(ctx context.Context, ids []string, account uuid.UUID, query posts.SearchQuery, ceiling int64, preferences posts.FeedPreferences) (map[string]phase2Content, error) {
	out := make(map[string]phase2Content, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	tx, err := begin(ctx, c.pool)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	sql := phase2ContentSQL
	if c.posts.hiddenPostsEnabled {
		sql += " AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	args := []any{ids, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), account}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, title, body, author string
		var tags []string
		if err := rows.Scan(&id, &title, &body, &tags, &author); err != nil {
			return nil, err
		}
		out[id] = phase2Content{title: title, body: body, tags: tags, authorID: author}
	}
	return out, rows.Err()
}

// phase2SupplementSQLBase uses the existing post_search_documents trigram
// index (search_key LIKE hex pattern) and alias/pinyin trigram indexes to
// prefilter candidates, then counts field hits only for the small candidate
// set. The final C Gate projection still re-verifies current visible content.
const phase2SupplementSQLBase = `
WITH matched_ids AS MATERIALIZED (
 -- Bound each branch before UNION so high-frequency recall terms (for example
 -- a common dictionary alias) cannot materialize the full corpus; the outer
 -- LIMIT caps the combined prefilter set passed to field-hit scoring.
 SELECT post_id FROM (
  (SELECT d.post_id FROM c_posts.post_search_documents d
   WHERE __TERM_FILTER__ LIMIT 1200)
  UNION
  (SELECT a.post_id FROM c_posts.post_search_alias_documents a
   WHERE __ALIAS_FILTER__ LIMIT 1200)
  UNION
  (SELECT a.post_id FROM c_posts.post_search_alias_documents a
   WHERE __PINYIN_FILTER__ LIMIT 1200)
 ) u LIMIT 1200
),
candidates AS (
 SELECT p.post_id, p.channel_id, p.published_at, p.publication_ordinal, p.owner_account_id,
  d.title_norm, d.body_norm, d.tags_norm, COALESCE(a.alias_text,'') AS alias_text,
  (a.title_pinyin || ' ' || a.body_pinyin || ' ' || a.tags_pinyin) AS pinyin_text,
  (a.title_initials || ' ' || a.body_initials || ' ' || a.tags_initials) AS initials_text
 FROM matched_ids m
 JOIN c_posts.posts p ON p.post_id=m.post_id
 JOIN c_posts.publication_tasks t ON t.post_id=p.post_id
 JOIN c_posts.attempt_contents x ON x.task_id=t.task_id AND x.version=p.published_attempt_version
 JOIN c_posts.post_search_documents d ON d.post_id=p.post_id
  AND d.source_version=p.published_attempt_version AND d.content_revision=COALESCE(p.edit_revision,p.post_id)
 LEFT JOIN c_posts.post_search_alias_documents a ON a.post_id=p.post_id
 WHERE p.visibility='PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
  AND p.publication_ordinal <= $2
  AND ($3::uuid IS NULL OR p.channel_id=$3)
  AND NOT (p.channel_id = ANY($4::uuid[]))
  AND NOT c_posts.accounts_blocked($5,p.owner_account_id)
  __HIDDEN__
),
scored AS (
 SELECT c.*,
  (SELECT count(*) FROM unnest($1::text[]) term WHERE strpos(c.title_norm, term)>0) AS title_hits,
  (SELECT count(*) FROM unnest($1::text[]) term WHERE strpos(c.body_norm, term)>0) AS body_hits,
  (SELECT count(*) FROM unnest($1::text[]) term
    WHERE EXISTS(SELECT 1 FROM unnest(c.tags_norm) tg WHERE strpos(tg, term)>0)) AS tag_hits,
  (SELECT count(*) FROM unnest($1::text[]) term WHERE strpos(c.alias_text, term)>0) AS alias_hits,
  (cardinality($6::text[]) > 0 AND NOT EXISTS(
     SELECT 1 FROM unnest($6::text[]) tok
     WHERE strpos(c.pinyin_text, tok)=0 AND strpos(c.initials_text, tok)=0)) AS pinyin_match
 FROM candidates c
)
SELECT post_id, channel_id, published_at, publication_ordinal, owner_account_id,
 title_hits, body_hits, tag_hits, alias_hits, pinyin_match
FROM scored
WHERE (title_hits+body_hits+tag_hits+alias_hits > 0 OR pinyin_match)
  AND __CONTENT_GROUP_FILTER__
ORDER BY (title_hits*6 + tag_hits*4 + body_hits*3 + alias_hits*2 + CASE WHEN pinyin_match THEN 3 ELSE 0 END) DESC,
 published_at DESC, publication_ordinal DESC, post_id DESC
LIMIT $7`

func escapePostgresLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}

func (c *Community) loadPhase2SupplementalCandidates(ctx context.Context, tx pgx.Tx, query posts.SearchQuery, account uuid.UUID, ceiling int64, preferences posts.FeedPreferences, cfg searchrelevance.Config, analysis searchrelevance.QueryAnalysis) ([]searchrelevance.LiteralCandidate, error) {
	if len(analysis.RecallTerms) == 0 && len(analysis.PinyinTokens) == 0 {
		return nil, nil
	}
	terms := make([]string, 0, len(analysis.RecallTerms))
	for _, rt := range analysis.RecallTerms {
		if t := strings.TrimSpace(rt.Term); t != "" {
			terms = append(terms, searchrelevance.NormalizeQuery(t))
		}
	}
	pinyinTokens := make([]string, 0, len(analysis.PinyinTokens))
	for _, tok := range analysis.PinyinTokens {
		if len(tok) >= 2 {
			pinyinTokens = append(pinyinTokens, tok)
		}
	}
	if len(terms) == 0 && len(pinyinTokens) == 0 {
		return nil, nil
	}
	var aliasReady bool
	if err := tx.QueryRow(ctx, `SELECT ready FROM c_posts.post_search_alias_document_state WHERE singleton`).Scan(&aliasReady); err != nil {
		return nil, err
	}
	args := []any{terms, ceiling, nullablePostID(query.ChannelID), effectiveFeedBlocks(ctx, preferences.BlockedChannelIDs), account, pinyinTokens, cfg.CandidatePool}
	next := 7
	termFilter := "false"
	aliasFilter := "false"
	if len(terms) > 0 {
		ors := make([]string, 0, len(terms))
		for _, term := range terms {
			next++
			args = append(args, "%"+hex.EncodeToString([]byte(term))+"%")
			ors = append(ors, fmt.Sprintf("d.search_key LIKE $%d", next))
		}
		termFilter = "(" + strings.Join(ors, " OR ") + ")"
		if aliasReady {
			aliasOrs := make([]string, 0, len(terms))
			for _, term := range terms {
				next++
				args = append(args, "%"+hex.EncodeToString([]byte(term))+"%")
				aliasOrs = append(aliasOrs, fmt.Sprintf("a.alias_key LIKE $%d", next))
			}
			aliasFilter = "(" + strings.Join(aliasOrs, " OR ") + ")"
		}
	}
	pinyinFilter := "false"
	if aliasReady && len(pinyinTokens) > 0 {
		ors := make([]string, 0, len(pinyinTokens))
		for _, tok := range pinyinTokens {
			next++
			args = append(args, "%"+escapePostgresLike(tok)+"%")
			ors = append(ors, fmt.Sprintf("((a.title_pinyin || ' ' || a.body_pinyin || ' ' || a.tags_pinyin) LIKE $%d OR (a.title_initials || ' ' || a.body_initials || ' ' || a.tags_initials) LIKE $%d)", next, next))
		}
		// Token-wise AND; each token may match full pinyin or initials. Both
		// concatenated expressions have GIN trigram indexes in migration 0061.
		pinyinFilter = "(" + strings.Join(ors, " AND ") + ")"
	}
	contentGroupFilter := "true"
	if searchrelevance.MultiContentFullDictionaryQuery(analysis) {
		groups := searchrelevance.ContentRecallGroups(analysis)
		if len(groups) == 0 {
			contentGroupFilter = "FALSE"
		} else {
			parts := make([]string, 0, len(groups))
			for _, group := range groups {
				if len(group.Terms) == 0 {
					parts = append(parts, "FALSE")
					continue
				}
				next++
				args = append(args, group.Terms)
				// Check group coverage against visible normalized fields, not
				// alias_text: dictionary alias expansion can contain another
				// group's term as a substring (for example 高数教材 contains
				// 教材) and must not let a single-group document pass.
				parts = append(parts, fmt.Sprintf(`(EXISTS(SELECT 1 FROM unnest($%d::text[]) AS gt(term) WHERE strpos(scored.title_norm,gt.term)>0 OR strpos(scored.body_norm,gt.term)>0 OR EXISTS(SELECT 1 FROM unnest(scored.tags_norm) AS tg(term) WHERE strpos(tg.term,gt.term)>0)))`, next))
			}
			contentGroupFilter = "(" + strings.Join(parts, " AND ") + ")"
		}
	}
	sql := strings.Replace(phase2SupplementSQLBase, "__TERM_FILTER__", termFilter, 1)
	sql = strings.Replace(sql, "__ALIAS_FILTER__", aliasFilter, 1)
	sql = strings.Replace(sql, "__PINYIN_FILTER__", pinyinFilter, 1)
	sql = strings.Replace(sql, "__CONTENT_GROUP_FILTER__", contentGroupFilter, 1)
	hiddenClause := ""
	if c.posts.hiddenPostsEnabled {
		hiddenClause = "AND NOT EXISTS(SELECT 1 FROM c_posts.hidden_posts hp WHERE hp.account_id=$5 AND hp.post_id=p.post_id AND hp.hidden)"
	}
	sql = strings.Replace(sql, "__HIDDEN__", hiddenClause, 1)
	filterClause, args := c.appendSearchFilterSQL(query.Filters, args)
	sql = injectSearchFilterSQL(sql, "AND NOT c_posts.accounts_blocked($5,p.owner_account_id)", filterClause)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]searchrelevance.LiteralCandidate, 0, 32)
	for rows.Next() {
		var item searchrelevance.LiteralCandidate
		var titleHits, bodyHits, tagHits, aliasHits int
		var pinyinMatch bool
		if err := rows.Scan(&item.PostID, &item.ChannelID, &item.PublishedAt, &item.Ordinal, &item.AuthorID,
			&titleHits, &bodyHits, &tagHits, &aliasHits, &pinyinMatch); err != nil {
			return nil, err
		}
		item.PublishedAt = item.PublishedAt.UTC()
		item.Relevance = 1
		item.MatchedTitle = titleHits > 0
		item.MatchedBody = bodyHits > 0
		item.MatchedTags = tagHits > 0
		item.Supplement = true
		item.ExpansionSource = "expand"
		if pinyinMatch {
			item.ExpansionSource = "pinyin"
		}
		hits := titleHits + bodyHits + tagHits + aliasHits
		weight := cfg.ExpansionWeight + 0.12*float64(hits-1)
		if pinyinMatch && weight < cfg.TypoWeight {
			weight = cfg.TypoWeight
		}
		if weight > 0.95 {
			weight = 0.95
		}
		if weight < 0.2 {
			weight = 0.2
		}
		item.ExpansionWeight = weight
		out = append(out, item)
	}
	return out, rows.Err()
}

// verifyPhase2SupplementMatch re-verifies a supplemental candidate against
// the current visible title/tags/body returned by the final C Gate projection.
func verifyPhase2SupplementMatch(analysis searchrelevance.QueryAnalysis, title, body string, tags []string) bool {
	all := searchrelevance.NormalizeQuery(title) + " " + searchrelevance.NormalizeQuery(body)
	for _, tag := range tags {
		all += " " + searchrelevance.NormalizeQuery(tag)
	}
	if searchrelevance.MultiContentFullDictionaryQuery(analysis) {
		groups := searchrelevance.ContentRecallGroups(analysis)
		return searchrelevance.ContentRecallGroupsCovered(groups, func(term string) bool { return strings.Contains(all, term) })
	}
	for _, rt := range analysis.RecallTerms {
		term := searchrelevance.NormalizeQuery(rt.Term)
		if term != "" && strings.Contains(all, term) {
			return true
		}
	}
	if len(analysis.PinyinTokens) > 0 {
		text := title + " " + strings.Join(tags, " ") + " " + body
		py := searchrelevance.PinyinFull(text)
		pyInitials := searchrelevance.PinyinInitials(text)
		allMatch := true
		for _, tok := range analysis.PinyinTokens {
			if len(tok) < 2 {
				continue
			}
			if !strings.Contains(py, tok) && !strings.Contains(pyInitials, tok) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

// logPhase2Warning is reserved for structured operational warnings; it never
// accepts raw query text.
func logPhase2Warning(event, reason string) {
	slog.Warn(event, "reason", reason)
}

var errPhase2Unavailable = errors.New("phase-two search enhancement unavailable")

// refreshDictionaryIfChanged reloads the runtime dictionary snapshot when a
// newer published version is visible (worker call; bounded single query).
func (c *Community) refreshDictionaryIfChanged(ctx context.Context) {
	if c == nil || c.posts == nil || c.posts.search == nil {
		return
	}
	s := c.posts.search
	s.mu.RLock()
	enabled := s.enabled
	s.mu.RUnlock()
	cfg := s.effectiveConfig()
	if !(cfg.Phase2RankingActive() || enabled) {
		return
	}
	var version int64
	if err := c.pool.QueryRow(ctx, `SELECT COALESCE((SELECT max(version) FROM c_posts.post_search_dictionary_versions),0)`).Scan(&version); err != nil {
		return
	}
	label := searchrelevance.DefaultDictionaryVersion
	if version > 0 {
		label = fmt.Sprintf("db-%d", version)
	}
	if s.dictionarySnapshot().Version == label {
		return
	}
	if dict, err := c.loadSearchDictionary(ctx); err == nil {
		s.setDictionary(dict)
		if _, resetErr := c.pool.Exec(ctx, `SELECT c_posts.reset_post_search_alias_document_state()`); resetErr != nil {
			logPhase2Warning("post_search_alias_reset_failed", "dictionary_changed")
		}
	}
}

// RefreshSearchAliasDocuments advances the bounded alias/pinyin projection
// backfill up to maxBatches batches. It is called by the background worker and
// by explicit operator/test flows after a dictionary publish resets readiness.
func (c *Community) RefreshSearchAliasDocuments(ctx context.Context, maxBatches int) error {
	if c == nil || c.pool == nil {
		return ErrAuthorizationUnavailable
	}
	if maxBatches <= 0 {
		maxBatches = 4
	}
	for i := 0; i < maxBatches; i++ {
		var processed int
		if err := c.pool.QueryRow(ctx, `SELECT c_posts.backfill_post_search_alias_documents(500)`).Scan(&processed); err != nil {
			return err
		}
		if processed <= 0 || processed < 500 {
			return nil
		}
	}
	return nil
}
