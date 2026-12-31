// Package authprivacyhttp contains isolated V/C HTTP boundaries. Its public and
// internal handlers are separate and share the C/V development runtime boundary.
package authprivacyhttp

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authcaptcha"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy/protocol"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
)

type EligibilityBackend interface {
	RequestOTP(context.Context, authprivacy.OTPRequest) (authprivacy.OTPRequestResult, error)
	GetOTPRequestResult(context.Context, [32]byte, [16]byte) (authprivacy.OTPRequestResult, error)
	ConfirmOTP(context.Context, authprivacy.ConfirmOTPRequest) (authprivacy.ConfirmationResult, error)
	GetOTPConfirmationResult(context.Context, [32]byte, [32]byte, [16]byte) (authprivacy.ConfirmationResult, error)
}

type ReceiptProcessor interface {
	ProcessReceipt(context.Context, string, protocol.Purpose) error
}

type CommunityBackend interface {
	ValidateSignupTicket(context.Context, string) (authprivacy.AuthorizationDecision, error)
	CreateSignupIntent(context.Context, string, string, authprivacy.PasswordMaterial, [16]byte, uint64) (authprivacy.SignupIntent, error)
	CommitSignup(context.Context, authprivacy.SignupRequest) (authprivacy.SignupResult, error)
	RetireUnusedSlot(context.Context, string) (authprivacy.RetirementReply, error)
}

type SessionBackend interface {
	CreateSession(context.Context, authprivacy.SessionCreateRequest, authprivacy.PasswordVerifier) (authprivacy.SessionCreateResult, error)
	GetCurrentSession(context.Context, [32]byte) (authprivacy.SessionView, error)
	RenewCurrentSession(context.Context, [32]byte) (time.Time, error)
	GetDevices(context.Context, [32]byte) (authprivacy.SessionView, error)
	RevokeSession(context.Context, [32]byte) error
}

type RecoveryBackend interface {
	CreateRecoveryCodeResetIntent(context.Context, string) (authprivacy.PasswordResetIntent, error)
	CommitPasswordReset(context.Context, authprivacy.PasswordResetRequest, authprivacy.PasswordProcessor) error
	GetPasswordResetResult(context.Context, [32]byte, [32]byte) (string, error)
}

type ClosureBackend interface {
	RequestAccountClosure(context.Context, authprivacy.ClosureRequest, authprivacy.PasswordVerifier) (authprivacy.ClosureAccepted, error)
	GetAccountClosureStatus(context.Context, [32]byte, [32]byte) (authprivacy.ClosureStatus, error)
}

type PasswordPreparer interface {
	PreparePassword(context.Context, string, string) (authprivacy.PasswordMaterial, error)
	authprivacy.PasswordVerifier
}

type Endpoints struct {
	Public   http.Handler
	Internal http.Handler
}

type VerifierOptions struct {
	Captcha        *authcaptcha.Service
	Shared         *SharedLimits
	Eligibility    EligibilityBackend
	Receipts       ReceiptProcessor
	InternalPeer   PeerIdentity
	AllowedOrigins []string
	Limits         NetworkLimits
}

type ChannelBackend interface {
	ListAuthorizedChannels(context.Context, [32]byte) (authprivacy.ChannelDirectory, error)
}

type CommunityOptions struct {
	Recommendations RecommendationBackend
	// PublicOrigin is the configured C HTTPS origin, never a request Host header.
	// Empty keeps link generation/resolution disabled for older embedders.
	PublicOrigin     string
	Shared           *SharedLimits
	AdminDirectory   string
	ModerationAccess ModerationAccessBackend
	Posts            PostBackend
	Channels         ChannelBackend
	Identities       IdentityBackend
	Backend          CommunityBackend
	Sessions         SessionBackend
	Recovery         RecoveryBackend
	Closures         ClosureBackend
	Credentials      authprivacy.CredentialBackend
	Passwords        PasswordPreparer
	InternalPeer     PeerIdentity
	AllowedOrigins   []string
	Limits           NetworkLimits
	Comments         CommentBackend
}

type errorBody struct {
	Error     publicError `json:"error"`
	RequestID string      `json:"requestId"`
}
type publicError struct {
	Code    string        `json:"code"`
	Message string        `json:"message"`
	Details *errorDetails `json:"details,omitempty"`
}
type errorDetails struct {
	RetryAfterSeconds int `json:"retryAfterSeconds"`
}
type boundary struct {
	captcha        *authcaptcha.Service
	postLinkOrigin string
	shared         *SharedLimits
	service        Service
	peer           PeerIdentity
	origins        map[string]bool
	limits         *networkLimiter
}

func NewVerifierEndpoints(options VerifierOptions) (*Endpoints, error) {
	if options.Eligibility == nil || options.Receipts == nil || options.InternalPeer.Service != CommunityService {
		return nil, errors.New("invalid verifier HTTP dependencies")
	}
	b, err := newBoundary(VerifierService, options.InternalPeer, options.AllowedOrigins, options.Limits)
	if err != nil {
		return nil, err
	}
	b.shared = options.Shared
	b.captcha = options.Captcha
	return &Endpoints{
		Public:   b.wrap(false, func(w http.ResponseWriter, r *http.Request) { b.verifierPublic(w, r, options.Eligibility) }),
		Internal: b.wrap(true, func(w http.ResponseWriter, r *http.Request) { b.verifierInternal(w, r, options.Receipts) }),
	}, nil
}

func NewCommunityEndpoints(options CommunityOptions) (*Endpoints, error) {
	if options.Backend == nil || options.Passwords == nil || options.InternalPeer.Service != VerifierService {
		return nil, errors.New("invalid community HTTP dependencies")
	}
	b, err := newBoundary(CommunityService, options.InternalPeer, options.AllowedOrigins, options.Limits)
	if err != nil {
		return nil, err
	}
	b.shared = options.Shared
	if options.PublicOrigin != "" {
		origin, err := fixedOrigin(options.PublicOrigin)
		if err != nil {
			return nil, err
		}
		b.postLinkOrigin = strings.TrimSuffix(origin.String(), "/")
	}
	if options.Channels == nil {
		options.Channels, _ = options.Backend.(ChannelBackend)
	}
	if options.Posts == nil {
		options.Posts, _ = options.Backend.(PostBackend)
	}
	if options.Recommendations == nil {
		options.Recommendations, _ = options.Backend.(RecommendationBackend)
	}
	if options.Comments == nil {
		options.Comments, _ = options.Backend.(CommentBackend)
	}
	if options.Identities == nil {
		options.Identities, _ = options.Backend.(IdentityBackend)
	}
	if options.Sessions == nil {
		options.Sessions, _ = options.Backend.(SessionBackend)
	}
	if options.ModerationAccess == nil {
		options.ModerationAccess, _ = options.Backend.(ModerationAccessBackend)
	}
	if options.Recovery == nil {
		options.Recovery, _ = options.Backend.(RecoveryBackend)
	}
	if options.Closures == nil {
		options.Closures, _ = options.Backend.(ClosureBackend)
	}
	if options.Credentials == nil {
		options.Credentials, _ = options.Backend.(authprivacy.CredentialBackend)
	}
	foreground, _ := options.Posts.(rankingForeground)
	return &Endpoints{
		Public: b.wrap(false, func(w http.ResponseWriter, r *http.Request) {
			if isRecommendationPath(r.URL.Path) {
				b.communityRecommendations(w, r, options.Recommendations)
				return
			}
			if isPostShareLanding(r.URL.Path) {
				b.servePostShareLanding(w, r)
				return
			}
			if foreground != nil && isPostPath(r.URL.Path) {
				if finish := foreground.BeginRankingForeground(); finish != nil {
					defer finish()
				}
			}
			if isInboxPath(r.URL.Path) {
				backend, _ := options.Backend.(InboxBackend)
				b.communityInbox(w, r, backend)
				return
			}
			if isCommentPath(r.URL.Path) {
				b.communityCommentsPublic(w, r, options.Comments)
				return
			}
			if isAdminPath(r.URL.Path) {
				serveModerationUI(w, r, options.AdminDirectory)
				return
			}
			if r.URL.Path == "/api/v1/moderation-access/sessions" || r.URL.Path == "/api/v1/moderation-access/session-revocations" {
				if enabled, ok := options.Backend.(interface{ ModerationEnabled() bool }); ok && !enabled.ModerationEnabled() {
					b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
					return
				}
				b.communityModerationAccessPublic(w, r, options.ModerationAccess, options.Passwords)
				return
			}
			if isSearchAdminPath(r.URL.Path) {
				if enabled, ok := options.Backend.(interface{ ModerationEnabled() bool }); ok && !enabled.ModerationEnabled() {
					b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
					return
				}
				b.communitySearchAdmin(w, r, options.Backend)
				return
			}
			if isModerationPath(r.URL.Path) {
				if enabled, ok := options.Backend.(interface{ ModerationEnabled() bool }); ok && !enabled.ModerationEnabled() {
					b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
					return
				}
				backend, _ := options.Backend.(ModerationBackend)
				b.communityModeration(w, r, backend)
				return
			}
			if isDMPath(r.URL.Path) {
				backend, _ := options.Backend.(DirectMessageBackend)
				b.communityDM(w, r, backend)
				return
			}
			if isPostPath(r.URL.Path) {
				b.communityPostsPublic(w, r, options.Posts)
				return
			}
			if isIdentityAvatarPath(r.URL.Path) {
				backend, _ := options.Backend.(IdentityAvatarBackend)
				b.communityIdentityAvatar(w, r, backend)
				return
			}
			if isIdentityPath(r.URL.Path) {
				b.communityIdentitiesPublic(w, r, options.Identities)
				return
			}
			if r.URL.Path == "/api/v1/channels" {
				b.communityChannelsPublic(w, r, options.Channels)
				return
			}
			b.communityPublic(w, r, options.Backend, options.Sessions, options.Recovery, options.Closures, options.Credentials, options.Passwords)
		}),
		Internal: b.wrap(true, func(w http.ResponseWriter, r *http.Request) { b.communityInternal(w, r, options.Backend) }),
	}, nil
}

func newBoundary(service Service, identity PeerIdentity, origins []string, limits NetworkLimits) (*boundary, error) {
	peer, err := copyIdentity(identity)
	if err != nil {
		return nil, err
	}
	limiter, err := newNetworkLimiter(limits, service)
	if err != nil {
		return nil, err
	}
	if len(origins) > 32 {
		return nil, errors.New("too many client origins")
	}
	allowed := make(map[string]bool, len(origins))
	for _, raw := range origins {
		origin, err := fixedOrigin(raw)
		if err != nil {
			return nil, err
		}
		allowed[strings.TrimSuffix(origin.String(), "/")] = true
		// Browsers serialize the default HTTPS port without :443. Runtime
		// configuration keeps an explicit listener port; recognize its same
		// authority without broadening the host, scheme or non-default port.
		if origin.Port() == "443" {
			origin.Host = strings.TrimSuffix(origin.Host, ":443")
			allowed[strings.TrimSuffix(origin.String(), "/")] = true
		}
	}
	return &boundary{service: service, peer: peer, origins: allowed, limits: limiter}, nil
}

func (b *boundary) wrap(internal bool, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if b.service == CommunityService && r.URL.Path == "/api/v1/feed/hot" {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if b.service == CommunityService && r.URL.Path == postSearchPath {
			w.Header().Set("X-Search-Mode", "lexical_only")
		}
		var requestID [16]byte
		if _, err := rand.Read(requestID[:]); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Request-ID", protocol.EncodeCanonicalBase64url(requestID[:]))
		r = r.Clone(r.Context())
		r.Header = r.Header.Clone()
		for name := range r.Header {
			if strings.EqualFold(name, "X-Request-ID") || strings.EqualFold(name, "X-Correlation-ID") || strings.EqualFold(name, "X-Client-ID") || strings.EqualFold(name, "traceparent") || strings.EqualFold(name, "tracestate") || strings.EqualFold(name, "baggage") {
				delete(r.Header, name)
			}
		}
		if hasHeader(r.Header, "Signup-Intent-ID") &&
			(internal || b.service != CommunityService || r.URL.Path != "/api/v1/auth/registration-result") {
			b.bad(w, errMalformed)
			return
		}
		if internal {
			if r.TLS == nil || !r.TLS.HandshakeComplete || b.peer.verify(*r.TLS, x509.ExtKeyUsageClientAuth, "") != nil {
				b.fail(w, 401, "AUTHENTICATION_FAILED", 0)
				return
			}
			if hasHeader(r.Header, "Authorization") || hasHeader(r.Header, "Idempotency-Key") || hasHeader(r.Header, "V-Installation-ID") || hasHeader(r.Header, "OTP-Flow-ID") || hasHeader(r.Header, "Origin") || hasHeader(r.Header, "Reset-Intent-ID") || hasHeader(r.Header, "Credential-Change-ID") {
				b.bad(w, errMalformed)
				return
			}
		} else {
			if r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version < tls.VersionTLS12 {
				b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
				return
			}
			if b.shared != nil {
				source, e := TrustedSource(r, b.shared.TrustedProxies)
				if e != nil {
					b.bad(w, e)
					return
				}
				r.RemoteAddr = source
			}
			retry, err := b.limits.allow(r.RemoteAddr, r.Method == http.MethodGet)
			if err != nil {
				b.bad(w, err)
				return
			}
			if retry > 0 {
				if b.service == CommunityService && b.strictLimitPath(r.URL.Path) {
					b.postFail(w, 429, "RATE_LIMITED", retry)
				} else {
					b.fail(w, 429, "RATE_LIMITED", retry)
				}
				return
			}
			if !b.sharedEntry(w, r) {
				return
			}
			if hasHeader(r.Header, "Origin") {
				origin, err := singleHeader(r.Header, "Origin")
				if err != nil || !b.origins[origin] {
					b.fail(w, 403, "AUTHENTICATION_FAILED", 0)
					return
				}
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After")
				if b.service == CommunityService && r.URL.Path == "/api/v1/feed" {
					w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After, "+recommendationExposeHeaders)
				}
				if route, e := parsePostRoute(r.URL.Path); b.service == CommunityService && e == nil && isPostInteractionKind(route.kind) && route.kind != authprivacy.PostInteractionBatch {
					w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After, Interaction-Version")
				}
				if route, e := parsePostRoute(r.URL.Path); b.service == CommunityService && e == nil && (route.kind == authprivacy.PostDetail || route.kind == postLinkResolveRoute) {
					w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After, Post-Edited-At")
				}
				if route, e := parsePostRoute(r.URL.Path); b.service == CommunityService && e == nil && route.kind == hotRankRoute {
					w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After, X-Hot-Rank-Version")
				}
				if b.service == CommunityService && r.URL.Path == postSearchPath {
					w.Header().Set("Access-Control-Expose-Headers", "Session-Expires-At, Server-Time, X-Request-ID, Retry-After, X-Search-Mode")
				}
				w.Header().Set("Vary", "Origin")
			}
		}
		if (r.URL.ForceQuery && !allowsHotRankQuery(r)) || (r.URL.RawQuery != "" && (internal || b.service != CommunityService || !(allowsInboxQuery(r) || allowsPostListQuery(r) || allowsCommentListQuery(r) || allowsModerationQuery(r) || allowsHotRankQuery(r) || (r.Method == "GET" && (r.URL.Path == "/api/v1/dm/conversations" || r.URL.Path == "/api/v1/dm/contact" || r.URL.Path == "/api/v1/dm/chat/conversations" || r.URL.Path == "/api/v1/dm/chat/controls"))))) {
			b.bad(w, errMalformed)
			return
		}
		// CORS preflight is limited to documented public paths and headers.
		if !internal && r.Method == http.MethodOptions {
			b.preflight(w, r)
			return
		}
		if !internal {
			if b.service == VerifierService && captchaPath(r.URL.Path) {
				b.captchaPublic(w, r)
				return
			}
			if !b.requireCaptcha(w, r) {
				return
			}
		}
		next(w, r)
	})
}

func (b *boundary) preflight(w http.ResponseWriter, r *http.Request) {
	if !hasHeader(r.Header, "Origin") || noBodyOrQuery(r) != nil {
		b.bad(w, errMalformed)
		return
	}
	method, err := singleHeader(r.Header, "Access-Control-Request-Method")
	if err != nil || !publicMethodAllowed(b.service, r.URL.Path, method) {
		b.bad(w, errMalformed)
		return
	}
	requested := r.Header.Get("Access-Control-Request-Headers")
	allowed := map[string]bool{"content-type": true, "idempotency-key": true}
	if method == http.MethodPost && captchaAction(b.service, r.URL.Path) {
		allowed["captcha-token"] = true
	}
	if b.service == CommunityService && r.URL.Path == postSearchPath {
		allowed["x-search-explanation"] = true
		allowed["x-search-suggestion"] = true
		allowed["x-search-reasons"] = true
	}
	if b.service == VerifierService {
		allowed["v-installation-id"] = true
		allowed["otp-flow-id"] = true
		allowed["authorization"] = true
	} else {
		allowed["authorization"] = true
		if r.URL.Path == "/api/v1/channels" || isPostPath(r.URL.Path) {
			allowed[strings.ToLower(channels.CatalogHeader)] = true
		}
		if method == http.MethodGet && r.URL.Path == "/api/v1/feed" {
			allowed["x-feed-initial-extras"] = true
			allowed["x-feed-continuation-extras"] = true
		}
		if method == http.MethodGet && (r.URL.Path == "/api/v1/feed" || isPostImagePath(r.URL.Path)) {
			allowed["x-post-preview"] = true
		}
		if method == http.MethodGet {
			if route, e := parsePostRoute(r.URL.Path); e == nil && route.kind == authprivacy.PostCapabilities {
				allowed["x-post-edit"] = true
			}
			if route, e := parseCommentRoute(r.URL.Path); e == nil && (route.kind == "main" || route.kind == "replies") {
				allowed["x-comment-snapshot-request"] = true
			}
		}
		if route, e := parsePostRoute(r.URL.Path); e == nil && method == http.MethodPut && (route.kind == authprivacy.PostLikeSet || route.kind == authprivacy.PostFavoriteSet || route.kind == authprivacy.PostRepostState) {
			allowed["if-interaction-version"] = true
		}
		if method == http.MethodGet && r.URL.Path == "/api/v1/auth/registration-result" {
			allowed["signup-intent-id"] = true
		}
		allowed["reset-intent-id"] = true
		if isPasskeyRemovalPath(r.URL.Path) || r.URL.Path == "/api/v1/auth/credential-change-result" {
			allowed["credential-change-id"] = true
		}
	}
	for _, name := range strings.Split(requested, ",") {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !allowed[name] {
			b.bad(w, errMalformed)
			return
		}
	}
	w.Header().Set("Access-Control-Allow-Methods", method)
	w.Header().Set("Access-Control-Allow-Headers", requested)
	w.WriteHeader(http.StatusNoContent)
}

func publicMethodAllowed(service Service, path, method string) bool {
	if service == CommunityService && isRecommendationPath(path) {
		return recommendationOperation(path) != "" && method == http.MethodPost
	}
	if service == CommunityService && isInboxPath(path) {
		kind, _, allowed := inboxRoute(path)
		return kind != "" && method == allowed
	}
	if service == CommunityService && isCommentPath(path) {
		route, e := parseCommentRoute(path)
		return e == nil && strings.Contains(", "+route.methods+", ", ", "+method+", ")
	}
	if service == CommunityService && isAdminPath(path) {
		return method == "GET"
	}
	if service == CommunityService && isSearchAdminPath(path) {
		return method == http.MethodPost
	}
	if service == CommunityService && isModerationPath(path) {
		route, e := parseModerationRoute(path)
		return e == nil && strings.Contains(", "+route.method+",", ", "+method+",")
	}
	if service == CommunityService && isPostImagePath(path) {
		route, e := parseImageRoute(path)
		return e == nil && route.method == method
	}
	if service == CommunityService && isDMPath(path) {
		return dmRoute(path, method)
	}
	if service == CommunityService && isPostPath(path) {
		route, err := parsePostRoute(path)
		return err == nil && route.allows(method)
	}
	if service == CommunityService && isIdentityAvatarPath(path) {
		_, e := identityAvatarPathID(path)
		return e == nil && (method == "GET" || method == "PUT" || method == "DELETE")
	}
	if service == CommunityService && isIdentityPath(path) {
		if path == "/api/v1/identities" {
			return method == http.MethodGet || method == http.MethodPost
		}
		if path == "/api/v1/identity-change-result" {
			return method == http.MethodGet
		}
		if _, err := identityPathID(path); err == nil {
			return method == http.MethodPatch || method == http.MethodDelete
		}
		return false
	}
	return method != "" && method == publicMethod(service, path)
}

func publicMethod(service Service, path string) string {
	if service == VerifierService && captchaPath(path) {
		return http.MethodPost
	}
	if service == VerifierService {
		switch path {
		case "/api/v1/eligibility/otp-requests", "/api/v1/eligibility/otp-confirmations", "/api/v1/email-login/otp-requests", "/api/v1/email-login/otp-confirmations", "/api/v1/email-reset/otp-requests", "/api/v1/email-reset/otp-confirmations":
			return http.MethodPost
		case "/api/v1/eligibility/otp-request-result", "/api/v1/eligibility/otp-confirmation-result":
			return http.MethodGet
		}
	} else {
		switch path {
		case "/api/v1/auth/registration-intents", "/api/v1/auth/registrations", "/api/v1/auth/email-sessions", "/api/v1/auth/email-reset-intents",
			"/api/v1/moderation-access/sessions", "/api/v1/moderation-access/session-revocations",
			"/api/v1/auth/sessions", "/api/v1/auth/session-renewals",
			"/api/v1/auth/session-revocations", "/api/v1/auth/recovery-code-reset-intents",
			"/api/v1/auth/password-resets", "/api/v1/auth/password-change-intents", "/api/v1/auth/password-changes", "/api/v1/account-closures",
			"/api/v1/auth/recovery-code-rotations", "/api/v1/auth/passkey-options",
			"/api/v1/auth/passkeys", "/api/v1/auth/passkey-removal-intents",
			"/api/v1/auth/passkey-reset-options", "/api/v1/auth/passkey-reset-intents":
			return http.MethodPost
		case "/api/v1/channels", "/api/v1/auth/session", "/api/v1/auth/devices", "/api/v1/auth/registration-result", "/api/v1/auth/password-reset-result", "/api/v1/auth/recovery-credentials", "/api/v1/auth/credential-change-result":
			return http.MethodGet
		}
		if isRotationConfirmationPath(path) {
			return http.MethodPost
		}
		if isPasskeyRemovalPath(path) {
			return http.MethodDelete
		}
		if strings.HasPrefix(path, "/api/v1/account-closures/") &&
			!strings.Contains(strings.TrimPrefix(path, "/api/v1/account-closures/"), "/") {
			return http.MethodGet
		}
	}
	return ""
}

func (b *boundary) fail(w http.ResponseWriter, status int, code string, retry int) {
	value := errorBody{Error: publicError{Code: code, Message: "请求未能完成，请按原操作核对或重试。"}, RequestID: w.Header().Get("X-Request-ID")}
	if retry > 0 {
		value.Error.Details = &errorDetails{RetryAfterSeconds: retry}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
	}
	writeJSON(w, status, value)
}

func (b *boundary) bad(w http.ResponseWriter, err error) {
	status, code := 400, "REQUEST_INVALID"
	if b.service == CommunityService {
		code = "MALFORMED_REQUEST"
		if errors.Is(err, errTooLarge) {
			status, code = 413, "PAYLOAD_TOO_LARGE"
		}
		if errors.Is(err, errMediaType) {
			status, code = 415, "UNSUPPORTED_MEDIA_TYPE"
		}
	}
	b.fail(w, status, code, 0)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	// All response shapes here contain only fixed scalar fields and cannot fail
	// encoding; no backend error or whole backend struct is serialized.
	encoded, err := json.Marshal(body)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(encoded, '\n'))
}

func (b *boundary) verifierPublic(w http.ResponseWriter, r *http.Request, backend EligibilityBackend) {
	if hasHeader(r.Header, "Credential-Change-ID") {
		b.bad(w, errMalformed)
		return
	}
	method := publicMethod(VerifierService, r.URL.Path)
	if method == "" {
		b.fail(w, 404, "REQUEST_INVALID", 0)
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		b.fail(w, 405, "REQUEST_INVALID", 0)
		return
	}
	installationRaw, err := headerBytes(r.Header, "V-Installation-ID", 16)
	if err != nil {
		b.bad(w, err)
		return
	}
	var installation [16]byte
	copy(installation[:], installationRaw)
	if method == http.MethodGet {
		if noBodyOrQuery(r) != nil || hasHeader(r.Header, "Idempotency-Key") {
			b.bad(w, errMalformed)
			return
		}
		if r.URL.Path == "/api/v1/eligibility/otp-request-result" {
			if hasHeader(r.Header, "OTP-Flow-ID") {
				b.bad(w, errMalformed)
				return
			}
			key, err := capability(r.Header, "OtpRequestResult")
			if err != nil {
				b.fail(w, 401, "AUTHENTICATION_FAILED", 0)
				return
			}
			result, err := backend.GetOTPRequestResult(r.Context(), key, installation)
			if err != nil {
				b.eligibilityFailure(w, err)
				return
			}
			b.otpRequestResult(w, result, true)
			return
		}
		key, err := capability(r.Header, "OtpConfirmationResult")
		if err != nil {
			b.fail(w, 401, "AUTHENTICATION_FAILED", 0)
			return
		}
		flowRaw, err := headerBytes(r.Header, "OTP-Flow-ID", 32)
		if err != nil {
			b.bad(w, err)
			return
		}
		var flow [32]byte
		copy(flow[:], flowRaw)
		result, err := backend.GetOTPConfirmationResult(r.Context(), key, flow, installation)
		if err != nil {
			b.eligibilityFailure(w, err)
			return
		}
		b.confirmationResult(w, result, true)
		return
	}
	if hasHeader(r.Header, "Authorization") || hasHeader(r.Header, "OTP-Flow-ID") {
		b.bad(w, errMalformed)
		return
	}
	keyRaw, err := headerBytes(r.Header, "Idempotency-Key", 32)
	if err != nil {
		b.bad(w, err)
		return
	}
	var key [32]byte
	copy(key[:], keyRaw)
	if r.URL.Path == "/api/v1/email-reset/otp-confirmations" {
		b.emailResetConfirmation(w, r, backend, key, installation)
		return
	}
	if r.URL.Path == "/api/v1/email-login/otp-confirmations" {
		b.emailLoginConfirmation(w, r, backend, key, installation)
		return
	}
	if r.URL.Path == "/api/v1/eligibility/otp-requests" || r.URL.Path == "/api/v1/email-login/otp-requests" || r.URL.Path == "/api/v1/email-reset/otp-requests" {
		object, err := readRequestObject(r, 1024, []string{"email"}, nil)
		if err != nil {
			b.bad(w, err)
			return
		}
		email, err := stringField(object, "email")
		if err != nil {
			b.bad(w, err)
			return
		}
		result, err := backend.RequestOTP(r.Context(), authprivacy.OTPRequest{Key: key, InstallationID: installation, Email: email, Purpose: func() string {
			if r.URL.Path == "/api/v1/email-reset/otp-requests" {
				return "RESET"
			}
			if r.URL.Path == "/api/v1/email-login/otp-requests" {
				return "LOGIN"
			}
			return "REGISTER"
		}()})
		if err != nil {
			b.eligibilityFailure(w, err)
			return
		}
		b.otpRequestResult(w, result, false)
		return
	}
	object, err := readRequestObject(r, 4096, []string{"flowId", "otp", "slotId", "bootstrapPublicKey"}, []string{"releaseReceipt"})
	if err != nil {
		b.bad(w, err)
		return
	}
	request := authprivacy.ConfirmOTPRequest{Key: key, InstallationID: installation}
	flow, e1 := stringField(object, "flowId")
	slot, e2 := stringField(object, "slotId")
	publicKey, e3 := stringField(object, "bootstrapPublicKey")
	request.OTP, err = stringField(object, "otp")
	if e1 != nil || e2 != nil || e3 != nil || err != nil || !otpPattern.MatchString(request.OTP) {
		b.bad(w, errMalformed)
		return
	}
	flowBytes, e1 := protocol.DecodeCanonicalBase64url(flow, 32)
	slotBytes, e2 := protocol.DecodeCanonicalBase64url(slot, 32)
	keyBytes, e3 := protocol.DecodeCanonicalBase64url(publicKey, 32)
	if e1 != nil || e2 != nil || e3 != nil {
		b.bad(w, errMalformed)
		return
	}
	copy(request.FlowID[:], flowBytes)
	copy(request.SlotID[:], slotBytes)
	copy(request.BootstrapPublicKey[:], keyBytes)
	derived, err := protocol.DeriveSlot(request.BootstrapPublicKey)
	if err != nil {
		b.fail(w, 422, "BOOTSTRAP_KEY_INVALID", 0)
		return
	}
	if derived != request.SlotID {
		b.fail(w, 422, "SLOT_BINDING_INVALID", 0)
		return
	}
	if _, found := object["releaseReceipt"]; found {
		request.ReleaseReceipt, err = stringField(object, "releaseReceipt")
		if err != nil {
			b.bad(w, err)
			return
		}
		if _, err = protocol.ParseReceipt(request.ReleaseReceipt, protocol.PurposeReleased); err != nil {
			b.fail(w, 422, "RELEASE_RECEIPT_INVALID", 0)
			return
		}
	}
	result, err := backend.ConfirmOTP(r.Context(), request)
	if err != nil {
		b.eligibilityFailure(w, err)
		return
	}
	b.confirmationResult(w, result, false)
}

func (b *boundary) otpRequestResult(w http.ResponseWriter, result authprivacy.OTPRequestResult, query bool) {
	if result.RetryAfterSeconds < 0 || result.RetryAfterSeconds > 60 {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if !query {
		if result.State != "ACCEPTED" || result.FlowID == ([32]byte{}) {
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		writeJSON(w, 202, map[string]any{"flowId": protocol.EncodeCanonicalBase64url(result.FlowID[:]), "retryAfterSeconds": result.RetryAfterSeconds})
		return
	}
	switch result.State {
	case "ACCEPTED":
		if result.FlowID == ([32]byte{}) {
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		writeJSON(w, 200, map[string]any{"state": result.State, "flowId": protocol.EncodeCanonicalBase64url(result.FlowID[:]), "retryAfterSeconds": result.RetryAfterSeconds})
	case "NOT_SENT":
		writeJSON(w, 200, map[string]any{"state": result.State, "retryAfterSeconds": result.RetryAfterSeconds})
	case "PENDING":
		b.pending(w, result.State, result.PollAfterSeconds)
	default:
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
	}
}

func (b *boundary) confirmationResult(w http.ResponseWriter, result authprivacy.ConfirmationResult, query bool) {
	if result.State == "CONFIRMATION_PENDING" || result.State == "RETIREMENT_PENDING" || (query && result.State == "PENDING") {
		b.pending(w, result.State, result.RetryAfterSeconds)
		return
	}
	if query {
		if result.State != "TICKET_AVAILABLE" && result.State != "REVERIFY_REQUIRED" && result.State != "NOT_COMMITTED" {
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		writeJSON(w, 200, map[string]string{"state": result.State})
		return
	}
	if result.State == "REVERIFY_REQUIRED" {
		b.fail(w, 422, "REVERIFY_REQUIRED", 0)
		return
	}
	if result.State != "TICKET_AVAILABLE" {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if _, err := protocol.ParseRegistrationTicket(result.RegistrationTicket); err != nil {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	writeJSON(w, 200, map[string]string{"registrationTicket": result.RegistrationTicket})
}

func (b *boundary) pending(w http.ResponseWriter, state string, retry int) {
	if retry < 1 || retry > 300 {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeJSON(w, 202, map[string]any{"state": state, "retryAfterSeconds": retry})
}

func (b *boundary) eligibilityFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, authprivacy.ErrExpired) {
		b.fail(w, 410, "RESULT_EXPIRED", 0)
		return
	}
	if errors.Is(err, authprivacy.ErrConflict) {
		b.fail(w, 409, "IDEMPOTENCY_KEY_REUSED", 0)
		return
	}
	var public *authprivacy.EligibilityError
	if errors.As(err, &public) {
		status := 422
		switch public.Code {
		case "REQUEST_INVALID":
			status = 400
		case "AUTHENTICATION_FAILED":
			status = 401
		case "IDEMPOTENCY_KEY_REUSED", "ELIGIBILITY_RESERVED":
			status = 409
		case "RESULT_EXPIRED":
			status = 410
		case "RATE_LIMITED":
			status = 429
		case "SERVICE_UNAVAILABLE":
			status = 503
		case "EMAIL_INVALID", "OTP_INVALID", "OTP_EXPIRED", "OTP_REPLACED", "OTP_FLOW_INVALID", "BOOTSTRAP_KEY_INVALID", "SLOT_BINDING_INVALID", "RELEASE_RECEIPT_INVALID", "REVERIFY_REQUIRED":
		default:
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		retry := 0
		if status == 429 && public.RetryAfterSeconds > 0 && public.RetryAfterSeconds <= 999999 {
			retry = public.RetryAfterSeconds
		}
		b.fail(w, status, public.Code, retry)
		return
	}
	b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
}

func (b *boundary) verifierInternal(w http.ResponseWriter, r *http.Request, backend ReceiptProcessor) {
	purpose, field := protocol.Purpose(""), ""
	switch r.URL.Path {
	case "/internal/v1/slot-releases":
		purpose, field = protocol.PurposeReleased, "releaseReceipt"
	case "/internal/v1/slot-retirement-receipts":
		purpose, field = protocol.PurposeRetired, "retirementReceipt"
	default:
		b.fail(w, 404, "REQUEST_INVALID", 0)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		b.fail(w, 405, "REQUEST_INVALID", 0)
		return
	}
	object, err := readRequestObject(r, 1024, []string{field}, nil)
	if err != nil {
		b.bad(w, err)
		return
	}
	encoded, err := stringField(object, field)
	if err != nil {
		b.bad(w, err)
		return
	}
	invalid, reconciliation := "RETIREMENT_RECEIPT_INVALID", "RETIREMENT_RECONCILIATION_REQUIRED"
	if purpose == protocol.PurposeReleased {
		invalid, reconciliation = "RELEASE_RECEIPT_INVALID", "RELEASE_RECONCILIATION_REQUIRED"
	}
	if _, err = protocol.ParseReceipt(encoded, purpose); err != nil {
		b.fail(w, 422, invalid, 0)
		return
	}
	if err = backend.ProcessReceipt(r.Context(), encoded, purpose); err != nil {
		if errors.Is(err, authprivacy.ErrReconciliation) {
			b.fail(w, 409, reconciliation, 0)
			return
		}
		if protocolError(err) {
			b.fail(w, 422, invalid, 0)
			return
		}
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	writeJSON(w, 200, map[string]string{"state": "ACKNOWLEDGED"})
}

var otpPattern = regexp.MustCompile(`^[0-9]{6}$`)

var privateUsername = regexp.MustCompile(`^[a-z][a-z0-9_]{5,23}$`)

func (b *boundary) communityPublic(w http.ResponseWriter, r *http.Request, backend CommunityBackend, sessions SessionBackend, recovery RecoveryBackend, closures ClosureBackend, credentials authprivacy.CredentialBackend, passwords PasswordPreparer) {
	method := publicMethod(CommunityService, r.URL.Path)
	if method == "" {
		b.fail(w, 404, "RESOURCE_NOT_FOUND", 0)
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		b.fail(w, 405, "MALFORMED_REQUEST", 0)
		return
	}
	if hasHeader(r.Header, "V-Installation-ID") || hasHeader(r.Header, "OTP-Flow-ID") {
		b.bad(w, errMalformed)
		return
	}
	if hasHeader(r.Header, "Reset-Intent-ID") && r.URL.Path != "/api/v1/auth/password-reset-result" {
		b.bad(w, errMalformed)
		return
	}
	if hasHeader(r.Header, "Credential-Change-ID") && !isPasskeyRemovalPath(r.URL.Path) && r.URL.Path != "/api/v1/auth/credential-change-result" {
		b.bad(w, errMalformed)
		return
	}
	if isCredentialPath(r.URL.Path) {
		b.communityCredentialPublic(w, r, credentials, passwords)
		return
	}
	if r.URL.Path == "/api/v1/auth/email-reset-intents" || r.URL.Path == "/api/v1/auth/password-change-intents" {
		b.emailResetIntent(w, r, recovery)
		return
	}
	if r.URL.Path == "/api/v1/auth/recovery-code-reset-intents" || r.URL.Path == "/api/v1/auth/password-resets" || r.URL.Path == "/api/v1/auth/password-changes" || r.URL.Path == "/api/v1/auth/password-reset-result" {
		b.communityRecoveryPublic(w, r, recovery, passwords)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/account-closures") {
		b.communityClosurePublic(w, r, closures, passwords)
		return
	}
	if r.URL.Path == "/api/v1/auth/registration-result" {
		b.signupResultPublic(w, r, backend)
		return
	}
	if r.URL.Path != "/api/v1/auth/registration-intents" && r.URL.Path != "/api/v1/auth/registrations" {
		b.communitySessionPublic(w, r, sessions, passwords)
		return
	}
	if hasHeader(r.Header, "Authorization") {
		b.bad(w, errMalformed)
		return
	}
	if r.URL.Path == "/api/v1/auth/registration-intents" {
		if hasHeader(r.Header, "Idempotency-Key") {
			b.bad(w, errMalformed)
			return
		}
		object, err := readRequestObject(r, 8192, []string{"registrationTicket", "username", "password", "installationId"}, nil)
		if err != nil {
			b.bad(w, err)
			return
		}
		ticket, e1 := stringField(object, "registrationTicket")
		username, e2 := stringField(object, "username")
		password, e3 := stringField(object, "password")
		installationValue, e4 := stringField(object, "installationId")
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !privateUsername.MatchString(username) || len(password) < 1 || len(password) > 2048 || utf8.RuneCountInString(password) > 512 {
			b.bad(w, errMalformed)
			return
		}
		installationBytes, err := protocol.DecodeCanonicalBase64url(installationValue, 16)
		if err != nil {
			b.bad(w, err)
			return
		}
		if _, err = protocol.DecodeCanonicalBase64url(ticket, protocol.RegistrationTicketLength); err != nil {
			b.bad(w, err)
			return
		}
		decision, err := backend.ValidateSignupTicket(r.Context(), ticket)
		if err != nil {
			b.communityFailure(w, err, false)
			return
		}
		if decision.Generation == 0 || decision.TrustedAt.IsZero() {
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		material, err := passwords.PreparePassword(r.Context(), password, username)
		if err != nil {
			b.communityFailure(w, err, false)
			return
		}
		var installation [16]byte
		copy(installation[:], installationBytes)
		result, err := backend.CreateSignupIntent(r.Context(), ticket, username, material, installation, decision.Generation)
		if err != nil {
			b.communityFailure(w, err, false)
			return
		}
		if result.ID == (protocol.IntentID{}) || result.Challenge == (protocol.Challenge{}) || result.ExpiresAt.IsZero() || (!legacyRecoveryPaused(backend) && !validRecoveryCode(result.RecoveryCode, true)) {
			b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		response := map[string]string{"intentId": protocol.EncodeCanonicalBase64url(result.ID[:]), "challenge": protocol.EncodeCanonicalBase64url(result.Challenge[:]), "expiresAt": utc(result.ExpiresAt)}
		if !legacyRecoveryPaused(backend) {
			response["recoveryCode"] = result.RecoveryCode
		}
		writeJSON(w, 201, response)
		return
	}
	keyRaw, err := headerBytes(r.Header, "Idempotency-Key", 32)
	if err != nil {
		b.bad(w, err)
		return
	}
	object, err := readRequestObject(r, 8192, []string{"intentId", "bootstrapSignature"}, []string{"recoveryCodeConfirmation"})
	if err != nil {
		b.bad(w, err)
		return
	}
	intent, e1 := stringField(object, "intentId")
	proof, e2 := stringField(object, "bootstrapSignature")
	code := ""
	var e3 error
	if _, supplied := object["recoveryCodeConfirmation"]; supplied {
		code, e3 = stringField(object, "recoveryCodeConfirmation")
	}
	if e1 != nil || e2 != nil || e3 != nil || (legacyRecoveryPaused(backend) && code != "") || (!legacyRecoveryPaused(backend) && !validRecoveryCode(code, false)) {
		b.bad(w, errMalformed)
		return
	}
	intentBytes, err := protocol.DecodeCanonicalBase64url(intent, 32)
	if err != nil {
		b.bad(w, err)
		return
	}
	if _, err = protocol.DecodeCanonicalBase64url(proof, 64); err != nil {
		b.bad(w, err)
		return
	}
	request := authprivacy.SignupRequest{Proof: proof, RecoveryCode: code}
	copy(request.IntentID[:], intentBytes)
	copy(request.IdempotencyKey[:], keyRaw)
	result, err := backend.CommitSignup(r.Context(), request)
	if err != nil {
		b.communityFailure(w, err, true)
		return
	}
	if result.Replay {
		b.fail(w, 409, "REGISTRATION_COMMITTED_LOGIN_REQUIRED", 0)
		return
	}
	if !result.Created || result.AccountID.String() == "00000000-0000-0000-0000-000000000000" || result.ExpiresAt.IsZero() || result.SessionToken == ([32]byte{}) {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	w.Header().Set("Session-Expires-At", utc(result.ExpiresAt))
	writeJSON(w, 201, map[string]string{"accountId": result.AccountID.String(), "sessionToken": protocol.EncodeCanonicalBase64url(result.SessionToken[:]), "expiresAt": utc(result.ExpiresAt)})
}

func utc(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func validRecoveryCode(value string, output bool) bool {
	if len(value) < 26 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '2' && r <= '7' || r == ' ' || r == '-') {
			return false
		}
	}
	normal := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(value))
	if output && normal != value {
		return false
	}
	encoding := base32.StdEncoding.WithPadding(base32.NoPadding)
	raw, err := encoding.DecodeString(normal)
	return err == nil && len(raw) == 16 && encoding.EncodeToString(raw) == normal
}

func (b *boundary) communityFailure(w http.ResponseWriter, err error, commit bool) {
	switch {
	case errors.Is(err, authprivacy.ErrAuthorizationUnavailable):
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
	case errors.Is(err, authprivacy.ErrExpired):
		b.fail(w, 410, "RESULT_EXPIRED", 0)
	case errors.Is(err, authprivacy.ErrConflict):
		b.fail(w, 409, "IDEMPOTENCY_KEY_REUSED", 0)
	case errors.Is(err, authprivacy.ErrUsernameTaken):
		b.fail(w, 409, "USERNAME_UNAVAILABLE", 0)
	case errors.Is(err, authprivacy.ErrSlotUnavailable):
		b.fail(w, 409, "SLOT_UNAVAILABLE", 0)
	case errors.Is(err, authprivacy.ErrIntentInvalid):
		b.fail(w, 422, "INTENT_INVALID", 0)
	case errors.Is(err, authprivacy.ErrPasswordPolicy):
		b.fail(w, 422, "PASSWORD_POLICY_FAILED", 0)
	case errors.Is(err, authprivacy.ErrPasswordBusy):
		b.fail(w, 429, "RATE_LIMITED", 1)
	case errors.Is(err, protocol.ErrTicketExpired):
		b.fail(w, 422, "REGISTRATION_TICKET_EXPIRED", 0)
	case errors.Is(err, protocol.ErrTicketNotYetValid):
		b.fail(w, 422, "REGISTRATION_TICKET_NOT_YET_VALID", 0)
	case errors.Is(err, protocol.ErrKeyConfiguration), errors.Is(err, protocol.ErrTimeInvalid):
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
	case protocolError(err):
		code := "REGISTRATION_TICKET_INVALID"
		if commit && (errors.Is(err, protocol.ErrSignature) || errors.Is(err, protocol.ErrPoint)) {
			code = "CHALLENGE_INVALID"
		}
		b.fail(w, 422, code, 0)
	default:
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
	}
}

func protocolError(err error) bool {
	return errors.Is(err, protocol.ErrEncoding) || errors.Is(err, protocol.ErrLength) || errors.Is(err, protocol.ErrPurpose) || errors.Is(err, protocol.ErrPoint) || errors.Is(err, protocol.ErrSignature) || errors.Is(err, protocol.ErrSlotBinding) || errors.Is(err, protocol.ErrKeyUntrusted) || errors.Is(err, protocol.ErrKeyRevoked) || errors.Is(err, protocol.ErrKeyEnvironment)
}

func (b *boundary) communityInternal(w http.ResponseWriter, r *http.Request, backend CommunityBackend) {
	if r.URL.Path != "/internal/v1/slot-retirements" {
		b.fail(w, 404, "RESOURCE_NOT_FOUND", 0)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		b.fail(w, 405, "MALFORMED_REQUEST", 0)
		return
	}
	object, err := readRequestObject(r, 8192, []string{"retirementAuthorization"}, nil)
	if err != nil {
		b.bad(w, err)
		return
	}
	encoded, err := stringField(object, "retirementAuthorization")
	if err != nil {
		b.bad(w, err)
		return
	}
	authorization, err := protocol.ParseRetirementAuthorization(encoded)
	if err != nil {
		b.bad(w, err)
		return
	}
	result, err := backend.RetireUnusedSlot(r.Context(), encoded)
	if err != nil {
		if errors.Is(err, authprivacy.ErrSlotUnavailable) {
			b.fail(w, 409, "SLOT_NOT_RETIRABLE", 0)
			return
		}
		if protocolError(err) {
			b.fail(w, 401, "AUTHENTICATION_FAILED", 0)
			return
		}
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if result.SlotNotRetirable {
		b.fail(w, 409, "SLOT_NOT_RETIRABLE", 0)
		return
	}
	if result.Pending {
		b.pending(w, "RECEIPT_PENDING", result.RetryAfterSeconds)
		return
	}
	receipt, err := protocol.ParseReceipt(result.Receipt, protocol.PurposeRetired)
	if err != nil || receipt.Slot != authorization.Slot {
		b.fail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	writeJSON(w, 200, map[string]string{"retirementReceipt": result.Receipt})
}

func legacyRecoveryPaused(backend any) bool {
	p, ok := backend.(interface{ LegacyRecoveryPaused() bool })
	return ok && p.LegacyRecoveryPaused()
}
