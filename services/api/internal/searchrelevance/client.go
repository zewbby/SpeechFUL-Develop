package searchrelevance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// EmbeddingClient is the only external model seam. Tests and local development
// use MockEmbeddingClient/StubEmbeddingClient; production must configure an
// explicit HTTP endpoint and API key file. No implementation logs input text.
type EmbeddingClient interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Model() string
	Dimension() int
}

var (
	ErrEmbeddingUpstream = errors.New("embedding upstream failure")
	ErrEmbeddingTimeout  = errors.New("embedding timeout")
	ErrEmbeddingInvalid  = errors.New("embedding invalid vector")
	ErrEmbeddingBudget   = errors.New("embedding budget exhausted")
	ErrEmbeddingCircuit  = errors.New("embedding circuit open")
)

// MockEmbeddingClient deterministically maps token hashes into a fixed
// dimension. It performs no network I/O and is the default local stub.
type MockEmbeddingClient struct {
	model string
	dim   int
}

func NewMockEmbeddingClient(model string, dim int) *MockEmbeddingClient {
	if model == "" {
		model = DefaultEmbeddingModel
	}
	if dim <= 0 {
		dim = DefaultEmbeddingDimension
	}
	return &MockEmbeddingClient{model: model, dim: dim}
}
func (m *MockEmbeddingClient) Model() string  { return m.model }
func (m *MockEmbeddingClient) Dimension() int { return m.dim }

func (m *MockEmbeddingClient) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = mockVector(text, m.dim)
	}
	return out, nil
}

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func mockVector(text string, dim int) []float32 {
	v := make([]float32, dim)
	tokens := tokenizeForMock(text)
	if len(tokens) == 0 {
		v[0] = 1
		return v
	}
	for _, tok := range tokens {
		sum := sha256.Sum256([]byte(tok))
		state := binary.LittleEndian.Uint64(sum[:8])
		for i := 0; i < dim; i++ {
			state = splitmix64(state)
			// Dense deterministic value in [-1, 1] per token and dimension.
			u := float64(state>>11) / float64(uint64(1)<<53)
			v[i] += float32(2*u - 1)
		}
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		v[0] = 1
		return v
	}
	inv := float32(1 / math.Sqrt(norm))
	for i := range v {
		v[i] *= inv
	}
	return v
}
func tokenizeForMock(text string) []string {
	text = strings.ToLower(text)
	var tokens []string
	var run []rune
	flush := func() {
		if len(run) > 0 {
			tokens = append(tokens, string(run))
			run = run[:0]
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			// Keep each Han character as a token so Chinese text still overlaps,
			// and group ASCII/digit runs into words.
			if r >= 0x4E00 && r <= 0x9FFF {
				flush()
				tokens = append(tokens, string(r))
			} else {
				run = append(run, r)
			}
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// StubEmbeddingClient lets tests inject exact vectors/errors/timeouts.
type StubEmbeddingClient struct {
	EmbeddingModel     string
	EmbeddingDimension int
	EmbedFunc          func(ctx context.Context, texts []string) ([][]float32, error)
	Calls              int
}

func NewStubEmbeddingClient(model string, dim int, fn func(context.Context, []string) ([][]float32, error)) *StubEmbeddingClient {
	return &StubEmbeddingClient{EmbeddingModel: model, EmbeddingDimension: dim, EmbedFunc: fn}
}
func (s *StubEmbeddingClient) Model() string  { return s.EmbeddingModel }
func (s *StubEmbeddingClient) Dimension() int { return s.EmbeddingDimension }
func (s *StubEmbeddingClient) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.Calls++
	if s.EmbedFunc == nil {
		return nil, ErrEmbeddingUpstream
	}
	return s.EmbedFunc(ctx, texts)
}

// HTTPEmbeddingClient calls an OpenAI-compatible /embeddings endpoint. The API
// key is held only in memory, never returned in errors or logs.
type HTTPEmbeddingClient struct {
	endpoint string
	model    string
	dim      int
	apiKey   string
	client   *http.Client
}

type HTTPEmbeddingConfig struct {
	Endpoint  string
	Model     string
	Dimension int
	APIKey    string
	Timeout   time.Duration
}

func NewHTTPEmbeddingClient(cfg HTTPEmbeddingConfig) (*HTTPEmbeddingClient, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"))) {
		return nil, fmt.Errorf("%w: endpoint must be https (or loopback http for local stubs)", ErrInvalidConfig)
	}
	if cfg.Model == "" {
		cfg.Model = DefaultEmbeddingModel
	}
	if cfg.Dimension <= 0 {
		cfg.Dimension = DefaultEmbeddingDimension
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 200 * time.Millisecond
	}
	if len(cfg.APIKey) > 4096 {
		return nil, fmt.Errorf("%w: api key", ErrInvalidConfig)
	}
	return &HTTPEmbeddingClient{
		endpoint: strings.TrimRight(u.String(), "/"), model: cfg.Model, dim: cfg.Dimension, apiKey: cfg.APIKey,
		client: &http.Client{Timeout: cfg.Timeout},
	}, nil
}
func (h *HTTPEmbeddingClient) Model() string  { return h.model }
func (h *HTTPEmbeddingClient) Dimension() int { return h.dim }

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     *int      `json:"index,omitempty"`
	} `json:"data"`
	Error json.RawMessage `json:"error,omitempty"`
}

func (h *HTTPEmbeddingClient) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	body, err := json.Marshal(embeddingRequest{Model: h.model, Input: texts})
	if err != nil {
		return nil, ErrEmbeddingUpstream
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, ErrEmbeddingUpstream
	}
	req.Header.Set("Content-Type", "application/json")
	if h.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.apiKey)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrEmbeddingTimeout
		}
		return nil, ErrEmbeddingUpstream
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, ErrEmbeddingUpstream
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never include the response body or request headers in the error.
		return nil, fmt.Errorf("%w: status %d", ErrEmbeddingUpstream, resp.StatusCode)
	}
	var decoded embeddingResponse
	if err = json.Unmarshal(raw, &decoded); err != nil || len(decoded.Data) != len(texts) {
		return nil, ErrEmbeddingInvalid
	}
	out := make([][]float32, len(texts))
	seen := make([]bool, len(texts))
	for i, item := range decoded.Data {
		idx := i
		if item.Index != nil {
			idx = *item.Index
		}
		if idx < 0 || idx >= len(texts) || seen[idx] {
			return nil, ErrEmbeddingInvalid
		}
		if err := ValidateVector(item.Embedding, h.dim); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEmbeddingInvalid, err)
		}
		seen[idx] = true
		out[idx] = item.Embedding
	}
	for _, ok := range seen {
		if !ok {
			return nil, ErrEmbeddingInvalid
		}
	}
	return out, nil
}

// ValidateClientBinding checks startup model/dimension compatibility.
func ValidateClientBinding(client EmbeddingClient, cfg Config) error {
	if client == nil {
		return fmt.Errorf("%w: embedding client", ErrInvalidConfig)
	}
	e := cfg.Effective()
	if client.Model() != e.EmbeddingModel || client.Dimension() != e.EmbeddingDimension {
		return fmt.Errorf("%w: embedding client model/dimension mismatch", ErrInvalidConfig)
	}
	return nil
}
