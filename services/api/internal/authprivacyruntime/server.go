package authprivacyruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authcaptcha"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy/protocol"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacyhttp"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/comments"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/commentsnapshot"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postthumbnailcache"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/ratelimit"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/readtiming"
)

// CheckDatabase rejects a wrong database, missing formal schema, privileged
// connection, owner membership, and legacy-auth/DDL access before listening.
func CheckDatabase(ctx context.Context, pool *pgxpool.Pool, service authprivacyhttp.Service) error {
	party, schema, version := "c", "c_auth", int64(40)
	if service == authprivacyhttp.VerifierService {
		party, schema, version = "v", "v_auth", 8
	}
	var db, user string
	var privileged, ownerMember, ddl, legacy bool
	var migrated int64
	err := pool.QueryRow(ctx, `SELECT current_database(),current_user,
   (SELECT rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls FROM pg_roles WHERE rolname=current_user),
   (EXISTS(SELECT 1 FROM pg_namespace n WHERE n.nspname=$1 AND pg_has_role(current_user,n.nspowner,'MEMBER')) OR EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE (n.nspname=$1 OR (n.nspname='public' AND c.relname IN ('channels','community_identities','identity_account_state','identity_change_receipts'))) AND pg_has_role(current_user,c.relowner,'MEMBER'))),
   has_database_privilege(current_user,current_database(),'CREATE,TEMP') OR has_schema_privilege(current_user,'public','CREATE') OR has_schema_privilege(current_user,$1,'CREATE'),
   COALESCE(has_table_privilege(current_user,to_regclass('public.sessions'),'SELECT'),false),
   COALESCE((SELECT MAX(version_id) FROM public.goose_db_version WHERE is_applied),0)`, schema).Scan(&db, &user, &privileged, &ownerMember, &ddl, &legacy, &migrated)
	if err != nil {
		return errors.Join(errDatabaseSchema, err)
	}
	if db != "hnuhole_"+party || migrated < version {
		return errDatabaseSchema
	}
	if user != "hnuhole_"+party+"_runtime" || privileged || ownerMember || ddl || legacy {
		return errDatabasePrivileges
	}
	var schemaOK bool
	query := `SELECT to_regclass('c_auth.accounts') IS NOT NULL AND to_regclass('c_auth.authorization_gate') IS NOT NULL AND to_regclass('public.channels') IS NOT NULL AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='c_auth' AND table_name='receipt_outbox' AND column_name='claim_generation')`
	if party == "v" {
		query = `SELECT to_regclass('v_auth.email_login_confirmations') IS NOT NULL AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='v_auth' AND table_name='otp_flows' AND column_name='purpose') AND to_regclass('v_auth.otp_confirmations') IS NOT NULL AND to_regclass('v_auth.mail_outbox') IS NOT NULL AND to_regclass('v_auth.used_slots') IS NOT NULL AND to_regclass('v_auth.authorization_gate') IS NOT NULL AND to_regclass('v_auth.authorization_gate_audit') IS NOT NULL AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='v_auth' AND table_name='mail_outbox' AND column_name='authorization_generation')`
	}
	if err = pool.QueryRow(ctx, query).Scan(&schemaOK); err != nil || !schemaOK {
		return errors.Join(errDatabaseSchema, err)
	}
	// Sequence permissions matter for Gate audit identity and V budget events.
	if party == "v" {
		var captchaReady bool
		if err = pool.QueryRow(ctx, `SELECT to_regclass($1||'.captcha_challenges') IS NOT NULL AND to_regclass($1||'.captcha_proofs') IS NOT NULL`, schema).Scan(&captchaReady); err != nil || !captchaReady {
			return errors.Join(errDatabaseSchema, err)
		}
		if err = pool.QueryRow(ctx, `SELECT bool_and(has_table_privilege(current_user,format('%I.%I',$1::text,t.name),'SELECT') AND has_table_privilege(current_user,format('%I.%I',$1::text,t.name),'INSERT') AND has_table_privilege(current_user,format('%I.%I',$1::text,t.name),'DELETE')) FROM unnest(ARRAY['captcha_challenges','captcha_proofs']) AS t(name)`, schema).Scan(&captchaReady); err != nil || !captchaReady {
			return errors.Join(errDatabasePrivileges, err)
		}
	} else {
		var ready bool
		if err = pool.QueryRow(ctx, `SELECT to_regclass('c_auth.password_login_limits') IS NOT NULL`).Scan(&ready); err != nil || !ready {
			return errors.Join(errDatabaseSchema, err)
		}
		if err = pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'c_auth.password_login_limits','SELECT') AND has_table_privilege(current_user,'c_auth.password_login_limits','INSERT') AND has_table_privilege(current_user,'c_auth.password_login_limits','UPDATE')`).Scan(&ready); err != nil || !ready {
			return errors.Join(errDatabasePrivileges, err)
		}
	}
	var denied bool
	if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind='S' AND NOT has_sequence_privilege(current_user,c.oid,'USAGE'))`, schema).Scan(&denied); err != nil || denied {
		return errors.Join(errDatabasePrivileges, err)
	}
	var insufficient bool
	required := []string{"accounts", "sessions", "receipt_outbox", "request_results"}
	if party == "v" {
		required = []string{"email_login_confirmations", "otp_flows", "otp_confirmations", "mail_outbox", "request_results"}
	}
	if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM unnest($2::text[]) AS required_table(table_name) WHERE NOT has_table_privilege(current_user,format('%I.%I',$1::text,required_table.table_name),'SELECT') OR NOT has_table_privilege(current_user,format('%I.%I',$1::text,required_table.table_name),'INSERT') OR NOT has_table_privilege(current_user,format('%I.%I',$1::text,required_table.table_name),'UPDATE'))`, schema, required).Scan(&insufficient); err != nil || insufficient {
		return errors.Join(errDatabasePrivileges, err)
	}
	if party == "c" {
		var revisionSchema, revisionPrivileges bool
		if err = pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid=to_regclass('c_posts.posts') AND tgname='advance_search_content_revision' AND tgenabled='O' AND NOT tgisinternal)
 AND to_regclass('c_posts.search_content_revision') IS NOT NULL,
 COALESCE(has_table_privilege(current_user,to_regclass('c_posts.search_content_revision'),'SELECT'),false)
 AND COALESCE(has_table_privilege(current_user,to_regclass('c_posts.search_content_revision'),'UPDATE'),false)`).Scan(&revisionSchema, &revisionPrivileges); err != nil || !revisionSchema {
			return errors.Join(errDatabaseSchema, err)
		}
		if !revisionPrivileges {
			return errDatabasePrivileges
		}
		if err = checkIdentityAvatarSchema(ctx, pool); err != nil {
			return err
		}
		if err = pool.QueryRow(ctx, `SELECT to_regclass('public.community_identities') IS NOT NULL AND to_regclass('public.identity_account_state') IS NOT NULL AND to_regclass('public.identity_change_receipts') IS NOT NULL
   AND EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid='c_auth.accounts'::regclass AND tgname='identity_account_shape_from_account' AND tgenabled='O' AND NOT tgisinternal)`).Scan(&schemaOK); err != nil || !schemaOK {
			return errors.Join(errDatabaseSchema, err)
		}
		if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM unnest(ARRAY['community_identities','identity_account_state','identity_change_receipts']) AS t(name) WHERE NOT has_table_privilege(current_user,format('public.%I',t.name),'SELECT') OR NOT has_table_privilege(current_user,format('public.%I',t.name),'INSERT') OR (t.name<>'identity_change_receipts' AND NOT has_table_privilege(current_user,format('public.%I',t.name),'UPDATE')))`).Scan(&insufficient); err != nil || insufficient {
			return errors.Join(errDatabasePrivileges, err)
		}
		// 0015 cleanup hooks remain active on account closure even when Posts
		// is nil and Moderation is false. Validate them on the common C path,
		// before any optional HTTP feature or worker can start.
		if err = authprivacy.CheckModerationLifecycleSchema(ctx, pool); err != nil {
			return errors.Join(errDatabaseSchema, err)
		}
		if err = authprivacy.CheckModerationLegacyRestrictionSchema(ctx, pool); err != nil {
			return errors.Join(errDatabaseSchema, err)
		}
	}
	var recoveryMember bool
	if err = pool.QueryRow(ctx, `SELECT pg_has_role(current_user,$1::text,'MEMBER')`, "hnuhole_"+party+"_recovery").Scan(&recoveryMember); err != nil || recoveryMember {
		return errors.Join(errDatabasePrivileges, err)
	}
	if party == "v" {
		var gatePrivileges bool
		if err = pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'v_auth.authorization_gate','SELECT')
   AND NOT has_table_privilege(current_user,'v_auth.authorization_gate','INSERT')
   AND NOT has_column_privilege(current_user,'v_auth.authorization_gate','authorization_generation','UPDATE')
   AND NOT has_column_privilege(current_user,'v_auth.authorization_gate','opened_at','UPDATE')
   AND NOT EXISTS(SELECT 1 FROM unnest(ARRAY['gate_state','trusted_high_watermark','evidence_version','evidence_issued_at','evidence_valid_until','freeze_reason','frozen_at','checkpoint_id']) AS c(name) WHERE NOT has_column_privilege(current_user,'v_auth.authorization_gate',c.name,'UPDATE'))
   AND has_table_privilege(current_user,'v_auth.authorization_gate_audit','SELECT') AND has_table_privilege(current_user,'v_auth.authorization_gate_audit','INSERT')`).Scan(&gatePrivileges); err != nil || !gatePrivileges {
			return errors.Join(errDatabasePrivileges, err)
		}
	}
	return CheckDatabaseDiagnostics(ctx, pool)
}

func NewGate(c Config, pool *pgxpool.Pool, service authprivacyhttp.Service) (*authprivacy.PostgresAuthorizationGate, error) {
	schema := "c_auth"
	if service == authprivacyhttp.VerifierService {
		schema = "v_auth"
	} else if service != authprivacyhttp.CommunityService {
		return nil, errors.New("unknown Gate service")
	}
	if c.Gate == nil {
		return nil, errors.New("independent Gate configuration required")
	}
	key, err := c.PrivateKey(c.Gate.AnchorKeyFile)
	if err != nil {
		return nil, err
	}
	anchor, err := authprivacy.NewFileAuthorizationAnchorStore(c.Path(c.Gate.AnchorFile), key)
	if err != nil {
		return nil, err
	}
	evidence, err := c.PublicKey(c.Gate.EvidencePublicKeyFile)
	if err != nil {
		return nil, err
	}
	recovery, err := c.PublicKey(c.Gate.RecoveryPublicKeyFile)
	if err != nil {
		return nil, err
	}
	breakGlass, err := c.PublicKey(c.Gate.BreakGlassPublicKeyFile)
	if err != nil {
		return nil, err
	}
	return authprivacy.NewPostgresAuthorizationGate(authprivacy.AuthorizationGateConfig{Pool: pool, Schema: schema, Domain: c.Gate.Domain, Evidence: authprivacy.NewFileAuthorizationEvidenceProvider(c.Path(c.Gate.EvidenceFile)), EvidencePublicKey: evidence, RecoveryPublicKey: recovery, BreakGlassPublicKey: breakGlass, Anchor: anchor, Clock: time.Now})
}

func trust(c Config) (*protocol.Verifier, error) {
	cp, err := c.PublicKey(c.TrustedCommunityKeyFile)
	if err != nil {
		return nil, err
	}
	vp, err := c.PublicKey(c.TrustedVerifierKeyFile)
	if err != nil {
		return nil, err
	}
	var community, verifier protocol.PublicKey
	copy(community[:], cp)
	copy(verifier[:], vp)
	return protocol.NewVerifier(c.Environment, []protocol.TrustedKey{
		{Environment: c.Environment, Purpose: protocol.PurposeRegister, Epoch: 1, PublicKey: verifier},
		{Environment: c.Environment, Purpose: protocol.PurposeEmailLogin, Epoch: 1, PublicKey: verifier},
		{Environment: c.Environment, Purpose: protocol.PurposeEmailReset, Epoch: 1, PublicKey: verifier},
		{Environment: c.Environment, Purpose: protocol.PurposeRetireAuth, Epoch: 1, PublicKey: verifier},
		{Environment: c.Environment, Purpose: protocol.PurposeRetired, Epoch: 1, PublicKey: community},
		{Environment: c.Environment, Purpose: protocol.PurposeReleased, Epoch: 1, PublicKey: community},
	})
}
func localSigner(c Config, service authprivacyhttp.Service) (authprivacy.Signer, error) {
	key, err := c.PrivateKey(c.SigningKeyFile)
	if err != nil {
		return nil, err
	}
	trustPath := c.TrustedCommunityKeyFile
	if service == authprivacyhttp.VerifierService {
		trustPath = c.TrustedVerifierKeyFile
	}
	expected, err := c.PublicKey(trustPath)
	if err != nil || !bytes.Equal(key.Public().(ed25519.PublicKey), expected) {
		return nil, errors.New("local signing key purpose mismatch")
	}
	return func(ctx context.Context, epoch uint32, message []byte) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if epoch != 1 {
			return nil, errors.New("unconfigured signing epoch")
		}
		return ed25519.Sign(key, message), nil
	}, nil
}

type runner interface{ Run(context.Context) error }

func Run(ctx context.Context, c Config, service authprivacyhttp.Service) error {
	if err := c.Validate(service); err != nil {
		return err
	}
	poolConfig, err := c.PoolConfig()
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return errors.Join(errDatabaseConnection, err)
	}
	defer pool.Close()
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = pool.Ping(startup)
	if err != nil {
		err = errors.Join(errDatabaseConnection, err)
	}
	if err == nil {
		err = CheckDatabase(startup, pool, service)
		if err != nil {
			err = errors.Join(errDatabaseSchema, err)
		}
	}
	cancel()
	if err != nil {
		return err
	}
	verifier, err := trust(c)
	if err != nil {
		return err
	}
	signer, err := localSigner(c, service)
	if err != nil {
		return err
	}
	roots, err := c.Roots()
	if err != nil {
		return err
	}
	certificate, err := c.Certificate(true)
	if err != nil {
		return err
	}
	peerService := authprivacyhttp.VerifierService
	if service == peerService {
		peerService = authprivacyhttp.CommunityService
	}
	identity := authprivacyhttp.PeerIdentity{Environment: c.Environment, Service: peerService, Roots: roots}
	peer, err := authprivacyhttp.NewPeerClient(authprivacyhttp.PeerClientOptions{Origin: c.PeerOrigin, Environment: c.Environment, LocalService: service, PeerService: peerService, ClientCertificate: certificate, Roots: roots, Timeout: time.Duration(c.WorkerTimeoutSeconds) * time.Second})
	if err != nil {
		return err
	}
	defer peer.CloseIdleConnections()
	network, err := c.Key32(c.NetworkKeyFile)
	if err != nil {
		return err
	}
	limits := authprivacyhttp.NetworkLimits{Key: network, MutationCapacity: c.NetworkMutationCapacity, QueryCapacity: c.NetworkQueryCapacity, MaxEntries: c.NetworkMaxEntries, Window: time.Minute}
	var shared *authprivacyhttp.SharedLimits
	if c.SharedRateLimit != nil {
		metaConfig, e := c.PoolConfig()
		if e != nil {
			return e
		}
		metaConfig.MaxConns = 4
		metadataPool, e := pgxpool.NewWithConfig(ctx, metaConfig)
		if e != nil {
			return errors.New("shared admission metadata pool unavailable")
		}
		defer metadataPool.Close()
		store, e := ratelimit.NewPostgresNamespaceStore(metadataPool, string(service))
		if e != nil {
			return e
		}
		password, e := c.Read(c.SharedRateLimit.PasswordFile, true, 1024)
		if e != nil {
			return errors.New("shared admission credentials unavailable")
		}
		key, e := c.Key32(c.SharedRateLimit.KeyFile)
		if e != nil {
			return e
		}
		engine, e := ratelimit.New(c.SharedRateLimit.Policy, strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r"), store, key)
		if e != nil {
			return e
		}
		defer engine.Close()
		if e = engine.ValidatePolicy(ctx); e != nil {
			return errors.New("shared admission policy does not match initialized namespace")
		}
		shared = &authprivacyhttp.SharedLimits{Engine: engine, Key: key}
		for _, raw := range c.SharedRateLimit.TrustedProxies {
			prefix, _ := netip.ParsePrefix(raw)
			shared.TrustedProxies = append(shared.TrustedProxies, prefix)
		}
	}
	var endpoints *authprivacyhttp.Endpoints
	var gate *authprivacy.PostgresAuthorizationGate
	var worker runner
	workerConfig := authprivacy.DefaultWorkerConfig()
	workerConfig.BatchSize = c.WorkerBatch
	workerConfig.TaskTimeout = time.Duration(c.WorkerTimeoutSeconds) * time.Second
	workerConfig.Interval = time.Duration(c.WorkerIntervalSeconds) * time.Second
	if workerConfig.MaxBackoff < workerConfig.Interval {
		workerConfig.MaxBackoff = 2 * workerConfig.Interval
	}
	workerConfig.ReceiptLease = workerConfig.TaskTimeout + 5*time.Second
	observer := func(event authprivacy.WorkerObservation) {
		slog.Info("bounded worker pass", "task", event.Name, "processed", event.Processed, "failed", event.Failed, "batch_limit", event.BatchLimit, "duration_ms", event.Duration.Milliseconds())
	}
	gatePool := pool
	if service == authprivacyhttp.VerifierService {
		// V business operations may hold every business connection while waiting
		// for Gate snapshots/aborts. A separate bounded pool keeps that safety
		// authority available; final commit still runs on the business tx.
		gatePoolConfig, configErr := c.PoolConfig()
		if configErr != nil {
			return configErr
		}
		gatePoolConfig.MaxConns = 4
		gatePool, err = pgxpool.NewWithConfig(ctx, gatePoolConfig)
		if err != nil {
			return errors.New("create independent V Gate pool failed")
		}
		defer gatePool.Close()
	}
	gate, err = NewGate(c, gatePool, service)
	if err != nil {
		return err
	}
	var runRankings func(context.Context)
	var runHotRank func(context.Context)
	var runThumbnails func(context.Context)
	var runThumbnailCache func(context.Context)
	var runSearchWorker func(context.Context)
	if service == authprivacyhttp.CommunityService {
		request, err := c.Key32(c.RequestKeyFile)
		if err != nil {
			return err
		}
		community, err := authprivacy.NewCommunityWithReceiptSigner(pool, verifier, 1, request, signer, gate)
		if err != nil {
			return err
		}
		if c.Posts != nil {
			commandKey, e := c.Key32(c.Posts.CommandKeyFile)
			if e != nil {
				return e
			}
			fingerprintKey, e := c.Key32(c.Posts.FingerprintKeyFile)
			if e != nil {
				return e
			}
			cursorKey, e := c.Key32(c.Posts.CursorKeyFile)
			if e != nil {
				return e
			}
			postConfig := authprivacy.PostConfig{Environment: c.PublicOrigin, SearchEnvironment: c.Environment, KeyKey: commandKey, FingerprintKey: fingerprintKey, CursorKey: cursorKey, PreparedFeedReads: c.Posts.PreparedFeedReads, PreparedMediaReads: c.Posts.PreparedMediaReads, LegacyListReads: c.Posts.LegacyListReads, SearchDocuments: c.Posts.SearchDocuments}
			if c.Search != nil {
				searchCfg := c.Search.Effective()
				keyFile := searchCfg.EmbeddingAPIKeyFile
				if keyFile == "" {
					keyFile = os.Getenv("HNUHOLE_SEARCH_EMBEDDING_API_KEY_FILE")
				}
				if keyFile != "" && searchCfg.EmbeddingClient == "http" {
					raw, e := c.Read(keyFile, true, 4096)
					if e != nil {
						return errors.New("search embedding key file unavailable")
					}
					searchCfg.EmbeddingAPIKey = strings.TrimSpace(string(raw))
				}
				rerankKeyFile := searchCfg.RerankAPIKeyFile
				if rerankKeyFile == "" {
					rerankKeyFile = os.Getenv("HNUHOLE_SEARCH_RERANK_API_KEY_FILE")
				}
				if rerankKeyFile != "" && searchCfg.RerankEnabled {
					raw, e := c.Read(rerankKeyFile, true, 4096)
					if e != nil {
						return errors.New("search rerank key file unavailable")
					}
					searchCfg.RerankAPIKey = strings.TrimSpace(string(raw))
				}
				postConfig.Search = &searchCfg
				if c.SearchRedis != nil {
					password, e := c.Read(c.SearchRedis.PasswordFile, true, 1024)
					if e != nil {
						return errors.New("search redis credentials unavailable")
					}
					cache, closeCache := optionalSearchCache(ctx, c.SearchRedis, strings.TrimSpace(string(password)), searchCfg.EmbeddingDimension, searchCfg.CacheCapacity)
					if closeCache != nil {
						defer closeCache()
					}
					postConfig.SearchCache = cache
				}
			}
			community, err = community.WithPosts(ctx, postConfig)
			if err != nil {
				return err
			}
			if c.Search != nil {
				runSearchWorker = community.RunSearchVectorWorker
			}
		}
		community, err = c.installRecommendation(ctx, community)
		if err != nil {
			return err
		}
		if c.Comments != nil {
			// Run validates the required snapshot configuration before opening
			// any database or listener. Omission must never select legacy PG.
			settings := c.Comments.Snapshots
			commandKey, e := c.Key32(c.Comments.CommandKeyFile)
			if e != nil {
				return e
			}
			fingerprintKey, e := c.Key32(c.Comments.FingerprintKeyFile)
			if e != nil {
				return e
			}
			var snapshotStore *commentsnapshot.Store
			if settings.ReadRedis {
				codec, e := comments.NewCommandCodec(commandKey[:], fingerprintKey[:])
				if e != nil {
					return e
				}
				password, e := c.Read(settings.Redis.PasswordFile, true, 1024)
				if e != nil {
					return errors.New("comment snapshot credentials unavailable")
				}
				snapshotStore, e = commentsnapshot.New(*settings, strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r"), codec.IntentFingerprint)
				if e != nil {
					return e
				}
				defer snapshotStore.Close()
				if e = snapshotStore.Check(ctx); e != nil {
					return errors.New("comment snapshot namespace unavailable or not initialized")
				}
				cleanupCtx, stopCleanup := context.WithCancel(ctx)
				defer stopCleanup()
				go snapshotStore.RunCleanup(cleanupCtx, func(m commentsnapshot.Metrics) {
					slog.Info("comment_snapshot_metrics", "created", m.Created, "loaded", m.Loaded, "invalid", m.Invalid, "rejected", m.Rejected, "redis_errors", m.Errors, "duration_ns_total", m.DurationNanoseconds, "reserved_bytes", m.ReservedBytes, "redis_used_memory_bytes", m.RedisUsedMemoryBytes)
				})
			}
			var readObserver func(authprivacy.CommentReadTiming)
			if c.Comments.ObserveReadTimings {
				readObserver = func(t authprivacy.CommentReadTiming) {
					slog.Info("comment_snapshot_read_timing", "path", t.Path, "backend", t.Backend,
						"transaction_ns", t.Transaction.Nanoseconds(), "redis_client_in_transaction_ns", t.StoreInTransaction.Nanoseconds(),
						"sql_gate_projection_ns", t.SQLGateProjection.Nanoseconds(), "publish_ns", t.Publish.Nanoseconds(),
						"total_ns", t.Total.Nanoseconds(), "succeeded", t.Succeeded)
				}
			}
			community, err = community.WithComments(ctx, authprivacy.CommentConfig{KeyKey: commandKey, FingerprintKey: fingerprintKey, Snapshots: settings, SnapshotStore: snapshotStore, ObserveRead: readObserver, PreparedReads: c.Comments.PreparedReads})
			if err != nil {
				return err
			}
		}
		if c.DirectMessages {
			community, err = community.WithDirectMessages(ctx, authprivacy.DirectMessageConfig{PreparedDirectoryReads: c.PreparedDMDirectoryReads})
			if err != nil {
				return err
			}
		}
		if c.PostImages != nil {
			v, e := postmedia.NewProcessValidator(c.Path(c.PostImages.PythonFile), c.Path(c.PostImages.ValidatorFile), c.PostImages.ValidatorSHA256)
			if e != nil {
				return e
			}
			community, err = community.WithPostImages(ctx, v)
			if err != nil {
				return err
			}
			if c.PostImages.ThumbnailReuse {
				community, err = community.WithPostThumbnailReuse(ctx)
				if err != nil {
					return err
				}
			}
			if c.PostImages.ThumbnailRedis != nil {
				password, e := c.Read(c.PostImages.ThumbnailRedis.PasswordFile, true, 1024)
				if e != nil {
					return e
				}
				hot, e := postthumbnailcache.New(*c.PostImages.ThumbnailRedis, strings.TrimSpace(string(password)))
				if e != nil {
					return errors.New("create post thumbnail redis cache failed")
				}
				// The probe proves address, credentials and the command ACL before
				// the first request. A failed probe never starts a degraded runtime.
				if e = hot.Check(ctx); e != nil {
					_ = hot.Close()
					return e
				}
				defer hot.Close()
				community, err = community.WithPostThumbnailRedisCache(ctx, hot)
				if err != nil {
					return err
				}
				runThumbnailCache = community.RunPostThumbnailCacheMaintenance
			}
			runThumbnails = community.RunPostThumbnailMaintenance
		}
		if c.Moderation {
			community, err = community.WithModeration(ctx)
			if err != nil {
				return err
			}
		}
		if c.DirectMessages && (!community.ModerationEnabled() || !community.PostImagesEnabled()) {
			return errors.New("direct messages require moderation and private media validation")
		}
		if c.WebAuthn != nil {
			community, err = community.WithWebAuthn(*c.WebAuthn)
			if err != nil {
				return err
			}
		}
		raw, err := c.Read(c.PasswordBlocklistFile, false, 1048576)
		if err != nil {
			return err
		}
		passwords, err := authprivacy.NewPasswordPreparer(c.PasswordWorkers, strings.Fields(string(raw)))
		if err != nil {
			return err
		}
		if shared != nil {
			community, err = community.WithSharedRateLimit(ctx, shared.Engine, shared.Key)
			if err != nil {
				return err
			}
			shared.Resolver = community
		}
		if c.Rankings != nil {
			cache, rankingPool, weights, e := c.openRankingRuntime(ctx, poolConfig)
			if e != nil {
				return e
			}
			defer cache.Close()
			defer rankingPool.Close()
			community, err = community.WithRankings(ctx, cache)
			if err != nil {
				return err
			}
			rankingCommunity := community
			runRankings = func(ctx context.Context) {
				rankingCommunity.RunRankings(ctx, rankingPool, weights)
			}
		}
		if c.HotRank != nil && c.HotRank.Source != "" && c.HotRank.Source != "off" {
			hotRankStore, hotRankCache, hotRankWorker, hotRankWorkerPool, e := c.openHotRankRuntime(ctx, pool, poolConfig)
			if e != nil {
				return e
			}
			defer hotRankWorkerPool.Close()
			if hotRankCache != nil {
				defer hotRankCache.Close()
			}
			var readCache authprivacy.HotRankCache
			if hotRankCache != nil {
				readCache = hotRankCache
			}
			community, err = community.WithHotRank(ctx, authprivacy.HotRankConfig{
				Source: c.HotRank.Source, Store: hotRankStore, Cache: readCache, Policy: c.hotRankPolicy(),
			})
			if err != nil {
				return err
			}
			hotRankWorkerLoop := hotRankWorker
			runHotRank = func(ctx context.Context) {
				hotRankWorkerLoop.Run(ctx)
			}
		}
		origins := c.AllowedOrigins
		adminDirectory := ""
		if c.AdminDirectory != "" {
			adminDirectory = c.Path(c.AdminDirectory)
			origins = append(append([]string{}, origins...), c.PublicOrigin)
		}
		community = community.WithRecoveryPaused()
		endpoints, err = authprivacyhttp.NewCommunityEndpoints(authprivacyhttp.CommunityOptions{PublicOrigin: c.PublicOrigin, Shared: shared, Backend: community, Passwords: passwords, InternalPeer: identity, AllowedOrigins: origins, Limits: limits, AdminDirectory: adminDirectory})
		if err != nil {
			return err
		}
		worker, err = authprivacy.NewCommunityWorker(community, workerConfig, signer, peer.ReceiveReceipt, observer)
		if err != nil {
			return err
		}
	} else {
		lock, err := c.Key32(c.AddressLockKeyFile)
		if err != nil {
			return err
		}
		store, err := authprivacy.NewVerifierStore(pool, verifier, lock, gate)
		if err != nil {
			return err
		}
		otp, err := c.Key32(c.OTPKeyFile)
		if err != nil {
			return err
		}
		mailKey, err := c.Key32(c.MailEncryptionKeyFile)
		if err != nil {
			return err
		}
		hmacKey, err := c.Key32(c.RequestHMACKeyFile)
		if err != nil {
			return err
		}
		limit, err := c.Key32(c.LimitKeyFile)
		if err != nil {
			return err
		}
		smtp, err := c.smtpProvider(time.Duration(c.WorkerTimeoutSeconds) * time.Second)
		if err != nil {
			return err
		}
		eligibility, err := authprivacy.NewEligibility(store, authprivacy.EligibilityConfig{OTPKey: otp, OTPKeyVersion: 1, MailEncryptionKey: mailKey, MailEncryptionKeyVersion: 1, RequestHMACKey: hmacKey, HMACKeyVersion: 1, LimitKey: limit, RegistrationEpoch: 1, SendBudget: 10, VerifyBudget: 30}, signer, smtp, peer)
		if err != nil {
			return err
		}
		endpoints, err = authprivacyhttp.NewVerifierEndpoints(authprivacyhttp.VerifierOptions{Captcha: authcaptcha.NewSQL(pool, "v_auth"), Shared: shared, Eligibility: eligibility, Receipts: store, InternalPeer: identity, AllowedOrigins: c.AllowedOrigins, Limits: limits})
		if err != nil {
			return err
		}
		worker, err = authprivacy.NewVerifierWorker(eligibility, workerConfig, observer)
		if err != nil {
			return err
		}
	}
	publicCert, err := c.Certificate(false)
	if err != nil {
		return err
	}
	publicTLS, err := authprivacyhttp.PublicTLSConfig(publicCert)
	if err != nil {
		return err
	}
	internalTLS, err := authprivacyhttp.InternalTLSConfig(certificate, identity)
	if err != nil {
		return err
	}
	live := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok\n"))
	}
	ready := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		check, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		err := pool.Ping(check)
		if err == nil && gate != nil {
			_, err = gate.Snapshot(check)
		}
		if err != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ready\n"))
	}
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.Comments != nil && c.Comments.ObserveReadTimings && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/posts/") && strings.Contains(r.URL.Path, "/comments") {
			observed, trace := readtiming.Start(r.Context())
			r = r.WithContext(observed)
			defer func() {
				value := trace.Snapshot()
				stages, _ := json.Marshal(value.Stages)
				slog.Info("comment_snapshot_request_timing", "request_id", w.Header().Get("X-Request-ID"), "started_unix_ns", value.StartedUnixNanoseconds, "elapsed_ns", value.ElapsedNanoseconds, "stages_json", string(stages), "truncated", value.Truncated, "clock", value.Clock, "clock_valid", value.ClockValid)
			}()
		}
		switch r.URL.Path {
		case "/health/live":
			live(w, r)
		case "/health/ready":
			ready(w, r)
		default:
			endpoints.Public.ServeHTTP(w, r)
		}
	})
	timeout := time.Duration(c.RequestTimeoutSeconds) * time.Second
	bounded := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(request))
		})
	}
	servers := []*http.Server{{Addr: c.PublicListen, Handler: bounded(public), TLSConfig: publicTLS}, {Addr: c.InternalListen, Handler: bounded(endpoints.Internal), TLSConfig: internalTLS}}
	listeners := make([]net.Listener, 0, 2)
	for _, server := range servers {
		server.ErrorLog = HTTPErrorLogger(slog.Default(), service)
		server.ReadHeaderTimeout = 5 * time.Second
		server.ReadTimeout = timeout
		server.WriteTimeout = timeout + time.Second
		server.IdleTimeout = 30 * time.Second
		server.MaxHeaderBytes = 32768
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return errors.Join(errListenerBind, err)
		}
		listeners = append(listeners, tls.NewListener(listener, server.TLSConfig))
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	if shared != nil {
		go shared.Engine.LogMetrics(runCtx, slog.Default(), 30*time.Second)
	}
	fail := make(chan error, 3)
	var wg sync.WaitGroup
	for _, server := range servers {
		server.BaseContext = func(net.Listener) context.Context { return runCtx }
	}
	for i, server := range servers {
		wg.Add(1)
		go func(s *http.Server, l net.Listener) { defer wg.Done(); fail <- s.Serve(l) }(server, listeners[i])
	}
	wg.Add(1)
	go func() { defer wg.Done(); fail <- worker.Run(runCtx) }()
	if runRankings != nil {
		wg.Add(1)
		go func() { defer wg.Done(); runRankings(runCtx) }()
	}
	if runHotRank != nil {
		wg.Add(1)
		go func() { defer wg.Done(); runHotRank(runCtx) }()
	}
	if runThumbnails != nil {
		wg.Add(1)
		go func() { defer wg.Done(); runThumbnails(runCtx) }()
	}
	if runThumbnailCache != nil {
		wg.Add(1)
		go func() { defer wg.Done(); runThumbnailCache(runCtx) }()
	}
	if runSearchWorker != nil {
		wg.Add(1)
		go func() { defer wg.Done(); runSearchWorker(runCtx) }()
	}
	slog.Info("development runtime listening", "service", service, "public", c.PublicListen, "internal", c.InternalListen, "worker_batch", workerConfig.BatchSize, "worker_concurrency", workerConfig.Concurrency, "worker_task_seconds", workerConfig.TaskTimeout.Seconds(), "receipt_lease_seconds", workerConfig.ReceiptLease.Seconds())
	var result error
	select {
	case <-ctx.Done():
	case result = <-fail:
		if errors.Is(result, http.ErrServerClosed) || errors.Is(result, context.Canceled) {
			result = nil
		}
	}
	// Stop accepting first, cancel workers and requests, then wait for bounded
	// shutdown before closing the pool. No startup path calls Gate.Recover.
	for _, server := range servers {
		server.SetKeepAlivesEnabled(false)
	}
	for _, listener := range listeners {
		_ = listener.Close()
	}
	stop()
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), time.Duration(c.ShutdownTimeoutSeconds)*time.Second)
	defer cancelShutdown()
	for _, server := range servers {
		if err = server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			if result == nil {
				result = err
			}
		}
	}
	wg.Wait()
	if ctx.Err() != nil && (errors.Is(result, net.ErrClosed) || errors.Is(result, http.ErrServerClosed) || errors.Is(result, context.Canceled)) {
		result = nil
	}
	if result != nil {
		return fmt.Errorf("runtime stopped: %w", result)
	}
	return nil
}
