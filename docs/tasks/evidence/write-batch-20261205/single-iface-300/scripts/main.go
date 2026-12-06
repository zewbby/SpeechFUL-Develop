package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	baseURL  = "https://127.0.0.1:8443"
	caFile   = "/home/dev/hnuhole-dev/material/dev-ca.pem"
	workDir  = "/home/dev/hnuhole-loadtest"
	chanVent = "5f6f4f88-8f64-4bb2-9d34-000000000001"
	chanWarn = "5f6f4f88-8f64-4bb2-9d34-000000000002"
	chanRec  = "5f6f4f88-8f64-4bb2-9d34-000000000003"
	chanBud  = "5f6f4f88-8f64-4bb2-9d34-000000000004"
	chanEmo  = "5f6f4f88-8f64-4bb2-9d34-000000000005"
)

var channels = []string{chanVent, chanWarn, chanRec, chanBud, chanEmo}

var useHTTP2 = flag.Bool("http2", true, "attempt HTTP/2")
var debugCount atomic.Int64

type User struct {
	I          int    `json:"i"`
	AccountID  string `json:"accountId"`
	IdentityID string `json:"identityId"`
	Token      string `json:"token"`
	Username   string `json:"username"`
}

type Post struct {
	PostID     string `json:"postId"`
	ChannelID  string `json:"channelId"`
	Author     int    `json:"author"`
	IdentityID string `json:"identityId"`
}

type Comment struct {
	CommentID string `json:"commentId"`
	PostID    string `json:"postId"`
	Author    int    `json:"author"`
}

type Conversation struct {
	ID       string `json:"id"`
	A        int    `json:"a"`
	B        int    `json:"b"`
	PeerID   string `json:"peerId"`
	PeerName string `json:"peerName"`
}

type Dataset struct {
	Users         []User         `json:"users"`
	Posts         []Post         `json:"posts"`
	Comments      []Comment      `json:"comments"`
	Conversations []Conversation `json:"conversations"`
}

type client struct {
	http *http.Client
}

func localIP(i int) string {
	n := i % 1000
	return fmt.Sprintf("127.0.%d.%d", 1+n/254, 2+n%254)
}

// Each virtual user dials from one of 1000 loopback source addresses so the
// server-side per-network budgets apply per user instead of lumping every
// request under 127.0.0.1.
func newClientAt(local string) *client {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	dialer := &net.Dialer{Timeout: 10 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(local)}}
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext:         dialer.DialContext,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		MaxConnsPerHost:     0,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   *useHTTP2,
	}
	return &client{http: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

func newClient() *client { return newClientAt("127.0.0.1") }

func clientPool(n int) []*client {
	out := make([]*client, n)
	for i := range out {
		out[i] = newClientAt(localIP(i))
	}
	return out
}

type response struct {
	Status int
	Body   []byte
	Lat    time.Duration
	Proto  string
}

func (c *client) do(ctx context.Context, method, path, token string, headers map[string]string, body any) (response, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rd)
	if err != nil {
		return response{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	lat := time.Since(start)
	if err != nil {
		return response{Lat: lat}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return response{Status: resp.StatusCode, Lat: lat}, err
	}
	return response{Status: resp.StatusCode, Body: raw, Lat: lat, Proto: resp.Proto}, nil
}

func mustJSON(path string, out any) {
	raw, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		panic(err)
	}
}

func writeJSON(path string, v any) {
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		panic(err)
	}
}

func b64(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func uuid() string {
	b := randBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func commandKey() string { return b64(randBytes(16)) }

func jsonField(raw []byte, keys ...string) (string, bool) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return "", false
	}
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = mm[k]
		if !ok {
			return "", false
		}
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case float64:
		return fmt.Sprintf("%.0f", v), true
	}
	return "", false
}

// ---------- seeding ----------

func publishPost(ctx context.Context, c *client, u User, channel, title, body string) (string, error) {
	cmd := commandKey()
	req := map[string]any{
		"channelId":  channel,
		"identityId": u.IdentityID,
		"title":      title,
		"body":       body,
	}
	r, err := c.do(ctx, "PUT", "/api/v1/post-commands/"+cmd, u.Token, nil, req)
	if err != nil {
		return "", err
	}
	if r.Status != 202 {
		return "", fmt.Errorf("post command status %d: %s", r.Status, truncate(r.Body))
	}
	taskID, _ := jsonField(r.Body, "taskId")
	if taskID == "" {
		return "", fmt.Errorf("post command missing taskId: %s", truncate(r.Body))
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		rc, err := c.do(ctx, "GET", "/api/v1/me/post-tasks/"+taskID, u.Token, nil, nil)
		if err != nil {
			return "", err
		}
		if rc.Status != 200 {
			return "", fmt.Errorf("post task status %d: %s", rc.Status, truncate(rc.Body))
		}
		state, _ := jsonField(rc.Body, "task", "state")
		if state == "PUBLISHED" {
			postID, _ := jsonField(rc.Body, "task", "postId")
			if postID == "" {
				return "", fmt.Errorf("published task missing postId: %s", truncate(rc.Body))
			}
			return postID, nil
		}
		if state == "FAILED" || state == "CANCELLED" {
			return "", fmt.Errorf("post task terminal %s: %s", state, truncate(rc.Body))
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", fmt.Errorf("post task timeout %s", taskID)
}

func publishComment(ctx context.Context, c *client, u User, postID, body string) (string, error) {
	cmd := commandKey()
	taskID := uuid()
	req := map[string]any{
		"operation":       "CREATE",
		"taskId":          taskID,
		"identityId":      u.IdentityID,
		"postId":          postID,
		"rootCommentId":   nil,
		"targetCommentId": nil,
		"body":            body,
		"image":           nil,
	}
	r, err := c.do(ctx, "PUT", "/api/v1/comment-commands/"+cmd, u.Token, nil, req)
	if err != nil {
		return "", err
	}
	if r.Status != 202 {
		return "", fmt.Errorf("comment command status %d: %s", r.Status, truncate(r.Body))
	}
	state, _ := jsonField(r.Body, "state")
	if state != "ACCEPTED" {
		return "", fmt.Errorf("comment receipt %s: %s", state, truncate(r.Body))
	}
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		rc, err := c.do(ctx, "GET", "/api/v1/me/comment-tasks/"+taskID, u.Token, nil, nil)
		if err != nil {
			return "", err
		}
		if rc.Status != 200 {
			return "", fmt.Errorf("comment task status %d: %s", rc.Status, truncate(rc.Body))
		}
		state, _ := jsonField(rc.Body, "state")
		if state == "PUBLISHED" {
			id, _ := jsonField(rc.Body, "publishedCommentId")
			if id == "" {
				return "", fmt.Errorf("published comment missing id: %s", truncate(rc.Body))
			}
			return id, nil
		}
		if state == "FAILED" || state == "ABANDONED" {
			return "", fmt.Errorf("comment task terminal %s: %s", state, truncate(rc.Body))
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", fmt.Errorf("comment task timeout %s", taskID)
}

func seedPosts(ctx context.Context, clients []*client, users []User, perAuthor int) []Post {
	type result struct {
		p   Post
		err error
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	out := make(chan result, len(users)*perAuthor)
	for i := range users {
		for n := 0; n < perAuthor; n++ {
			wg.Add(1)
			go func(i, n int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ch := channels[(i+n)%len(channels)]
				title := fmt.Sprintf("压测帖子 %04d-%d", i+1, n+1)
				body := fmt.Sprintf("这是第 %d 位合成用户的第 %d 篇压测正文，用于 feed、详情和评论读取负载。", i+1, n+1)
				id, err := publishPost(ctx, clients[i], users[i], ch, title, body)
				out <- result{Post{PostID: id, ChannelID: ch, Author: i, IdentityID: users[i].IdentityID}, err}
			}(i, n)
		}
	}
	go func() { wg.Wait(); close(out) }()
	var posts []Post
	fail := 0
	for r := range out {
		if r.err != nil {
			fail++
			fmt.Fprintf(os.Stderr, "seed post: %v\n", r.err)
			continue
		}
		posts = append(posts, r.p)
	}
	fmt.Printf("seed posts: ok=%d fail=%d\n", len(posts), fail)
	return posts
}

func seedComments(ctx context.Context, clients []*client, users []User, posts []Post, perPost int) []Comment {
	type result struct {
		cm  Comment
		err error
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	out := make(chan result, len(posts)*perPost)
	for pi := range posts {
		for n := 0; n < perPost; n++ {
			wg.Add(1)
			go func(pi, n int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ui := (pi*7 + n*13 + 1) % len(users)
				body := fmt.Sprintf("压测评论 %d-%d：这是用于评论列表与计数投影的合成内容。", pi+1, n+1)
				id, err := publishComment(ctx, clients[ui], users[ui], posts[pi].PostID, body)
				out <- result{Comment{CommentID: id, PostID: posts[pi].PostID, Author: ui}, err}
			}(pi, n)
		}
	}
	go func() { wg.Wait(); close(out) }()
	var comments []Comment
	fail := 0
	for r := range out {
		if r.err != nil {
			fail++
			fmt.Fprintf(os.Stderr, "seed comment: %v\n", r.err)
			continue
		}
		comments = append(comments, r.cm)
	}
	fmt.Printf("seed comments: ok=%d fail=%d\n", len(comments), fail)
	return comments
}

func sendDM(ctx context.Context, c *client, u User, peerID, conversationID, sourcePostID, text string) (string, error) {
	cmd := uuid()
	req := map[string]any{
		"identityId":      u.IdentityID,
		"peerId":          peerID,
		"conversationId":  conversationID,
		"sourcePostId":    sourcePostID,
		"sourceCommentId": "",
		"text":            text,
		"attempt":         1,
	}
	r, err := c.do(ctx, "PUT", "/api/v1/dm/commands/"+cmd, u.Token, nil, req)
	if err != nil {
		return "", err
	}
	if r.Status != 200 {
		return "", fmt.Errorf("dm status %d: %s", r.Status, truncate(r.Body))
	}
	state, _ := jsonField(r.Body, "state")
	if state != "SENT" {
		return "", fmt.Errorf("dm receipt %s: %s", state, truncate(r.Body))
	}
	cid, _ := jsonField(r.Body, "conversationId")
	return cid, nil
}

func seedDM(ctx context.Context, clients []*client, users []User, posts []Post, shift int) []Conversation {
	byAuthor := map[int]string{}
	for _, p := range posts {
		if _, ok := byAuthor[p.Author]; !ok {
			byAuthor[p.Author] = p.PostID
		}
	}
	var convs []Conversation
	pairs := len(users) / 2
	if shift > 0 {
		pairs = len(users) - shift
		if pairs > len(users)/2 {
			pairs = len(users) / 2
		}
	}
	for k := 0; k < pairs; k++ {
		a, b := k*2, k*2+1
		if shift > 0 {
			a, b = k, k+shift
		}
		postB, ok := byAuthor[b]
		if !ok {
			fmt.Fprintf(os.Stderr, "seed dm: no post for user %d\n", b+1)
			continue
		}
		cid, err := sendDM(ctx, clients[a], users[a], users[b].IdentityID, "", postB, fmt.Sprintf("压测私信 %d：首次联系。", k+1))
		if err != nil {
			fmt.Fprintf(os.Stderr, "seed dm first: %v\n", err)
			continue
		}
		if _, err := sendDM(ctx, clients[b], users[b], users[a].IdentityID, cid, "", fmt.Sprintf("压测私信 %d：回复。", k+1)); err != nil {
			fmt.Fprintf(os.Stderr, "seed dm reply: %v\n", err)
		}
		convs = append(convs, Conversation{ID: cid, A: a, B: b, PeerID: users[b].IdentityID})
		if (k+1)%20 == 0 {
			fmt.Printf("seed dm: %d/%d\n", k+1, pairs)
		}
	}
	fmt.Printf("seed dm: ok=%d\n", len(convs))
	return convs
}

// ---------- load ----------

type histogram struct {
	mu      sync.Mutex
	samples []float64 // milliseconds
}

func (h *histogram) add(d time.Duration) {
	h.mu.Lock()
	h.samples = append(h.samples, float64(d)/float64(time.Millisecond))
	h.mu.Unlock()
}

func (h *histogram) stats() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.samples) == 0 {
		return map[string]any{"count": 0}
	}
	s := append([]float64(nil), h.samples...)
	sort.Float64s(s)
	q := func(p float64) float64 {
		if len(s) == 1 {
			return s[0]
		}
		idx := p * float64(len(s)-1)
		lo := int(math.Floor(idx))
		hi := int(math.Ceil(idx))
		if lo == hi {
			return s[lo]
		}
		return s[lo] + (s[hi]-s[lo])*(idx-float64(lo))
	}
	sum := 0.0
	for _, v := range s {
		sum += v
	}
	return map[string]any{
		"count": len(s),
		"mean":  round2(sum / float64(len(s))),
		"p50":   round2(q(0.50)),
		"p75":   round2(q(0.75)),
		"p90":   round2(q(0.90)),
		"p95":   round2(q(0.95)),
		"p99":   round2(q(0.99)),
		"p999":  round2(q(0.999)),
		"max":   round2(s[len(s)-1]),
	}
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

type opStat struct {
	count   atomic.Int64
	errs    atomic.Int64
	status  sync.Map // int -> *atomic.Int64
	lat     histogram
	bytes   atomic.Int64
}

func (o *opStat) record(status int, lat time.Duration, n int, err bool) {
	o.count.Add(1)
	o.bytes.Add(int64(n))
	o.lat.add(lat)
	if err {
		o.errs.Add(1)
	}
	v, _ := o.status.LoadOrStore(status, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// pacer spaces request starts globally at a fixed rate. When the worker pool
// cannot keep up, schedule slots collapse back to "now" instead of accumulating
// a burst budget, so the achieved rate reflects real capacity.
type pacer struct {
	mu       sync.Mutex
	next     time.Time
	interval time.Duration
}

func newPacer(rps float64) *pacer {
	return &pacer{next: time.Now(), interval: time.Duration(float64(time.Second) / rps)}
}

func (p *pacer) wait(ctx context.Context) bool {
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	at := p.next
	p.next = at.Add(p.interval)
	p.mu.Unlock()
	d := time.Until(at)
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type limiter struct {
	mu       sync.Mutex
	tokens   float64
	rate     float64
	capacity float64
	last     time.Time
}

func newLimiter(ratePerSec, burst float64) *limiter {
	return &limiter{tokens: burst, rate: ratePerSec, capacity: burst, last: time.Now()}
}

func (l *limiter) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.rate
	l.last = now
	if l.tokens > l.capacity {
		l.tokens = l.capacity
	}
	if l.tokens >= 1 {
		l.tokens--
		return true
	}
	return false
}

type runner struct {
	clients []*client
	users   []User
	posts   []Post
	convs   []Conversation
	convMap map[int][]Conversation
	own     map[int][]string

	commentLimit *limiter
	postLimit    *limiter
	stats        map[string]*opStat
	statsMu      sync.Mutex

	ops         string
	detailShare int
	pacer       *pacer

	started time.Time
}

func (r *runner) stat(name string) *opStat {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	s := r.stats[name]
	if s == nil {
		s = &opStat{}
		r.stats[name] = s
	}
	return s
}

func (r *runner) request(c *client, ctx context.Context, name, method, path, token string, headers map[string]string, body any, okStatus ...int) (response, bool) {
	resp, err := c.do(ctx, method, path, token, headers, body)
	st := r.stat(name)
	ok := err == nil
	if err != nil {
		if n := debugCount.Add(1); n <= 12 {
			fmt.Fprintf(os.Stderr, "%s transport error: %v\n", name, err)
		}
		st.record(0, resp.Lat, 0, true)
		return resp, false
	}
	statusOK := false
	for _, s := range okStatus {
		if resp.Status == s {
			statusOK = true
			break
		}
	}
	if !statusOK {
		ok = false
	}
	st.record(resp.Status, resp.Lat, len(resp.Body), !ok)
	return resp, ok
}

func (r *runner) userLoop(ctx context.Context, idx int, rnd uint64, deadline time.Time) {
	u := r.users[idx]
	c := r.clients[idx]
	convs := r.convMap[idx]
	seq := uint64(0)
	for ctx.Err() == nil {
		if !time.Now().Before(deadline) {
			return
		}
		if r.pacer != nil && !r.pacer.wait(ctx) {
			return
		}
		seq++
		sel := (rnd + seq*2654435761) % 100
		var maxPost int
		if len(r.posts) > 0 {
			maxPost = len(r.posts)
		}
		switch {
		case r.ops == "reads" && int(sel) < r.detailShare: // read-only: post detail
			if maxPost == 0 {
				break
			}
			r.request(c, ctx, "post_detail", "GET", "/api/v1/posts/"+r.posts[int((rnd+seq*31)%uint64(maxPost))].PostID, u.Token, nil, nil, 200)
		case r.ops == "reads": // read-only: comment list (fresh view)
			if maxPost == 0 {
				break
			}
			p := r.posts[int((rnd+seq*17)%uint64(maxPost))]
			h := map[string]string{"X-Comment-Snapshot-Request": b64(randBytes(16))}
			r.request(c, ctx, "comments_list", "GET", "/api/v1/posts/"+p.PostID+"/comments?limit=20&sort=recent", u.Token, h, nil, 200)
		case r.ops == "post": // write-only: post publish 100%
			r.publishPostOp(c, ctx, u, idx, seq, rnd)
		case r.ops == "comment": // write-only: comment publish 100%
			if maxPost == 0 {
				break
			}
			r.publishCommentOp(c, ctx, u, idx, seq, r.posts[int((rnd+seq*7)%uint64(maxPost))].PostID)
		case r.ops == "dm": // write-only: dm send 100%
			if len(convs) == 0 {
				break
			}
			r.sendDMOp(c, ctx, u, idx, seq, rnd, convs)
		case r.ops == "writes": // write-only: 14% post, 29% comment, 57% DM
			switch {
			case int(sel) < 14:
				r.publishPostOp(c, ctx, u, idx, seq, rnd)
			case int(sel) < 43:
				if maxPost == 0 {
					break
				}
				r.publishCommentOp(c, ctx, u, idx, seq, r.posts[int((rnd+seq*7)%uint64(maxPost))].PostID)
			default:
				if len(convs) == 0 {
					break
				}
				r.sendDMOp(c, ctx, u, idx, seq, rnd, convs)
			}
		case sel < 34: // feed browsing
			r.request(c, ctx, "feed", "GET", "/api/v1/feed?limit=10", u.Token, map[string]string{"X-Post-Preview": "thumbnail-v1"}, nil, 200)
		case sel < 60: // post detail
			if maxPost == 0 {
				break
			}
			r.request(c, ctx, "post_detail", "GET", "/api/v1/posts/"+r.posts[int((rnd+seq*31)%uint64(maxPost))].PostID, u.Token, nil, nil, 200)
		case sel < 86: // comment list (fresh view)
			if maxPost == 0 {
				break
			}
			p := r.posts[int((rnd+seq*17)%uint64(maxPost))]
			h := map[string]string{"X-Comment-Snapshot-Request": b64(randBytes(16))}
			r.request(c, ctx, "comments_list", "GET", "/api/v1/posts/"+p.PostID+"/comments?limit=20&sort=recent", u.Token, h, nil, 200)
		case sel < 93: // DM conversation list
			path := "/api/v1/dm/chat/conversations?identityId=" + u.IdentityID
			r.request(c, ctx, "dm_list", "GET", path, u.Token, map[string]string{"X-DM-Post-Cards": "v1"}, nil, 200)
		case sel < 97: // DM send
			if len(convs) == 0 {
				break
			}
			r.sendDMOp(c, ctx, u, idx, seq, rnd, convs)
		case sel < 99: // comment publish
			if maxPost == 0 || !r.commentLimit.allow() {
				break
			}
			r.publishCommentOp(c, ctx, u, idx, seq, r.posts[int((rnd+seq*7)%uint64(maxPost))].PostID)
		default: // post publish
			if !r.postLimit.allow() {
				break
			}
			r.publishPostOp(c, ctx, u, idx, seq, rnd)
		}
		if r.pacer != nil {
			continue
		}
		// think time 250-500ms
		th := 250 + int((rnd+seq*13)%250)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(th) * time.Millisecond):
		}
	}
}

func (r *runner) publishPostOp(c *client, ctx context.Context, u User, idx int, seq, rnd uint64) {
	cmd := commandKey()
	body := map[string]any{
		"channelId":  channels[int((rnd+seq)%uint64(len(channels)))],
		"identityId": u.IdentityID,
		"title":      fmt.Sprintf("压测即时帖 %d-%d", idx, seq),
		"body":       "压测期间发布的即时正文，用于写路径与发布队列观测。",
	}
	resp, ok := r.request(c, ctx, "post_publish", "PUT", "/api/v1/post-commands/"+cmd, u.Token, nil, body, 202)
	if ok {
		if st, _ := jsonField(resp.Body, "state"); st != "ACCEPTED" {
			if debugCount.Add(1) <= 3 {
				fmt.Fprintf(os.Stderr, "post receipt state=%q body=%s\n", st, truncate(resp.Body))
			}
			r.stat("post_publish").errs.Add(1)
		}
	}
}

func (r *runner) publishCommentOp(c *client, ctx context.Context, u User, idx int, seq uint64, postID string) {
	taskID := uuid()
	cmd := commandKey()
	body := map[string]any{
		"operation":       "CREATE",
		"taskId":          taskID,
		"identityId":      u.IdentityID,
		"postId":          postID,
		"rootCommentId":   nil,
		"targetCommentId": nil,
		"body":            fmt.Sprintf("压测发布评论 %d-%d", idx, seq),
		"image":           nil,
	}
	resp, ok := r.request(c, ctx, "comment_publish", "PUT", "/api/v1/comment-commands/"+cmd, u.Token, nil, body, 202)
	if ok {
		if st, _ := jsonField(resp.Body, "state"); st != "ACCEPTED" {
			if debugCount.Add(1) <= 3 {
				fmt.Fprintf(os.Stderr, "comment receipt state=%q body=%s\n", st, truncate(resp.Body))
			}
			r.stat("comment_publish").errs.Add(1)
		}
	}
}

func (r *runner) sendDMOp(c *client, ctx context.Context, u User, idx int, seq, rnd uint64, convs []Conversation) {
	cv := convs[int((rnd+seq)%uint64(len(convs)))]
	peer := cv.PeerID
	if idx == cv.A {
		peer = r.users[cv.B].IdentityID
	} else {
		peer = r.users[cv.A].IdentityID
	}
	body := map[string]any{
		"identityId":      u.IdentityID,
		"peerId":          peer,
		"conversationId":  cv.ID,
		"sourcePostId":    "",
		"sourceCommentId": "",
		"text":            fmt.Sprintf("压测消息 %d-%d", idx, seq),
		"attempt":         1,
	}
	r.request(c, ctx, "dm_send", "PUT", "/api/v1/dm/commands/"+uuid(), u.Token, nil, body, 200)
}

func truncate(b []byte) string {
	if len(b) > 300 {
		return string(b[:300])
	}
	return string(b)
}

func probe(ctx context.Context, u User, local string) {
	c := newClientAt(local)
	for i := 0; i < 20; i++ {
		r, err := c.do(ctx, "GET", "/api/v1/feed?limit=10", u.Token, map[string]string{"X-Post-Preview": "thumbnail-v1"}, nil)
		fmt.Printf("%02d status=%d proto=%s lat=%s bytes=%d err=%v\n", i, r.Status, r.Proto, r.Lat.Round(time.Millisecond), len(r.Body), err)
	}
}

func main() {
	mode := flag.String("mode", "", "seed-posts|seed-comments|seed-dm|load")
	duration := flag.Int("duration", 240, "load duration seconds")
	warmup := flag.Int("warmup", 20, "warmup seconds")
	concurrency := flag.Int("concurrency", 200, "concurrent users")
	perAuthor := flag.Int("per-author", 1, "posts per user while seeding")
	perPost := flag.Int("per-post", 3, "comments per post while seeding")
	targetRPS := flag.Float64("target-rps", 0, "fixed global request rate per second (0 = closed loop with think time)")
	ops := flag.String("ops", "mixed", "load mix: mixed|reads|writes|post|comment|dm")
	detailShare := flag.Int("detail-share", 50, "post detail share percent in reads mode")
	dmShift := flag.Int("dm-shift", 0, "seed-dm pairs user i with i+shift instead of consecutive pairs")
	flag.Parse()
	ctx := context.Background()

	dsPath := workDir + "/dataset.json"
	var ds Dataset
	usersPath := workDir + "/users.json"

	switch *mode {
	case "seed-posts":
		mustJSON(usersPath, &ds.Users)
		posts := seedPosts(ctx, clientPool(len(ds.Users)), ds.Users, *perAuthor)
		ds.Posts = posts
		writeJSON(dsPath, ds)
	case "seed-comments":
		mustJSON(dsPath, &ds)
		ds.Comments = seedComments(ctx, clientPool(len(ds.Users)), ds.Users, ds.Posts, *perPost)
		writeJSON(dsPath, ds)
	case "seed-dm":
		mustJSON(dsPath, &ds)
		ds.Conversations = seedDM(ctx, clientPool(len(ds.Users)), ds.Users, ds.Posts, *dmShift)
		writeJSON(dsPath, ds)
	case "probe":
		mustJSON(dsPath, &ds)
		probe(ctx, ds.Users[0], localIP(0))
	case "load":
		mustJSON(dsPath, &ds)
		runLoad(&ds, *concurrency, *duration, *warmup, *targetRPS, *ops, *detailShare)
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
}

func runLoad(ds *Dataset, concurrency, duration, warmup int, targetRPS float64, ops string, detailShare int) {
	if concurrency < 1 {
		concurrency = 1
	}
	if len(ds.Users) == 0 {
		fmt.Fprintln(os.Stderr, "dataset has no users")
		os.Exit(2)
	}
	if detailShare < 0 {
		detailShare = 0
	}
	if detailShare > 100 {
		detailShare = 100
	}
	mix := "feed 34%, post detail 26%, comment list 26%, dm list 7%, dm send 4%, comment publish 2% (5/s cap), post publish 1% (2/s cap)"
	if ops == "reads" {
		mix = "post detail " + fmt.Sprint(detailShare) + "%, comment list " + fmt.Sprint(100-detailShare) + "% (read-only)"
	}
	if ops == "writes" {
		mix = "post publish 14%, comment publish 29%, dm send 57% (write-only)"
	}
	if ops == "post" {
		mix = "post publish 100% (write-only)"
	}
	if ops == "comment" {
		mix = "comment publish 100% (write-only)"
	}
	if ops == "dm" {
		mix = "dm send 100% (write-only)"
	}
	users := make([]User, concurrency)
	for i := range users {
		users[i] = ds.Users[i%len(ds.Users)]
	}
	r := &runner{
		clients:      clientPool(concurrency),
		users:        users,
		posts:        ds.Posts,
		convs:        ds.Conversations,
		convMap:      map[int][]Conversation{},
		own:          map[int][]string{},
		commentLimit: newLimiter(5, 5),
		postLimit:    newLimiter(2, 2),
		stats:        map[string]*opStat{},
		ops:          ops,
		detailShare:  detailShare,
	}
	if targetRPS > 0 {
		r.pacer = newPacer(targetRPS)
	}
	for _, cv := range ds.Conversations {
		r.convMap[cv.A] = append(r.convMap[cv.A], cv)
		r.convMap[cv.B] = append(r.convMap[cv.B], cv)
	}
	for _, p := range ds.Posts {
		r.own[p.Author] = append(r.own[p.Author], p.PostID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(warmup+duration+30)*time.Second)
	defer cancel()

	fmt.Printf("load start users=%d duration=%ds warmup=%ds posts=%d comments=%d conversations=%d\n",
		concurrency, duration, warmup, len(ds.Posts), len(ds.Comments), len(ds.Conversations))

	// warmup
	warmDeadline := time.Now().Add(time.Duration(warmup) * time.Second)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r.userLoop(ctx, i, uint64(i*104729+7), warmDeadline)
		}(i)
	}
	wg.Wait()
	warmStats := snapshotStats(r)
	r.statsMu.Lock()
	r.stats = map[string]*opStat{}
	r.statsMu.Unlock()
	fmt.Println("warmup complete")

	// measured: stop launching new iterations at the deadline, let in-flight
	// requests finish so window-boundary cancellations are not counted as errors.
	start := time.Now()
	measuredDeadline := start.Add(time.Duration(duration) * time.Second)
	var cwg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		cwg.Add(1)
		go func(i int) {
			defer cwg.Done()
			r.userLoop(ctx, i, uint64(i*104729+7), measuredDeadline)
		}(i)
	}
	cwg.Wait()
	elapsed := time.Since(start)
	measuredEnd := time.Now()
	measured := snapshotStats(r)
	var measuredRequests int64
	if t, ok := measured["_total"].(map[string]any); ok {
		measuredRequests, _ = t["requests"].(int64)
	}
	achievedRPS := 0.0
	if elapsed > 0 {
		achievedRPS = round2(float64(measuredRequests) / elapsed.Seconds())
	}

	report := map[string]any{
		"profile": map[string]any{
			"target":          "local isolated C/V stack (WSL2, PostgreSQL 16.15)",
			"baseURL":         baseURL,
			"concurrency":     concurrency,
			"durationSeconds": duration,
			"warmupSeconds":   warmup,
			"targetRPS":       targetRPS,
			"ops":             ops,
			"posts":           len(ds.Posts),
			"comments":        len(ds.Comments),
			"conversations":   len(ds.Conversations),
			"mix":             mix,
		},
		"achievedRPS":           achievedRPS,
		"measuredStart":         start.UTC().Format(time.RFC3339Nano),
		"measuredEnd":           measuredEnd.UTC().Format(time.RFC3339Nano),
		"measuredWindowSeconds": round2(elapsed.Seconds()),
		"warmup":                warmStats,
		"measured":              measured,
	}
	raw, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(raw))
	os.WriteFile(workDir+"/load-report.json", raw, 0o600)
}

func snapshotStats(r *runner) map[string]any {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	out := map[string]any{}
	var total, errs int64
	for name, s := range r.stats {
		m := s.lat.stats()
		m["errors"] = s.errs.Load()
		m["bytes"] = s.bytes.Load()
		statuses := map[string]int64{}
		s.status.Range(func(k, v any) bool {
			statuses[fmt.Sprintf("%d", k.(int))] = v.(*atomic.Int64).Load()
			return true
		})
		m["status"] = statuses
		out[name] = m
		total += s.count.Load()
		errs += s.errs.Load()
	}
	out["_total"] = map[string]any{
		"requests": total,
		"errors":   errs,
		"errorRate": func() float64 {
			if total == 0 {
				return 0
			}
			return round2(float64(errs) * 10000 / float64(total) / 100)
		}(),
	}
	return out
}

var _ = hex.EncodeToString
var _ = sha256.Sum256
var _ = strings.TrimSpace
