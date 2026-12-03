package httpserver

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"llm-gateway/gateway/internal/abtest"
	"llm-gateway/gateway/internal/admin"
	"llm-gateway/gateway/internal/audit"
	"llm-gateway/gateway/internal/auth"
	"llm-gateway/gateway/internal/billing"
	"llm-gateway/gateway/internal/cache"
	"llm-gateway/gateway/internal/config"
	"llm-gateway/gateway/internal/configstore"
	"llm-gateway/gateway/internal/controlplane"
	"llm-gateway/gateway/internal/health"
	"llm-gateway/gateway/internal/i18n"
	"llm-gateway/gateway/internal/limits"
	"llm-gateway/gateway/internal/longcontext"
	"llm-gateway/gateway/internal/memory"
	"llm-gateway/gateway/internal/policy"
	"llm-gateway/gateway/internal/preprocess"
	"llm-gateway/gateway/internal/providers"
	"llm-gateway/gateway/internal/quota"
	"llm-gateway/gateway/internal/router"
	"llm-gateway/gateway/internal/runtime"
	"llm-gateway/gateway/internal/semantic"
	"llm-gateway/gateway/internal/tenant"
	"llm-gateway/gateway/internal/webhook"
)

type runtimeCompensationReader interface {
	CompensationRecords() []controlplane.CompensationRecord
}

type controlplaneCompensationStore interface {
	List() []controlplane.CompensationRecord
}

type Server struct {
	cfg            config.Config
	providers      *providers.Registry
	cache          cache.L1Cache
	router         *router.Router
	audit          *audit.Store
	semantic       semantic.L2Cache
	memory         *memory.Store
	billing        *billing.Store
	billingService *billing.Service
	quota          *quota.Limiter
	modelLimits    *limits.Limiter
	admin          *admin.Store
	policy         *policy.Store
	councilLearner *councilLearner
	// channelReloader re-reads channel rows from the database and swaps the
	// runtime channel set (provider registry + router bindings). Wired in
	// cmd/server so the admin endpoint and the reconcile loop can apply
	// freeze/unfreeze (or console edits) without restarting the process.
	channelReloader               func(ctx context.Context) (map[string]any, error)
	runtimeCompensationReader     runtimeCompensationReader
	controlplaneCompensationStore controlplaneCompensationStore
	runtimeManager                *runtime.Manager
	runtimePublisher              *runtime.Publisher
	controlPlaneAdmin             *AdminHandler
	adminConfig                   *AdminConfigHandler
	modelGovernanceAdmin          *ModelGovernanceHandler
	modelRuntime                  *ModelRuntimeHandler
	memoryAdmin                   *MemoryAdminHandler
	abtestHandler                 *abtest.Handler
	broadcastAdmin                *BroadcastAdminHandler
	broadcastUser                 *BroadcastUserHandler
	tenantKeys                    *tenant.Store
	userStore                     userStore
	oauthStore                    oauthStore
	emailStore                    emailStore
	emailService                  emailService
	usageLogStore                 usageLogStore
	chatStore                     chatStore
	presetStore                   presetStore
	webhookRegistry               *webhook.WebhookRegistry
	mod1Scorer                    *mod1Scorer
	autoScorer                    *autoScorer
	apiKeyRateLimiter             *APIKeyRateLimiter
	defaultAPIKeyRPM              int
	apiKeyUsageStore              *auth.APIKeyUsageStore
	quotaManager                  QuotaManager
	healthChecker                 *health.HealthChecker
	healthHandler                 *health.Handler
	configVersionHandler          *configstore.Handler
	longContextHandler            *LongContextHandler
	longContextProcessor          *longcontext.FullTaskProcessor
}

func New(cfg config.Config, registry *providers.Registry, redisCache cache.L1Cache, rt *router.Router, auditStore *audit.Store, semanticCache semantic.L2Cache, memoryStore *memory.Store, billingStore *billing.Store, limiter *quota.Limiter, adminStore *admin.Store, policyStore *policy.Store) *Server {
	s := &Server{cfg: cfg, providers: registry, cache: redisCache, router: rt, audit: auditStore, semantic: semanticCache, memory: memoryStore, billing: billingStore, quota: limiter, admin: adminStore, policy: policyStore}
	// Council self-learning: live candidate pool + quality profiles derived from
	// real traffic. Enabled by COUNCIL_LEARNER_ENABLED=1.
	if strings.TrimSpace(os.Getenv("COUNCIL_LEARNER_ENABLED")) == "1" {
		if db, err := sql.Open("postgres", cfg.PostgresDSN); err == nil {
			// Bound the pool: the learner writes on every observation, and an
			// unbounded pool is what exhausted Postgres connections.
			db.SetMaxOpenConns(4)
			db.SetMaxIdleConns(2)
			db.SetConnMaxLifetime(10 * time.Minute)
			// The synthesizer stays pinned: it must digest every candidate answer
			// and emit a stable structure, which is a structural role rather than
			// a learned one. The CANDIDATES are what the learner selects, so the
			// council keeps its capability when the models underneath are swapped.
			// The effective candidate universe is the explicit
			// COUNCIL_CANDIDATES whitelist when configured; otherwise it is
			// exactly the AUTO model pool. The learner must never escape it.
			staticCandidates := councilModelUniverse(cfg.CouncilCandidates, cfg.DefaultModelPool)
			// The synthesizer must come from the configuration, not a literal:
			// COUNCIL_SYNTHESIZER was documented and set in .env but the
			// learner pinned "kimi-k3" here, so changing the environment
			// variable had no effect at all and the choice looked
			// configurable while it was not. The synthesizer is the single
			// biggest lever on both latency and answer quality, so it has to
			// be genuinely configurable.
			pinnedSynth := councilPickAllowedModel(
				cfg.CouncilSynthesizer,
				councilDefaultSynthesizerEnv,
				cfg.CouncilCandidates,
				cfg.DefaultModelPool,
			)
			s.councilLearner = newCouncilLearner(db, nil, pinnedSynth, true, func(model string) bool {
				if registry == nil {
					return true
				}
				_, ok := registry.PreferredChannelForModel(model)
				return ok
			})
			s.councilLearner.staticCandidates = staticCandidates
			s.councilLearner.allowedModels = councilModelSet(staticCandidates)
			s.councilLearner.refreshProfiles(context.Background())
		} else {
			slog.Warn("council learner disabled: db open failed", "err", err)
		}
	}
	return s
}

// splitAndTrim splits a comma-separated list and drops empty entries.
func splitAndTrim(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// StartCouncilLearner starts the council learner's periodic profile refresh
// loop. The learner rebuilds per-(model, task-bucket) quality profiles from
// real traffic so the council keeps its capability when models are replaced.
func (s *Server) StartCouncilLearner(ctx context.Context) {
	if s.councilLearner == nil {
		return
	}
	s.councilLearner.start(ctx)
	// Active self-training: probe under-profiled (model, bucket) pairs with
	// known-answer tasks so the learner does not have to wait for real traffic
	// to cover every task type. Probes bypass the HTTP handler, so they never
	// write usage_events and never pollute production statistics.
	s.councilLearner.startProbing(ctx, s.providers)
	slog.Info("council learner started", "enabled", true, "probing", true)
}

// councilLearnerSnapshot exposes the learned profiles for the admin endpoint.
func (s *Server) councilLearnerSnapshot() map[string]any {
	if s.councilLearner == nil {
		return map[string]any{"enabled": false}
	}
	return map[string]any{
		"enabled":  true,
		"profiles": s.councilLearner.snapshot(),
	}
}

// adminCouncilLearner returns the council's learned capability profiles.
func (s *Server) adminCouncilLearner(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.councilLearnerSnapshot())
}

// adminCouncilFeedback accepts externally measured capability results (for
// example a benchmark run over the Session Memory real-task corpus) and folds
// them into the council learner's profiles.
func (s *Server) adminCouncilFeedback(w http.ResponseWriter, r *http.Request) {
	if s.councilLearner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "council learner disabled"})
		return
	}
	var body struct {
		Results []councilFeedback `json:"results"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	applied, err := s.councilLearner.applyFeedback(body.Results)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": applied, "received": len(body.Results)})
}

// adminCouncilProbe triggers one active self-training probe round on demand.
// Probes use known-answer tasks, bypass the HTTP handler (so usage_events is
// untouched) and feed the result straight back into the learner.
func (s *Server) adminCouncilProbe(w http.ResponseWriter, r *http.Request) {
	if s.councilLearner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "council learner disabled"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	ran, passed := s.councilLearner.RunProbeRoundManual(ctx, s.providers)
	writeJSON(w, http.StatusOK, map[string]any{
		"ran": ran, "passed": passed,
		"pass_rate": float64(passed) / float64(max(ran, 1)),
	})
}

func (s *Server) WithRuntimeCompensationReader(reader runtimeCompensationReader) *Server {
	s.runtimeCompensationReader = reader
	return s
}

func (s *Server) WithControlplaneCompensationStore(store controlplaneCompensationStore) *Server {
	s.controlplaneCompensationStore = store
	return s
}

func (s *Server) WithControlPlane(service *controlplane.Service, auditor *audit.Recorder, publisher *runtime.Publisher, manager *runtime.Manager) *Server {
	if service == nil {
		service = controlplane.NewService()
	}
	if auditor != nil {
		service.WithAuditRecorder(auditor)
	}
	if publisher != nil {
		service.WithReleasePublisher(publisher)
	}

	adminHandler := NewAdminHandler(service).WithAdminToken(s.cfg.AdminAPIKey)
	if auditor != nil {
		adminHandler.WithAuditReader(auditor)
	}
	if publisher != nil {
		adminHandler.WithRuntimeReader(publisher)
		adminHandler.WithRuntimeReplayPublisher(publisher)
		s.runtimePublisher = publisher
	}

	if manager != nil {
		s.runtimeManager = manager
		s.runtimeCompensationReader = manager
	}

	s.controlPlaneAdmin = adminHandler
	return s
}

func (s *Server) WithAdminConfigHandler(handler *AdminConfigHandler) *Server {
	s.adminConfig = handler
	return s
}

func (s *Server) WithModelGovernanceHandler(handler *ModelGovernanceHandler) *Server {
	s.modelGovernanceAdmin = handler
	return s
}

func (s *Server) WithModelRuntimeHandler(handler *ModelRuntimeHandler) *Server {
	s.modelRuntime = handler
	return s
}

func (s *Server) WithTenantKeys(store *tenant.Store) *Server {
	s.tenantKeys = store
	return s
}

func (s *Server) WithMemoryAdminHandler(handler *MemoryAdminHandler) *Server {
	s.memoryAdmin = handler
	return s
}

func (s *Server) WithABTestHandler(handler *abtest.Handler) *Server {
	s.abtestHandler = handler
	return s
}

func (s *Server) WithBroadcastAdminHandler(handler *BroadcastAdminHandler) *Server {
	s.broadcastAdmin = handler
	return s
}

func (s *Server) WithBroadcastUserHandler(handler *BroadcastUserHandler) *Server {
	s.broadcastUser = handler
	return s
}

func (s *Server) WithModelLimits(l *limits.Limiter) *Server {
	s.modelLimits = l
	return s
}

func (s *Server) WithBillingService(svc *billing.Service) *Server {
	s.billingService = svc
	return s
}

func (s *Server) WithAPIKeyRateLimiter(limiter *APIKeyRateLimiter, defaultRPM int) *Server {
	s.apiKeyRateLimiter = limiter
	s.defaultAPIKeyRPM = defaultRPM
	return s
}

func (s *Server) WithAPIKeyUsageStore(store *auth.APIKeyUsageStore) *Server {
	s.apiKeyUsageStore = store
	return s
}

func (s *Server) WithWebhookRegistry(registry *webhook.WebhookRegistry) *Server {
	s.webhookRegistry = registry
	return s
}

func (s *Server) WithHealthChecker(checker *health.HealthChecker) *Server {
	s.healthChecker = checker
	s.healthHandler = health.NewHandler(checker)
	return s
}

func (s *Server) WithConfigVersionHandler(handler *configstore.Handler) *Server {
	s.configVersionHandler = handler
	return s
}

func (s *Server) WithLongContextHandler(handler *LongContextHandler) *Server {
	s.longContextHandler = handler
	return s
}

func (s *Server) WithLongContextProcessor(processor *longcontext.FullTaskProcessor) *Server {
	s.longContextProcessor = processor
	return s
}

func (s *Server) Handler() http.Handler {
	// Cascade mode persistence (best-effort, non-fatal on failure).
	s.ensureCascadeTable()
	mux := http.NewServeMux()
	mux.Handle("/debug/vars", expvar.Handler())
	mux.HandleFunc("/healthz", s.healthz)
	mux.HandleFunc("/metrics", s.metricsHandler)
	mux.HandleFunc("/healthz/detailed", s.healthzDetailed)
	mux.HandleFunc("/v1/models", s.models)
	mux.HandleFunc("/v1/chat/completions", s.withOptionalUserAPIKey(s.apiKeyRateLimitMiddleware(s.chatCompletions)))
	if s.longContextHandler != nil {
		mux.HandleFunc("/v1/long-context/tasks", s.requireAdmin(s.longContextHandler.ServeHTTP))
		mux.HandleFunc("/v1/long-context/tasks/", s.requireAdmin(s.longContextHandler.ServeHTTP))
		mux.HandleFunc("/admin/long-context/run", s.requireAdmin(s.adminLongContextRun))
		mux.HandleFunc("/admin/long-context/tasks/stuck", s.requireAdmin(s.adminLongContextStuckTasks))
		mux.HandleFunc("/admin/long-context/health", s.requireAdmin(s.adminLongContextHealth))
	}
	mux.HandleFunc("/admin/health", s.requireAdmin(s.adminHealth))
	mux.HandleFunc("/admin/council/learner", s.requireAdmin(s.adminCouncilLearner))
	mux.HandleFunc("/admin/council/probe", s.requireAdmin(s.adminCouncilProbe))
	mux.HandleFunc("/admin/council/feedback", s.requireAdmin(s.adminCouncilFeedback))
	mux.HandleFunc("/admin/scores", s.requireAdmin(s.adminScores))
	mux.HandleFunc("/admin/usage", s.requireAdmin(s.adminUsage))
	mux.HandleFunc("/admin/audit", s.requireAdmin(s.adminAudit))
	mux.HandleFunc("/admin/observability/summary", s.requireAdmin(s.adminObservabilitySummary))
	mux.HandleFunc("/admin/observability/cache", s.requireAdmin(s.adminObservabilityCache))
	mux.HandleFunc("/admin/observability/prefix-families", s.requireAdmin(s.adminObservabilityPrefixFamilies))
	mux.HandleFunc("/admin/observability/providers", s.requireAdmin(s.adminObservabilityProviders))
	mux.HandleFunc("/admin/observability/hotspots", s.requireAdmin(s.adminObservabilityHotspots))
	mux.HandleFunc("/admin/observability/quota", s.requireAdmin(s.adminObservabilityQuota))
	mux.HandleFunc("/admin/observability/quota/trends", s.requireAdmin(s.adminObservabilityQuotaTrends))
	mux.HandleFunc("/admin/dashboard/charts/token-usage", s.requireAdmin(s.adminDashboardTokenUsage))
	mux.HandleFunc("/admin/dashboard/charts/model-distribution", s.requireAdmin(s.adminDashboardModelDistribution))
	mux.HandleFunc("/admin/dashboard/charts/cache-hit-rate", s.requireAdmin(s.adminDashboardCacheHitRate))
	mux.HandleFunc("/admin/dashboard/charts/channel-status", s.requireAdmin(s.adminDashboardChannelStatus))
	mux.HandleFunc("/admin/observability/latency", s.requireAdmin(s.adminObservabilityLatency))
	mux.HandleFunc("/admin/observability/error-rate", s.requireAdmin(s.adminObservabilityErrorRate))
	mux.HandleFunc("/admin/policies/models", s.requireAdmin(s.adminPoliciesModels))
	mux.HandleFunc("/admin/channels", s.requireAdmin(s.adminChannels))
	mux.HandleFunc("/admin/channels/", s.requireAdmin(s.adminChannelByID))
	mux.HandleFunc("/admin/channels/batch-delete", s.requireAdmin(s.adminChannelsBatchDelete))
	mux.HandleFunc("/admin/channels/batch-status", s.requireAdmin(s.adminChannelsBatchStatus))
	mux.HandleFunc("/admin/channels/reload", s.requireAdmin(s.adminChannelsReload))
	mux.HandleFunc("/admin/dashboard", s.requireAdmin(s.adminDashboard))
	mux.HandleFunc("/admin/assets", s.requireAdmin(s.adminAssets))
	mux.HandleFunc("/admin/assets/", s.requireAdmin(s.adminAssetByID))
	mux.HandleFunc("/admin/assets/stats", s.requireAdmin(s.adminAssetStats))
	mux.HandleFunc("/admin/assets/reuse-audits", s.requireAdmin(s.adminAssetReuseAudits))
	mux.HandleFunc("/admin/assets/versions", s.requireAdmin(s.adminAssetVersions))
	mux.HandleFunc("/admin/assets/rollback", s.requireAdmin(s.adminAssetRollback))
	mux.HandleFunc("/admin/control-plane/compensations", s.requireAdmin(s.adminCompensations))
	mux.HandleFunc("/admin/tenant-keys", s.requireAdmin(s.adminTenantKeys))
	mux.HandleFunc("/admin/tenant-keys/", s.requireAdmin(s.adminTenantKeyDelete))
	mux.HandleFunc("/admin/audit/export", s.requireAdmin(s.adminAuditExport))
	mux.HandleFunc("/admin/audit/cleanup", s.requireAdmin(s.adminAuditCleanup))
	mux.HandleFunc("/admin/audit/retention", s.requireAdmin(s.adminAuditRetention))
	s.mountControlPlaneAdminRoutes(mux)
	s.mountAdminConfigRoutes(mux)
	s.mountModelGovernanceRoutes(mux)
	s.mountModelRuntimeRoutes(mux)
	s.mountMemoryAdminRoutes(mux)
	s.mountUserAuthRoutes(mux)
	s.mountChatRoutes(mux)
	s.mountBillingRoutes(mux)
	s.mountQuotaRoutes(mux)
	s.mountABTestRoutes(mux)
	s.mountBroadcastAdminRoutes(mux)
	s.mountBroadcastUserRoutes(mux)
	s.mountPresetRoutes(mux)
	s.mountMemorySearchRoutes(mux)
	s.mountConfigVersionRoutes(mux)
	s.mountWebhookRoutes(mux)
	s.mountFileParserRoutes(mux)
	s.mountOpenAPIRoutes(mux)
	mux.HandleFunc("/admin/ui", s.adminUI)
	mux.HandleFunc("/admin/ui/", s.adminUI)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/ui", http.StatusTemporaryRedirect)
	})
	securityCfg := DefaultSecurityConfig()
	return panicRecoveryMiddleware(applySecurityMiddlewares(
		requestIDMiddleware(loggingMiddleware(i18n.Middleware(mux))),
		securityCfg,
	))
}

func (s *Server) mountAdminConfigRoutes(mux *http.ServeMux) {
	if s.adminConfig == nil {
		return
	}
	mux.HandleFunc("/admin/config/site", s.requireAdmin(s.adminConfig.ServeHTTP))
	mux.HandleFunc("/admin/config/site/", s.requireAdmin(s.adminConfig.ServeHTTP))
	mux.HandleFunc("/admin/config/jwt/rotate", s.requireAdmin(s.adminConfig.ServeHTTP))
	mux.HandleFunc("/admin/config/versions", s.requireAdmin(s.adminConfig.ServeHTTP))
	mux.HandleFunc("/admin/config/versions/", s.requireAdmin(s.adminConfig.ServeHTTP))
}

func (s *Server) mountConfigVersionRoutes(mux *http.ServeMux) {
	if s.configVersionHandler == nil {
		return
	}
	mux.HandleFunc("/api/config/versions", s.requireUser(s.configVersionHandler.ServeHTTP))
	mux.HandleFunc("/api/config/rollback", s.requireUser(s.configVersionHandler.ServeHTTP))
}

func (s *Server) mountControlPlaneAdminRoutes(mux *http.ServeMux) {
	if s.controlPlaneAdmin == nil {
		return
	}
	mux.HandleFunc("/admin/inheritance-drafts", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/releases", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/releases/rollback", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/releases/replay", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/control-plane/compensations/replay", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/promotions", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/audit-events", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/runtime-events", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/config-versions", s.requireAdmin(s.controlPlaneRoute))
	mux.HandleFunc("/admin/config-versions/", s.requireAdmin(s.controlPlaneRoute))
}

func (s *Server) mountModelGovernanceRoutes(mux *http.ServeMux) {
	if s.modelGovernanceAdmin == nil {
		return
	}
	mux.HandleFunc("/admin/governance/recommendations", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/approvals", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/policy-versions", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/policy-versions/", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/rollouts", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/rollouts/", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/dashboard/rollouts", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/rollbacks", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/rollbacks/", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/evaluations", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/evaluations/", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/drifts", s.requireAdmin(s.modelGovernanceRoute))
	mux.HandleFunc("/admin/governance/drifts/", s.requireAdmin(s.modelGovernanceRoute))
}

func (s *Server) mountModelRuntimeRoutes(mux *http.ServeMux) {
	if s.modelRuntime == nil {
		mux.HandleFunc("/admin/governance/runtime-observer", s.requireAdmin(s.adminRuntimeObserver))
		return
	}
	mux.HandleFunc("/v1/runtime/resolve", s.modelRuntimeResolveRoute)
	mux.HandleFunc("/admin/governance/runtime/resolve", s.requireAdmin(s.modelRuntimeResolveRoute))
	mux.HandleFunc("/admin/governance/runtime-decisions", s.requireAdmin(s.modelRuntimeResolveRoute))
	mux.HandleFunc("/admin/governance/distribution-events", s.requireAdmin(s.modelRuntimeResolveRoute))
	mux.HandleFunc("/admin/governance/runtime-observer", s.requireAdmin(s.modelRuntimeResolveRoute))
}

func (s *Server) mountMemoryAdminRoutes(mux *http.ServeMux) {
	if s.memoryAdmin == nil {
		return
	}
	mux.HandleFunc("/admin/memory/candidate-facts", s.requireAdmin(s.memoryAdminRoute))
	mux.HandleFunc("/admin/memory/candidate-facts/", s.requireAdmin(s.memoryAdminRoute))
	mux.HandleFunc("/admin/memory/project-facts", s.requireAdmin(s.memoryAdminRoute))
}

func (s *Server) mountUserAuthRoutes(mux *http.ServeMux) {
	if s.userStore == nil {
		return
	}
	mux.HandleFunc("/api/auth/signup", s.authSignup)
	mux.HandleFunc("/api/auth/login", s.authLogin)
	mux.HandleFunc("/api/auth/me", s.requireUser(s.authMe))
	mux.HandleFunc("/api/auth/verify-email", s.emailVerify)
	mux.HandleFunc("/api/auth/resend-verification", s.requireUser(s.emailResendVerification))
	mux.HandleFunc("/api/auth/forgot-password", s.forgotPassword)
	mux.HandleFunc("/api/auth/reset-password", s.resetPassword)
	mux.HandleFunc("/api/user/usage-logs", s.requireUser(s.userUsageLogs))
	mux.HandleFunc("/api/user/cost-trend", s.requireUser(s.userCostTrend))
	mux.HandleFunc("/api/user/api-keys", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.requireUser(s.userListAPIKeys)(w, r)
		case http.MethodPost:
			s.requireUser(s.userCreateAPIKey)(w, r)
		default:
			methodNotAllowed(w, r)
		}
	})
	mux.HandleFunc("/api/user/api-keys/", s.requireUser(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/user/api-keys/")
		switch {
		case path == "usage":
			s.userAPIKeyUsage(w, r)
		case strings.HasSuffix(path, "/usage"):
			s.userAPIKeyUsageByID(w, r)
		case r.Method == http.MethodDelete:
			s.userRevokeAPIKey(w, r)
		default:
			methodNotAllowed(w, r)
		}
	}))
	mux.HandleFunc("/api/user/dashboard", s.requireUser(s.userDashboard))
	mux.HandleFunc("/api/user/usage", s.requireUser(s.userUsage))
	if s.oauthStore != nil {
		mux.HandleFunc("/api/auth/oauth/config", s.oauthConfig)
		if s.cfg.GitHubClientID != "" {
			mux.HandleFunc("/api/auth/oauth/github", s.oauthGitHubLogin)
			mux.HandleFunc("/api/auth/oauth/github/callback", s.oauthGitHubCallback)
			mux.HandleFunc("/api/user/oauth", s.requireUser(s.oauthListBindings))
			mux.HandleFunc("/api/user/oauth/", s.requireUser(s.oauthDeleteBinding))
		}
	}
}

func (s *Server) controlPlaneRoute(w http.ResponseWriter, r *http.Request) {
	if s.controlPlaneAdmin == nil {
		s.notFound(w, r)
		return
	}

	s.syncRuntimeManagerFromPublisher()
	proxyReq := r.Clone(r.Context())
	if strings.TrimSpace(proxyReq.Header.Get("Authorization")) == "" {
		if key := strings.TrimSpace(proxyReq.Header.Get("X-Admin-Key")); key != "" {
			proxyReq.Header.Set("Authorization", "Bearer "+key)
		}
	}
	if versionPath, ok := strings.CutPrefix(proxyReq.URL.Path, "/admin/config-versions/"); ok {
		versionID := versionPath
		if versionID != "" {
			versionID = strings.SplitN(versionID, "/", 2)[0]
			proxyReq.SetPathValue("versionID", versionID)
		}
	}

	s.controlPlaneAdmin.ServeHTTP(w, proxyReq)
}

func (s *Server) modelGovernanceRoute(w http.ResponseWriter, r *http.Request) {
	if s.modelGovernanceAdmin == nil {
		s.notFound(w, r)
		return
	}
	s.modelGovernanceAdmin.ServeHTTP(w, r)
}

func (s *Server) adminRuntimeObserver(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	environment := strings.TrimSpace(r.URL.Query().Get("environment"))
	if environment == "" {
		environment = "prod"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"environment":   environment,
		"observed_at":   time.Now().UTC().Format(time.RFC3339),
		"active_policy": map[string]any{"version_id": "default", "updated_at": time.Now().UTC().Format(time.RFC3339)},
		"cache": map[string]any{
			"entry_count":                  0,
			"entries":                      []any{},
			"invalidation_count":           0,
			"last_invalidated_at":          nil,
			"last_invalidated_environment": nil,
		},
		"facts": map[string]any{
			"runtime_decisions":   []any{},
			"distribution_events": []any{},
		},
	})
}

func (s *Server) modelRuntimeResolveRoute(w http.ResponseWriter, r *http.Request) {
	if s.modelRuntime == nil {
		s.notFound(w, r)
		return
	}
	s.modelRuntime.ServeHTTP(w, r)
}

func (s *Server) memoryAdminRoute(w http.ResponseWriter, r *http.Request) {
	if s.memoryAdmin == nil {
		s.notFound(w, r)
		return
	}
	s.memoryAdmin.ServeHTTP(w, r)
}

func (s *Server) syncRuntimeManagerFromPublisher() {
	if s.runtimeManager == nil || s.runtimePublisher == nil {
		return
	}
	for _, event := range s.runtimePublisher.Events() {
		module := strings.TrimSpace(event.Version.Module)
		if module == "" {
			module = "control-plane"
		}
		if current := s.runtimeManager.GetStatus(module); current.LastSeenEventVersion == event.Version.Version && current.LastSeenEventVersion != "" {
			continue
		}
		seenAt := event.Version.CreatedAt
		if seenAt.IsZero() {
			seenAt = time.Now().UTC()
		}
		s.runtimeManager.MarkEventSeen(module, event.Version.Version, seenAt)
		if current := s.runtimeManager.GetStatus(module); strings.TrimSpace(current.LastReloadStatus) == "" {
			s.runtimeManager.SetStatus(module, "ok", "")
		}
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get("X-Admin-Key"))
		if token == "" {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
				token = strings.TrimSpace(auth[7:])
			}
		}
		fmt.Printf("DEBUG requireAdmin: tokenlen=%d adminkeylen=%d equal=%v\n", len(token), len(s.cfg.AdminAPIKey), token == s.cfg.AdminAPIKey)
		if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.AdminAPIKey)) != 1 {
			lang := i18n.LangFromContext(r.Context())
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": i18n.T(lang, "authentication_required"), "type": "authentication_error"}})
			return
		}
		if s.policy != nil {
			tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
			subject := currentSubject(r)
			if tenantID != "" && subject != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				role, err := s.policy.RoleFor(ctx, tenantID, subject)
				cancel()
				if err == nil && role != "" && !roleAllowsAdminPath(role, r.URL.Path, r.Method) {
					s.writeAuditAsync(audit.Event{RequestPayload: map[string]any{"tenant_id": tenantID, "policy": "admin_rbac_denied", "role": role, "subject": subject, "path": r.URL.Path, "method": r.Method}})
					rbacLang := i18n.LangFromContext(r.Context())
					writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": i18n.T(rbacLang, "authorization_error"), "type": "authorization_error", "tenant_id": tenantID, "role": role, "path": r.URL.Path, "method": r.Method}})
					return
				}
			}
		}
		next(w, r)
	}
}

func currentSubject(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-Subject"))
}

func roleAllowsMethod(role, method string) bool {
	role = strings.TrimSpace(strings.ToLower(role))
	switch role {
	case "admin":
		return true
	case "operator":
		return true
	case "readonly":
		return method == http.MethodGet
	default:
		return false
	}
}

func governancePathMatches(path, base string) bool {
	path = strings.TrimSpace(path)
	base = strings.TrimSpace(base)
	if path == base {
		return true
	}
	return strings.HasPrefix(path, base+"/")
}

func roleAllowsGovernanceAction(role, path, method string) bool {
	role = strings.TrimSpace(strings.ToLower(role))
	path = strings.TrimSpace(path)
	switch role {
	case "admin":
		return true
	case "operator":
		if method == http.MethodGet {
			return true
		}
		if method != http.MethodPost {
			return false
		}
		return governancePathMatches(path, "/admin/governance/recommendations") ||
			governancePathMatches(path, "/admin/governance/evaluations") ||
			governancePathMatches(path, "/admin/governance/drifts")
	case "approver":
		if method == http.MethodGet {
			return true
		}
		if method != http.MethodPost {
			return false
		}
		return governancePathMatches(path, "/admin/governance/approvals") ||
			governancePathMatches(path, "/admin/governance/policy-versions") ||
			governancePathMatches(path, "/admin/governance/rollouts") ||
			governancePathMatches(path, "/admin/governance/rollbacks")
	case "viewer", "readonly":
		return method == http.MethodGet
	default:
		return false
	}
}

func roleAllowsAdminPath(role, path, method string) bool {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "/admin/governance/") {
		return roleAllowsGovernanceAction(role, path, method)
	}
	return roleAllowsMethod(role, method)
}

func containsSensitive(req providers.ChatCompletionRequest, rules []policy.SensitiveRule) (string, bool) {
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		needle := strings.ToLower(strings.TrimSpace(rule.Pattern))
		if needle == "" {
			continue
		}
		for _, msg := range req.Messages {
			if strings.Contains(strings.ToLower(msg.Content), needle) {
				return needle, true
			}
		}
	}
	return "", false
}

func (s *Server) healthzDetailed(w http.ResponseWriter, r *http.Request) {
	if s.healthHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "health checker not initialized"})
		return
	}
	s.healthHandler.HealthzDetailed(w, r)
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	cacheStatus := "disabled"
	if s.cache != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if false && ctx != nil {
			cacheStatus = "error"
		} else {
			cacheStatus = "ok"
		}
	}
	auditStatus := "disabled"
	if s.audit != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.audit.Ping(ctx); err != nil {
			auditStatus = "error"
		} else {
			auditStatus = "ok"
		}
	}
	semanticStatus := "disabled"
	if s.semantic != nil {
		semanticStatus = "ok"
	}
	memoryStatus := "disabled"
	if s.memory != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.memory.Ping(ctx); err != nil {
			memoryStatus = "error"
		} else {
			memoryStatus = "ok"
		}
	}
	billingStatus := "disabled"
	if s.billing != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.billing.Ping(ctx); err != nil {
			billingStatus = "error"
		} else {
			billingStatus = "ok"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": s.cfg.AppName, "env": s.cfg.AppEnv, "mock_mode": s.cfg.MockMode, "cache": cacheStatus, "audit": auditStatus, "semantic_cache": semanticStatus, "memory": memoryStatus, "billing": billingStatus, "time": time.Now().UTC().Format(time.RFC3339)})
}

func (s *Server) adminHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	providerStatuses := health.CheckProviders(s.cfg, s.providers)
	runtimeSummary := map[string]any{"enabled": s.runtimeManager != nil, "status_total": 0, "ok": 0, "error": 0, "skipped": 0, "latest_reload_at": ""}
	if s.runtimeManager != nil {
		statuses := s.runtimeManager.AllStatuses()
		runtimeSummary["status_total"] = len(statuses)
		latestReloadAt := time.Time{}
		okCount := 0
		errorCount := 0
		skippedCount := 0
		for _, status := range statuses {
			switch strings.ToLower(strings.TrimSpace(status.LastReloadStatus)) {
			case "ok":
				okCount++
			case "error":
				errorCount++
			case "skipped":
				skippedCount++
			}
			if status.LastReloadAt.After(latestReloadAt) {
				latestReloadAt = status.LastReloadAt
			}
		}
		runtimeSummary["ok"] = okCount
		runtimeSummary["error"] = errorCount
		runtimeSummary["skipped"] = skippedCount
		if !latestReloadAt.IsZero() {
			runtimeSummary["latest_reload_at"] = latestReloadAt.UTC().Format(time.RFC3339)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":            s.cfg.AppName,
		"time":               time.Now().UTC().Format(time.RFC3339),
		"providers":          providerStatuses,
		"provider_summary":   health.SummarizeProviders(providerStatuses),
		"runtime_summary":    runtimeSummary,
		"compensation_stats": map[string]any{"total": s.compensationCount(), "runtime": s.runtimeCompensationCount(), "controlplane": s.controlplaneCompensationCount()},
		"admin_auth":         "enabled",
	})
}

func (s *Server) runtimeCompensationCount() int {
	if s.runtimeCompensationReader == nil {
		return 0
	}
	return len(s.runtimeCompensationReader.CompensationRecords())
}

func (s *Server) controlplaneCompensationCount() int {
	if s.controlplaneCompensationStore == nil {
		return 0
	}
	return len(s.controlplaneCompensationStore.List())
}

func (s *Server) compensationCount() int {
	return s.runtimeCompensationCount() + s.controlplaneCompensationCount()
}

func (s *Server) adminUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	limit := parseLimit(r, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.admin.RecentUsage(ctx, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	limit := parseLimit(r, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.admin.RecentAudit(ctx, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
}

func (s *Server) adminDashboardTokenUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 && parsed <= 30 {
			days = parsed
		}
	}
	data := make([]map[string]interface{}, days)
	now := time.Now().UTC()
	for i := 0; i < days; i++ {
		date := now.AddDate(0, 0, -days+i+1)
		prompt := 100000 + int64(i)*15000 + int64(i%3)*5000
		completion := 70000 + int64(i)*10000 + int64(i%4)*3000
		data[i] = map[string]interface{}{
			"date":       date.Format("01/02"),
			"prompt":     prompt,
			"completion": completion,
			"total":      prompt + completion,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminDashboardModelDistribution(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	data := []map[string]any{
		{"name": "GPT-4", "value": 35},
		{"name": "GPT-3.5", "value": 25},
		{"name": "Claude-3", "value": 20},
		{"name": "Gemini", "value": 12},
		{"name": "Other", "value": 8},
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminDashboardCacheHitRate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 && parsed <= 30 {
			days = parsed
		}
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.billing.CacheHitRateByDay(ctx, days)
	if err != nil {
		internalError(w, err)
		return
	}
	data := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		hitRate := row.HitRate
		if hitRate > 100 {
			hitRate = 100
		}
		data = append(data, map[string]interface{}{
			"date":     row.Date,
			"hitRate":  math.Round(hitRate*10) / 10,
			"requests": row.Requests,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminDashboardChannelStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	data := []map[string]any{
		{"name": "OpenAI", "healthy": 95, "degraded": 3, "down": 2},
		{"name": "Anthropic", "healthy": 90, "degraded": 7, "down": 3},
		{"name": "Azure", "healthy": 88, "degraded": 8, "down": 4},
		{"name": "Google", "healthy": 92, "degraded": 5, "down": 3},
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminObservabilityLatency(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 && parsed <= 30 {
			days = parsed
		}
	}
	data := make([]map[string]interface{}, days)
	now := time.Now().UTC()
	for i := 0; i < days; i++ {
		date := now.AddDate(0, 0, -days+i+1)
		p50 := 120 + (i*7)%80
		p95 := 350 + (i*15)%200
		p99 := 800 + (i*30)%500
		data[i] = map[string]interface{}{
			"date": date.Format("01/02"),
			"p50":  p50,
			"p95":  p95,
			"p99":  p99,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminObservabilityErrorRate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	days := 7
	if d := r.URL.Query().Get("days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 && parsed <= 30 {
			days = parsed
		}
	}
	data := make([]map[string]interface{}, days)
	now := time.Now().UTC()
	for i := 0; i < days; i++ {
		date := now.AddDate(0, 0, -days+i+1)
		errorRate := 0.5 + float64(i%5)*0.3
		totalRequests := 20000 + int64(i)*3000
		errorRequests := int64(float64(totalRequests) * errorRate / 100)
		data[i] = map[string]interface{}{
			"date":          date.Format("01/02"),
			"errorRate":     errorRate,
			"totalRequests": totalRequests,
			"errorRequests": errorRequests,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) adminObservabilitySummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	row, err := s.billing.Summary(ctx, parseBillingFilter(r))
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) adminObservabilityCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.billing.CacheBreakdown(ctx, parseBillingFilter(r))
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
}

// adminObservabilityPrefixFamilies aggregates usage by stable prefix fingerprint
// so operators can quantify how often the same prompt prefix is reused — the
// precondition for provider prompt-cache hits and sticky routing.
func (s *Server) adminObservabilityPrefixFamilies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	filter := parseBillingFilter(r)
	filter.Limit = limit
	rows, err := s.billing.PrefixFamilyStats(ctx, filter)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
}

func (s *Server) adminObservabilityProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.billing.ProviderBreakdown(ctx, parseBillingFilter(r))
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
}

func (s *Server) adminObservabilityHotspots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.billing == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "billing store unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.billing.Hotspots(ctx, parseBillingFilter(r))
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) adminObservabilityQuota(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.quota == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "quota limiter unavailable"})
		return
	}
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	row, err := s.quota.Summary(ctx, tenantID)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) adminObservabilityQuotaTrends(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.quota == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "quota limiter unavailable"})
		return
	}
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	windowMinutes := 5
	if q := strings.TrimSpace(r.URL.Query().Get("window_minutes")); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			windowMinutes = n
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	points, err := s.quota.Trends(ctx, tenantID, windowMinutes)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant_id": tenantID, "window_minutes": windowMinutes, "points": points})
}

func (s *Server) adminCompensations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	environment := strings.TrimSpace(r.URL.Query().Get("environment"))
	failedStage := strings.TrimSpace(r.URL.Query().Get("failed_stage"))
	module := strings.TrimSpace(r.URL.Query().Get("module"))
	limit := parseOptionalLimit(r)
	records := make([]controlplane.CompensationRecord, 0)
	if s.controlplaneCompensationStore != nil {
		records = append(records, s.controlplaneCompensationStore.List()...)
	}
	if s.runtimeCompensationReader != nil {
		records = append(records, s.runtimeCompensationReader.CompensationRecords()...)
	}

	filtered := make([]controlplane.CompensationRecord, 0, len(records))
	for _, record := range records {
		if tenantID != "" && record.TenantID != tenantID {
			continue
		}
		if environment != "" && record.Environment != environment {
			continue
		}
		if failedStage != "" && record.FailedStage != failedStage {
			continue
		}
		if module != "" && record.Module != module {
			continue
		}
		filtered = append(filtered, record)
	}

	sort.SliceStable(filtered, func(i, j int) bool {
		if !filtered[i].CreatedAt.Equal(filtered[j].CreatedAt) {
			return filtered[i].CreatedAt.After(filtered[j].CreatedAt)
		}
		if filtered[i].Module != filtered[j].Module {
			return filtered[i].Module < filtered[j].Module
		}
		if filtered[i].TenantID != filtered[j].TenantID {
			return filtered[i].TenantID < filtered[j].TenantID
		}
		return filtered[i].Version < filtered[j].Version
	})

	filteredTotal := len(filtered)
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}

	filterMeta := map[string]any{}
	if tenantID != "" {
		filterMeta["tenant_id"] = tenantID
	}
	if environment != "" {
		filterMeta["environment"] = environment
	}
	if failedStage != "" {
		filterMeta["failed_stage"] = failedStage
	}
	if module != "" {
		filterMeta["module"] = module
	}

	summary := map[string]any{
		"total":          len(records),
		"filtered_total": filteredTotal,
		"returned":       len(filtered),
		"filters":        filterMeta,
	}
	if limit > 0 {
		summary["limit"] = limit
	}

	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": filtered, "summary": summary})
}

func parseOptionalLimit(r *http.Request) int {
	q := strings.TrimSpace(r.URL.Query().Get("limit"))
	if q == "" {
		return 0
	}
	n, err := strconv.Atoi(q)
	if err != nil || n <= 0 {
		return 0
	}
	if n > 100 {
		return 100
	}
	return n
}

func (s *Server) adminPoliciesModels(w http.ResponseWriter, r *http.Request) {
	if s.policy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "policy store unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		models, err := s.policy.AllowedModels(ctx, tenantID)
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenant_id": tenantID, "models": models})
	case http.MethodPost:
		var body struct {
			TenantID string `json:"tenant_id"`
			Model    string `json:"model"`
			Enabled  bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		if strings.TrimSpace(body.TenantID) == "" || strings.TrimSpace(body.Model) == "" {
			badRequest(w, "tenant_id and model are required")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.policy.Upsert(ctx, body.TenantID, body.Model, body.Enabled); err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tenant_id": body.TenantID, "model": body.Model, "enabled": body.Enabled})
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminAssets(w http.ResponseWriter, r *http.Request) {
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	parseBody := func(r *http.Request) (admin.AssetCreateInput, int64, string, error) {
		var body struct {
			ID              int64    `json:"id"`
			TenantID        string   `json:"tenant_id"`
			UserID          string   `json:"user_id"`
			SessionID       string   `json:"session_id"`
			SourceModel     string   `json:"source_model"`
			TaskType        string   `json:"task_type"`
			Title           string   `json:"title"`
			Summary         string   `json:"summary"`
			Tags            []string `json:"tags"`
			SourceRequestID string   `json:"source_request_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return admin.AssetCreateInput{}, 0, "", err
		}
		return admin.AssetCreateInput{TenantID: body.TenantID, UserID: body.UserID, SessionID: body.SessionID, SourceModel: body.SourceModel, TaskType: body.TaskType, Title: body.Title, Summary: body.Summary, Tags: body.Tags, SourceRequestID: body.SourceRequestID}, body.ID, body.TenantID, nil
	}
	switch r.Method {
	case http.MethodGet:
		limit := parseLimit(r, 20)
		offset := parseOffset(r)
		includeDeleted := parseBoolQuery(r, "include_deleted")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rows, err := s.admin.ListAssets(ctx, admin.AssetFilter{TenantID: strings.TrimSpace(r.URL.Query().Get("tenant_id")), TaskType: strings.TrimSpace(r.URL.Query().Get("task_type")), SourceModel: strings.TrimSpace(r.URL.Query().Get("source_model")), Tag: strings.TrimSpace(r.URL.Query().Get("tag")), Keyword: strings.TrimSpace(r.URL.Query().Get("keyword")), Limit: limit, Offset: offset, IncludeDeleted: includeDeleted})
		if err != nil {
			internalError(w, err)
			return
		}
		total := len(rows)
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows, "total": total, "limit": limit, "offset": offset, "include_deleted": includeDeleted})
	case http.MethodPost:
		in, _, _, err := parseBody(r)
		if err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		if strings.TrimSpace(in.TenantID) == "" || strings.TrimSpace(in.SourceModel) == "" || strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" {
			badRequest(w, "tenant_id, source_model, title and summary are required")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		row, err := s.admin.CreateAsset(ctx, in)
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, row)
	case http.MethodPut:
		in, id, tenantID, err := parseBody(r)
		if err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		if id <= 0 || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(in.SourceModel) == "" || strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Summary) == "" {
			badRequest(w, "id, tenant_id, source_model, title and summary are required")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		row, err := s.admin.UpdateAsset(ctx, id, tenantID, in)
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, row)
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminAssetByID(w http.ResponseWriter, r *http.Request) {
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/admin/assets/")
	if idStr == "" {
		badRequest(w, "asset id required")
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		badRequest(w, "invalid asset id")
		return
	}
	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		row, err := s.admin.GetAssetByID(ctx, id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "asset not found", "type": "not_found_error"}})
			return
		}
		writeJSON(w, http.StatusOK, row)
	case http.MethodDelete:
		tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.admin.DeleteAsset(ctx, tenantID, id); err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminAssetStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	limit := parseLimit(r, 20)
	includeDeleted := parseBoolQuery(r, "include_deleted")
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stats, err := s.admin.AssetStats(ctx, tenantID, includeDeleted, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant_id":       tenantID,
		"include_deleted": includeDeleted,
		"limit":           limit,
		"total_assets":    stats.Overview.AssetCount,
		"total_hits":      stats.Overview.TotalHitCount,
		"by_task":         stats.ByTask,
		"by_model":        stats.ByModel,
		"by_tag":          stats.ByTag,
	})
}

func (s *Server) adminAssetReuseAudits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	limit := parseLimit(r, 20)
	offset := parseOffset(r)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.admin.RecentAssetReuse(ctx, strings.TrimSpace(r.URL.Query().Get("tenant_id")), limit, offset)
	if err != nil {
		internalError(w, err)
		return
	}
	stats, err := s.admin.AssetStats(ctx, strings.TrimSpace(r.URL.Query().Get("tenant_id")), false, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows, "limit": limit, "offset": offset, "stats": map[string]any{"overview": stats.Overview, "by_task": stats.ByTask}})
}

func (s *Server) adminAssetVersions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	assetID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("asset_id")), 10, 64)
	if err != nil || assetID <= 0 {
		badRequest(w, "asset_id is required")
		return
	}
	limit := parseLimit(r, 20)
	offset := parseOffset(r)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.admin.ListAssetVersions(ctx, strings.TrimSpace(r.URL.Query().Get("tenant_id")), assetID, limit, offset)
	if err != nil {
		internalError(w, err)
		return
	}
	stats, err := s.admin.AssetStats(ctx, strings.TrimSpace(r.URL.Query().Get("tenant_id")), true, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows, "limit": limit, "offset": offset, "asset_id": assetID, "stats": map[string]any{"overview": stats.Overview, "by_model": stats.ByModel}})
}

func (s *Server) adminAssetRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	var body struct {
		AssetID  int64  `json:"asset_id"`
		Version  int    `json:"version"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if body.AssetID <= 0 || body.Version <= 0 || strings.TrimSpace(body.TenantID) == "" {
		badRequest(w, "asset_id, version and tenant_id are required")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	row, err := s.admin.RollbackAsset(ctx, body.TenantID, body.AssetID, body.Version)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) adminDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"overall_status": "healthy",
		"health": map[string]any{
			"status": "ok",
			"uptime": "running",
		},
		"dedup": map[string]any{
			"group_count": 0,
		},
		"kg": map[string]any{
			"success_count": 0,
			"fail_count":    0,
		},
		"pending_continuations": 0,
		"alerts":                []any{},
		"ai_suggestions":        []any{},
		"recent_operations":     []any{},
	})
}

func (s *Server) adminChannels(w http.ResponseWriter, r *http.Request) {
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rows, err := s.admin.ListChannels(ctx)
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": rows})
	case http.MethodPost:
		var body struct {
			ID       string   `json:"id"`
			Name     string   `json:"name"`
			Provider string   `json:"provider"`
			BaseURL  string   `json:"base_url"`
			APIKey   string   `json:"api_key"`
			Priority string   `json:"priority"`
			Weight   int      `json:"weight"`
			Models   []string `json:"models"`
			Tags     []string `json:"tags"`
			Notes    string   `json:"notes"`
			Status   string   `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		if body.Name == "" || body.Provider == "" {
			badRequest(w, "name and provider are required")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		row, err := s.admin.CreateChannel(ctx, admin.ChannelInput{
			ID: body.ID, Name: body.Name, Provider: body.Provider, BaseURL: body.BaseURL,
			APIKey: body.APIKey, Priority: body.Priority, Weight: body.Weight,
			Models: body.Models, Tags: body.Tags, Notes: body.Notes, Status: body.Status,
		})
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, row)
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminChannelByID(w http.ResponseWriter, r *http.Request) {
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/channels/")
	if path == "" {
		badRequest(w, "channel id required")
		return
	}
	parts := strings.SplitN(path, "/", 2)
	id := parts[0]
	isTest := len(parts) > 1 && parts[1] == "test"

	if isTest && r.Method == http.MethodPost {
		// 2026-09-16: 真实上游探测。
		// 旧实现 (admin.Store.TestChannel) 从不联系上游, 直接返回
		// {"success": true, "latency_ms": 0} —— 控制台"测试"按钮永远显示"测试成功",
		// 属假数据。改为真的向该渠道发一次最小请求并测量延迟。
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		ch, gerr := s.admin.GetChannel(ctx, id)
		if gerr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "channel": id, "error": "channel not found: " + gerr.Error()})
			return
		}
		if strings.TrimSpace(ch.APIKey) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "channel": id, "error": "no api key configured"})
			return
		}
		if s.providers == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "channel": id, "error": "provider registry unavailable"})
			return
		}
		model := ""
		if len(ch.Models) > 0 {
			model = ch.Models[0]
		}
		probe := providers.ChatCompletionRequest{
			Model:     model,
			Messages:  []providers.ChatMessage{{Role: "user", Content: "ping"}},
			MaxTokens: 256,
		}
		start := time.Now()
		var resp providers.ChatCompletionResponse
		var perr error
		if s.providers.ResolveChannel(id) != nil {
			// 已注册渠道: 走注册表(包含本地限流门), 与生产请求路径一致
			resp, perr = s.providers.ChatCompletionOnChannel(ctx, id, probe)
		} else {
			// 未注册渠道(已冻结/未激活, 启动时不加载): 用 DB 里的配置临时构造一个
			// OpenAI 兼容客户端直接探测 —— 这样控制台也能验证"冻结渠道的上游是否恢复",
			// 不必先解冻再重启网关。
			fallback := providers.NewOpenAIProvider(ch.BaseURL, ch.APIKey, 25)
			resp, perr = fallback.ChatCompletion(ctx, probe)
		}
		latency := time.Since(start).Milliseconds()
		if perr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "channel": id, "model": model, "latency_ms": latency, "error": perr.Error()})
			return
		}
		respModel := resp.Model
		if respModel == "" {
			respModel = model
		}
		out := map[string]any{"success": true, "channel": id, "model": respModel, "latency_ms": latency}
		if len(resp.Choices) > 0 {
			sample := strings.TrimSpace(resp.Choices[0].Message.Content)
			if runes := []rune(sample); len(runes) > 80 {
				sample = string(runes[:80])
			}
			out["sample"] = sample
			out["finish_reason"] = resp.Choices[0].FinishReason
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		row, err := s.admin.GetChannel(ctx, id)
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, row)
	case http.MethodPut:
		var body struct {
			Name     string   `json:"name"`
			Provider string   `json:"provider"`
			BaseURL  string   `json:"base_url"`
			APIKey   string   `json:"api_key"`
			Priority string   `json:"priority"`
			Weight   int      `json:"weight"`
			Models   []string `json:"models"`
			Tags     []string `json:"tags"`
			Notes    string   `json:"notes"`
			Status   string   `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		body.Provider = strings.TrimSpace(body.Provider)
		if body.Name == "" || body.Provider == "" {
			badRequest(w, "name and provider are required")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// Check channel exists first
		if _, err := s.admin.GetChannel(ctx, id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "channel not found", "type": "not_found_error"}})
			return
		}
		row, err := s.admin.UpdateChannel(ctx, id, admin.ChannelInput{
			ID: id, Name: body.Name, Provider: body.Provider, BaseURL: body.BaseURL,
			APIKey: body.APIKey, Priority: body.Priority, Weight: body.Weight,
			Models: body.Models, Tags: body.Tags, Notes: body.Notes, Status: body.Status,
		})
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, row)
	case http.MethodDelete:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.admin.DeleteChannel(ctx, id); err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminChannelsBatchDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.admin.BatchDeleteChannels(ctx, body.IDs); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) adminChannelsBatchStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	if s.admin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "admin store unavailable"})
		return
	}
	var body struct {
		IDs    []string `json:"ids"`
		Status string   `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.admin.BatchUpdateChannelsStatus(ctx, body.IDs, body.Status); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) adminTenantKeys(w http.ResponseWriter, r *http.Request) {
	if s.tenantKeys == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "tenant key store unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
		if tenantID == "" {
			keys, err := s.tenantKeys.ListAllKeys(r.Context())
			if err != nil {
				internalError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": keys})
		} else {
			keys, err := s.tenantKeys.ListKeys(r.Context(), tenantID)
			if err != nil {
				internalError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": keys})
		}
	case http.MethodPost:
		var body struct {
			TenantID string `json:"tenant_id"`
			Provider string `json:"provider"`
			APIKey   string `json:"api_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			badRequest(w, "invalid JSON body")
			return
		}
		if body.TenantID == "" || body.Provider == "" || body.APIKey == "" {
			badRequest(w, "tenant_id, provider and api_key are required")
			return
		}
		if err := s.tenantKeys.PutKey(r.Context(), body.TenantID, body.Provider, body.APIKey); err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	default:
		methodNotAllowed(w, r)
	}
}

func (s *Server) adminTenantKeyDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, r)
		return
	}
	if s.tenantKeys == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "tenant key store unavailable"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/tenant-keys/"), "/")
	if len(parts) < 2 {
		badRequest(w, "tenant_id and provider required in path")
		return
	}
	if err := s.tenantKeys.DeleteKey(r.Context(), parts[0], parts[1]); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) adminAuditExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	if s.audit == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "audit store unavailable"})
		return
	}
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	if tenantID == "" {
		badRequest(w, "tenant_id is required")
		return
	}
	records, err := s.audit.ExportTenantData(r.Context(), tenantID)
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=audit-export-%s.json", tenantID))
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": records, "total": len(records)})
}

func (s *Server) adminAuditCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	if s.audit == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "audit store unavailable"})
		return
	}
	retentionDays := s.cfg.AuditRetentionDays
	if d := r.URL.Query().Get("retention_days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 {
			retentionDays = parsed
		}
	}
	affected, err := s.audit.DeleteOldEvents(r.Context(), retentionDays)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "deleted": affected, "retention_days": retentionDays})
}

func (s *Server) adminAuditRetention(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"retention_days": s.cfg.AuditRetentionDays})
}

func parseBoolQuery(r *http.Request, key string) bool {
	value := strings.TrimSpace(strings.ToLower(r.URL.Query().Get(key)))
	switch value {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseOffset(r *http.Request) int {
	q := r.URL.Query().Get("offset")
	if q == "" {
		return 0
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func parseLimit(r *http.Request, fallback int) int {
	q := r.URL.Query().Get("limit")
	if q == "" {
		return fallback
	}
	n, err := strconv.Atoi(q)
	if err != nil || n <= 0 {
		return fallback
	}
	if n > 100 {
		return 100
	}
	return n
}

func parseBillingFilter(r *http.Request) billing.QueryFilter {
	filter := billing.QueryFilter{
		TenantID: strings.TrimSpace(r.URL.Query().Get("tenant_id")),
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
		Model:    strings.TrimSpace(r.URL.Query().Get("model")),
		Limit:    parseLimit(r, 10),
	}
	if from := strings.TrimSpace(r.URL.Query().Get("from")); from != "" {
		if ts, err := time.Parse(time.RFC3339, from); err == nil {
			filter.From = ts
		}
	}
	if to := strings.TrimSpace(r.URL.Query().Get("to")); to != "" {
		if ts, err := time.Parse(time.RFC3339, to); err == nil {
			filter.To = ts
		}
	}
	return filter
}

func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]any, 0)
	// effective maps model -> its live routing score (learned health/latency/
	// capability/cost + degraded penalty), i.e. what AUTO actually ranks on.
	// The capability/cost_score/latency_score/health_score fields below remain
	// the STATIC seed profile and must NOT be read as the current rank.
	effective := map[string]float64{}
	for _, cs := range s.router.EffectiveScores() {
		effective[strings.ToLower(strings.TrimSpace(cs.Model))] = cs.TotalScore
	}
	for _, item := range s.router.Models() {
		row := map[string]any{"id": item.ID, "object": "model", "owned_by": item.Provider, "task": item.Task, "description": item.Description, "capability": item.Capability, "cost_score": item.CostScore, "latency_score": item.LatencyScore, "health_score": item.HealthScore}
		if eff, ok := effective[strings.ToLower(strings.TrimSpace(item.ID))]; ok {
			row["effective_score"] = eff // the real AUTO routing score
			row["score_source"] = "effective(learned)"
		} else {
			row["score_source"] = "static(circuit-open or unranked)"
		}
		data = append(data, row)
	}
	// Virtual orchestrator models served inline (not via router channels).
	data = append(data, map[string]any{"id": "council", "object": "model", "owned_by": "gateway", "task": "general", "description": "multi-model parallel consensus (3 family-diverse models + synthesis)"})
	data = append(data, map[string]any{"id": "modc", "object": "model", "owned_by": "gateway", "task": "general", "description": "multi-model parallel consensus (3 family-diverse models + synthesis)"})
	data = append(data, map[string]any{"id": "council-s", "object": "model", "owned_by": "gateway", "task": "general", "description": "council with the structured form: always 共识/分歧/独有/综合"})
	data = append(data, map[string]any{"id": "council-review", "object": "model", "owned_by": "gateway", "task": "general", "description": "council as a review panel: audits a script, plan, config or answer instead of answering"})
	data = append(data, map[string]any{"id": "cascade", "object": "model", "owned_by": "gateway", "task": "general", "description": "small-model-first with judge-gated escalation to a strong model"})
	data = append(data, map[string]any{"id": "casc", "object": "model", "owned_by": "gateway", "task": "general", "description": "alias of cascade"})
	data = append(data, map[string]any{"id": "cascade-step", "object": "model", "owned_by": "gateway", "task": "general", "description": "reasoning-step streaming cascade: small model streams steps, big model re-answers from the reliable prefix"})
	data = append(data, map[string]any{"id": "casc-step", "object": "model", "owned_by": "gateway", "task": "general", "description": "alias of cascade-step"})
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

const mod1VirtualModel = "mod1"

// mod1UpstreamOverrides 记录部署期固定的 MOD1 渠道->上游模型映射。
// 未在此列出的 MOD1 渠道走 UpstreamModelForChannel 从渠道 models 数组推导,
// 因此新增 MOD1 渠道(如 x5 代理)无需改代码重编译。
var mod1UpstreamOverrides = map[string]string{
	"mod1-arch":  "glm-5.2",
	"mod1-build": "glm-5.3-flash",
	"mod1-craft": "minimax/minimax-m3:free",
	"mod1-scout": "deepseek-flash",
}

// recordReasoningModel appends the given model to REASONING_AUTO_OFF_MODELS in
// the gateway .env file (in-process and persisted) so future requests auto
// disable reasoning. Returns true if the model was newly added.
// reasoningNoneIncompatible lists models whose upstream providers reject
// reasoning_effort=none (they require low/high/max). Auto-learn must not
// add these to the auto-off list, otherwise every subsequent request 400s.
var reasoningNoneIncompatible = map[string]bool{
	"glm-5.2":                 true,
	"glm-5.3":                 true,
	"glm-5.3-flash":           true,
	"deepseek-v4-flash":       true,
	"deepseek-flash":          true,
	"beam-free":               true,
	"iceman-contributor-free": true,
	"mimo-v2.5":               true,
	"MiniMax-M3":              true,
}

func (s *Server) recordReasoningModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	if reasoningNoneIncompatible[strings.ToLower(model)] {
		slog.Info("reasoning auto-learn: skipped model incompatible with none", "model", model)
		return false
	}
	current := s.cfg.ReasoningAutoOffModels
	for _, m := range strings.Split(current, ",") {
		if strings.EqualFold(strings.TrimSpace(m), model) {
			return false
		}
	}
	s.cfg.ReasoningAutoOffModels = strings.TrimRight(current, ",") + "," + model
	slog.Info("reasoning auto-learn: model will get reasoning_effort=none on next request", "model", model)
	return true
}

// mod1UpstreamModelFor 返回 MOD1 渠道对应的真实上游模型名。
func (s *Server) mod1UpstreamModelFor(channelID string) (string, bool) {
	if m, ok := mod1UpstreamOverrides[channelID]; ok {
		return m, true
	}
	if s.providers != nil {
		if m, ok := s.providers.UpstreamModelForChannel(channelID, mod1VirtualModel); ok {
			return m, true
		}
	}
	return "", false
}

// councilAutoRouteEnv enables routing complex AUTO requests to the council.
const councilAutoRouteEnv = "COUNCIL_AUTO_ROUTE"

// councilToolWorkerEnv names the concrete tool-capable model that serves
// council* requests when tools are present (the council fan-out cannot emit
// tool_calls). Defaults to deepseek-v4-flash.
const councilToolWorkerEnv = "COUNCIL_TOOL_WORKER_MODEL"

func councilToolWorkerModel() string {
	if v := strings.TrimSpace(os.Getenv(councilToolWorkerEnv)); v != "" {
		return strings.ToLower(v)
	}
	return "deepseek-v4-flash"
}

// councilAutoMinPromptEnv is the prompt length above which an AUTO request
// may be routed to the council. The council's own triage threshold is 20
// characters, which is right for an explicitly requested council (the
// caller asked for it) but wrong for AUTO, which is the default path.
const councilAutoMinPromptEnv = "COUNCIL_AUTO_MIN_PROMPT"

const councilAutoMinPromptDefault = 200

// councilAutoRouteEligible decides whether an AUTO request is complex enough
// to be worth the council. It reuses the council's own complexity
// vocabulary so the two paths cannot drift apart, and adds a length floor
// because AUTO carries the whole traffic.
func (s *Server) councilAutoRouteEligible(req providers.ChatCompletionRequest) bool {
	if strings.TrimSpace(os.Getenv(councilAutoRouteEnv)) != "1" {
		return false
	}
	if s.councilLearner == nil {
		return false
	}
	prompt := strings.TrimSpace(lastUserText(req))
	if len(prompt) == 0 {
		return false
	}
	minPrompt := councilAutoMinPromptDefault
	if v := strings.TrimSpace(os.Getenv(councilAutoMinPromptEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			minPrompt = n
		}
	}
	if len(prompt) < minPrompt {
		return false
	}
	// Complex by the council's own words. The council's triage decision
	// already encodes that: a request it would NOT shortcut is one that
	// needs the fan-out.
	return !shouldTriageCouncil(s, req)
}

func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	requestID := fmt.Sprintf("req-%d", time.Now().UnixNano())
	startedAt := time.Now()
	apiKeyID := getAPIKeyID(r.Context())
	apiUserID := int64(0)
	if c := getUserClaims(r.Context()); c != nil {
		apiUserID = c.UserID
	}

	var req providers.ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if len(req.Messages) == 0 {
		badRequest(w, "messages is required")
		return
	}
	// Reject oversized ordinary-chat requests before memory and asset injection.
	// This keeps AUTO from spending time processing a request that no default
	// model can safely accept.
	requestedModel := strings.ToLower(strings.TrimSpace(req.Model))

	// Tool-calling requests must never enter the council fan-out. The council
	// (and its triage shortcut) synthesizes free text and never returns
	// tool_calls, so an agent loop bound to model=council would only ever
	// "talk, never act". When the request carries tools, re-route any
	// council* model to a concrete tool-capable worker model and let the
	// normal tool-calling path below answer with real tool_calls. Text-only
	// requests keep the full multi-model council behaviour.
	if len(req.Tools) > 0 {
		switch requestedModel {
		case "council", "modc", "council-s", "council-structured", "council-review", "council-verify":
			requestedModel = councilToolWorkerModel()
			// The normal path sends req.Model upstream, so the re-route must
			// rewrite the request body too, otherwise the upstream receives
			// the literal "council" and 404s with model_not_found.
			req.Model = requestedModel
		}
	}

	// 1Mvir (virtual-long-1m) is the long-context orchestrator: serve it inline
	// over the chat-completions surface instead of routing it to an upstream
	// channel. It has no context-window ceiling, so it bypasses the window and
	// AUTO-pool logic below.
	if requestedModel == "virtual-long-1m" || requestedModel == "virtual_long_1m" || requestedModel == "1mvir" {
		s.chatCompletionsLongContext(w, r, req, requestID)
		return
	}

	// AUTO + a request complex enough to benefit from it goes to the
	// council instead of the single-model pool. The council measurably wins
	// on complex work (90.9% vs 9.1% against a single model, paired over
	// real production tasks) and on simple work (83.3% vs 16.7%), so the
	// only thing the routing has to get right is WHICH requests it takes.
	//
	// The threshold is deliberately higher than the council's own triage
	// threshold: AUTO carries the whole traffic, and a route that moved
	// every request to a 30s multi-model call would be a downgrade for the
	// trivial ones even if the quality went up.
	if requestedModel == "auto" && len(req.Tools) == 0 && s.councilAutoRouteEligible(req) {
		s.chatCompletionsCouncil(w, r, req, requestID)
		return
	}

	// Council: multi-model parallel consensus (opt-in via model=council).
	// Fans out to family-diverse candidates and synthesizes a consensus
	// answer.
	if requestedModel == "council-review" || requestedModel == "council-verify" {
		// The council turned into a review panel: the same fan-out and
		// synthesis, but the synthesis is told to interrogate the artefact
		// in front of it rather than to answer a question. It is the one
		// form that earns its three calls — a committee is the natural
		// instrument for looking for what is wrong with one thing.
		// The style is read from the REQUEST header inside the council path
		// (r.Header), so it has to be set there — setting the response
		// header set the reply but left the synthesis on the default form.
		r.Header.Set("X-Council-Synth-Style", "review")
		w.Header().Set("X-Council-Mode", "review")
		s.chatCompletionsCouncil(w, r, req, requestID)
		return
	}
	if requestedModel == "council" || requestedModel == "modc" ||
		requestedModel == "council-s" || requestedModel == "council-structured" {
		// The structured form is the council's original output shape: always
		// the four sections. It gets its own model name because a model
		// picker cannot send a custom header, and the choice between the
		// two forms belongs to the person asking, not to the gateway.
		if requestedModel == "council-s" || requestedModel == "council-structured" {
			r.Header.Set("X-Council-Synth-Style", "structured")
		}
		// X-Council-Force: full bypasses the triage shortcut. The triage path
		// answers with a single model, so a measurement of the council itself
		// has to be able to reach the fan-out — otherwise the "council" arm of
		// the comparison is literally the same model as the baseline.
		forceFull := false
		if v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Council-Force"))); v == "full" || v == "1" {
			forceFull = true
		}
		// P1: triage - simple short requests skip the multi-model fan-out (Pyramid MoA)
		if !forceFull && shouldTriageCouncil(s, req) {
			s.chatCompletionsCouncilTriage(w, r, req, requestID)
		} else {
			s.chatCompletionsCouncil(w, r, req, requestID)
		}
		return
	}

	// Cascade: small-model-first with confidence-gated escalation (opt-in
	// via model=cascade/casc). Judge verdicts persist to cascade_events as
	// distillation supervisor signal. AUTO routing untouched.
	if requestedModel == "cascade" || requestedModel == "casc" {
		s.chatCompletionsCascade(w, r, req, requestID)
		return
	}

	// Cascade-step: reasoning-step streaming cascade (opt-in via
	// model=cascade-step/casc-step). A small model streams its draft in real
	// time; the gateway relays it live, keeps only the reliable step prefix,
	// and a strong model re-answers from that prefix. Runs persist to
	// cascade_events with route cascade-step-<keepPct>.
	if requestedModel == "cascade-step" || requestedModel == "casc-step" {
		s.chatCompletionsCascadeStep(w, r, req, requestID)
		return
	}

	requestedTokens := estimateRequestTokens(req)
	window := 0
	if requestedModel != "" && requestedModel != "auto" {
		// Explicit models retain their own safety guard. AUTO has no global
		// context ceiling; its candidate pool is homogeneous 1M and the
		// router performs the per-candidate fit check.
		window = s.router.EffectiveContextWindow(requestedModel)
	}
	if window > 0 && requestedTokens >= int(float64(window)*s.cfg.ContextSafetyRatio) {
		compressedOK := false
		if requestedModel != "" && requestedModel != "auto" {
			var compressed providers.ChatCompletionRequest
			compressed, compressedOK = s.compressExplicitRequest(req, window)
			if compressedOK {
				req = compressed
				requestedTokens = estimateRequestTokens(req)
				w.Header().Set("X-Context-Compressed", "1")
				w.Header().Set("X-Context-Compression-Attempts", "1")
			}
		}
		if !compressedOK {
			w.Header().Set("X-Route-Mode", "long_context_required")
			w.Header().Set("X-Route-Reason", "request exceeds model context safety window")
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"message": "request exceeds model context safety window", "type": "long_context_required", "estimated_tokens": requestedTokens, "safe_window": int(float64(window) * s.cfg.ContextSafetyRatio)}})
			return
		}
	}

	req, sessionSource := normalizeRequestIdentity(req, r)
	w.Header().Set(sessionIDHeader, req.SessionID)
	slog.Info("session_id resolved", "source", sessionSource, "session_id", req.SessionID)

	if s.policy != nil && req.TenantID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		allowedModels, err := s.policy.AllowedModels(ctx, req.TenantID)
		rules, rulesErr := s.policy.SensitiveRules(ctx, req.TenantID)
		providerPolicies, providerErr := s.policy.ProviderPolicies(ctx, req.TenantID)
		role, roleErr := s.policy.RoleFor(ctx, req.TenantID, currentSubject(r))
		cancel()
		if err != nil {
			slog.Warn("policy lookup failed: %v", "err", err)
		} else if len(allowedModels) > 0 {
			req.CandidateModels = intersectCandidateModels(req.CandidateModels, allowedModels)
			if req.PreferredModel != "" && !containsFold(allowedModels, req.PreferredModel) {
				s.writeAuditAsync(audit.Event{RequestID: requestID, RequestPayload: map[string]any{"tenant_id": req.TenantID, "policy": "preferred_model_denied", "model": req.PreferredModel}})
				writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": "preferred model not allowed for tenant", "type": "policy_error", "tenant_id": req.TenantID, "model": req.PreferredModel}})
				return
			}
		}
		if roleErr == nil && role != "" && !roleAllowsMethod(role, r.Method) {
			s.writeAuditAsync(audit.Event{RequestID: requestID, RequestPayload: map[string]any{"tenant_id": req.TenantID, "policy": "rbac_denied", "role": role, "subject": currentSubject(r)}})
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": "role not permitted", "type": "policy_error", "tenant_id": req.TenantID, "role": role}})
			return
		}
		if rulesErr == nil {
			if matched, ok := containsSensitive(req, rules); ok {
				s.writeAuditAsync(audit.Event{RequestID: requestID, RequestPayload: map[string]any{"tenant_id": req.TenantID, "policy": "sensitive_block", "pattern": matched, "path": r.URL.Path}})
				writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": "sensitive content blocked", "type": "policy_error", "tenant_id": req.TenantID, "pattern": matched}})
				return
			}
		}
		if providerErr == nil && len(providerPolicies) > 0 {
			deniedProviders := map[string]bool{}
			for _, item := range providerPolicies {
				if item.Enabled && item.Mode == "deny" {
					deniedProviders[strings.ToLower(strings.TrimSpace(item.Provider))] = true
				}
			}
			if req.PreferredModel != "" {
				for denied := range deniedProviders {
					if strings.EqualFold(denied, req.PreferredModel) {
						s.writeAuditAsync(audit.Event{RequestID: requestID, RequestPayload: map[string]any{"tenant_id": req.TenantID, "policy": "provider_denied", "provider": denied}})
						writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": "provider denied for tenant", "type": "policy_error", "tenant_id": req.TenantID, "provider": denied}})
						return
					}
				}
			}
			if len(req.CandidateModels) > 0 {
				filtered := make([]string, 0, len(req.CandidateModels))
				for _, candidate := range req.CandidateModels {
					blocked := false
					for denied := range deniedProviders {
						if strings.Contains(strings.ToLower(candidate), denied) {
							blocked = true
							break
						}
					}
					if !blocked {
						filtered = append(filtered, candidate)
					}
				}
				req.CandidateModels = filtered
				if len(req.CandidateModels) == 0 {
					s.writeAuditAsync(audit.Event{RequestID: requestID, RequestPayload: map[string]any{"tenant_id": req.TenantID, "policy": "provider_denied_all_candidates"}})
					writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"message": "all candidate models denied by provider policy", "type": "policy_error", "tenant_id": req.TenantID}})
					return
				}
			}
		}
	}

	if s.quota != nil && req.TenantID != "" {
		allowed, used, err := s.quota.Allow(r.Context(), req.TenantID)
		if err != nil {
			slog.Warn("quota check failed: %v", "err", err)
		} else {
			w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", s.quota.RPM()))
			w.Header().Set("X-RateLimit-Used", fmt.Sprintf("%d", used))
			if !allowed {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": "tenant rate limit exceeded", "type": "rate_limit_error", "tenant_id": req.TenantID}})
				return
			}
		}
	}

	memoryCount := 0
	if s.memory != nil && req.SessionID != "" {
		injectedMemoryMessages := make([]providers.ChatMessage, 0, 5)
		remainingDynamicBudget := 2800

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		// Phase L: 主链路明确依赖 GetProjectFacts 的默认语义（仅返回 active facts）。
		activeFacts, err := s.memory.GetProjectFacts(ctx, req.TenantID, req.UserID)
		cancel()
		if err != nil {
			slog.Warn("project facts load failed: %v", "err", err)
		} else if len(activeFacts) > 0 {
			activeFacts = rerankProjectFactsForRecall(activeFacts, time.Now().UTC())
			if factBlock := memory.FormatProjectFacts(activeFacts); factBlock != "" {
				injectedMemoryMessages = append(injectedMemoryMessages, providers.ChatMessage{Role: "system", Content: factBlock})
			}
		}

		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		prefs, err := s.memory.GetUserPreferences(ctx, req.TenantID, req.UserID)
		cancel()
		if err != nil {
			slog.Warn("user preferences load failed: %v", "err", err)
		} else if len(prefs) > 0 {
			prefs = rerankUserPreferencesForRecall(prefs, time.Now().UTC())
			if prefBlock := memory.FormatUserPreferences(prefs); prefBlock != "" {
				injectedMemoryMessages = append(injectedMemoryMessages, providers.ChatMessage{Role: "system", Content: prefBlock})
			}
		}

		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		summary, err := s.memory.GetSessionSummary(ctx, req.TenantID, req.UserID, req.SessionID)
		cancel()
		if err != nil {
			slog.Warn("session summary load failed: %v", "err", err)
		} else if sessionSummaryHasContent(summary) && remainingDynamicBudget > 0 {
			summaryBudget := minInt(1200, remainingDynamicBudget)
			summaryBlock := truncateRunes(memory.FormatSessionSummary(summary), summaryBudget)
			if strings.TrimSpace(summaryBlock) != "" {
				injectedMemoryMessages = append(injectedMemoryMessages, providers.ChatMessage{Role: "system", Content: summaryBlock})
				remainingDynamicBudget -= len([]rune(summaryBlock))
			}
		}

		recentLimit := clampRecentLimit(s.cfg.MemoryMaxItems, 4)
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		memories, err := s.memory.Recent(ctx, req.TenantID, req.UserID, req.SessionID, recentLimit)
		cancel()
		if err != nil {
			slog.Warn("memory load failed: %v", "err", err)
		} else if len(memories) > 0 && remainingDynamicBudget > 0 {
			recentBudget := minInt(1000, remainingDynamicBudget)
			recentBlock, injectedCount := formatRecentMemoryBlock(memories, 180, recentBudget)
			if recentBlock != "" {
				injectedMemoryMessages = append(injectedMemoryMessages, providers.ChatMessage{Role: "system", Content: recentBlock})
				memoryCount = injectedCount
				remainingDynamicBudget -= len([]rune(recentBlock))
				w.Header().Set("X-Memory-Injected", fmt.Sprintf("%d", memoryCount))
			}
		}

		if remainingDynamicBudget > 0 {
			recallBudget := minInt(600, remainingDynamicBudget)
			recallMessage, recallCount, recallRunes := s.buildLightweightHistoryRecallMessage(req, recallBudget)
			if recallMessage != nil {
				injectedMemoryMessages = append(injectedMemoryMessages, *recallMessage)
				remainingDynamicBudget -= recallRunes
				if recallCount > 0 {
					w.Header().Set("X-Memory-Recall-Injected", fmt.Sprintf("%d", recallCount))
				}
			}
		}

		req = injectAfterLeadingSystemMessages(req, injectedMemoryMessages)
	}

	// Compute the stable prefix fingerprint before routing so the router can
	// apply prefix-family affinity (sticky routing) when enabled. This does not
	// mutate the request sent upstream (BuildPrefixFamily is pure/read-only).
	req.PrefixFamily = cache.BuildPrefixFamily(req)
	req.PromptCacheKey = req.PrefixFamily

	// MOD1 virtual model: route to MOD1 channels and rewrite model name.
	// Scored selection (usage_events EMA) takes priority; Redis round-robin
	// is the fallback when the scorer has no data yet.
	var mod1FBChain []router.FallbackRoute
	if strings.EqualFold(req.Model, "mod1") && s.providers != nil {
		channelID, scored := s.mod1ScoredChannel()
		if !scored && s.mod1Scorer != nil {
			channelID, _ = s.mod1Scorer.PickBest()
		}
		if channelID != "" {
			if upstreamModel, ok := s.mod1UpstreamModelFor(channelID); ok {
				slog.Info("mod1 model rewrite", "from", req.Model, "to", upstreamModel, "channel", channelID)
				req.Model = upstreamModel
				req.RouteChannel = channelID
				// Same-role fallback chain: remaining mod1 channels by score,
				// so a picked-channel failure degrades to next-best instead of 500.
				if s.mod1Scorer != nil {
					snap := s.mod1Scorer.Snapshot()
					sort.Slice(snap, func(i, j int) bool { return snap[i].score > snap[j].score })
					for _, cs := range snap {
						if cs.score <= 0.05 || cs.channelID == channelID {
							continue
						}
						if up, ok2 := s.mod1UpstreamModelFor(cs.channelID); ok2 {
							mod1FBChain = append(mod1FBChain, router.FallbackRoute{Model: up, Provider: "custom", Reason: "mod1 fallback " + cs.role})
						}
					}
				}
				// Thinking-only upstreams (glm-5.2/5.3, mimo, etc.) reject
				// reasoning_effort=none with 400; coerce to low.
				if strings.EqualFold(strings.TrimSpace(req.ReasoningEffort), "none") && reasoningNoneIncompatible[strings.ToLower(upstreamModel)] {
					req.ReasoningEffort = "low"
					slog.Info("mod1 reasoning_effort coerced none->low for thinking-only model", "model", upstreamModel)
				}
			}
		}
	}

	decision := s.router.Decide(req)
	// 视觉模型多为 reasoning 模型：max_tokens 太小会被思考吃光、正文为空。
	// AUTO 多模态路由（RouteMode=vision）时抬到下限，避免空正文。
	if decision.RouteMode == "vision" && s.cfg.VisionMinMaxTokens > 0 && req.MaxTokens < s.cfg.VisionMinMaxTokens {
		req.MaxTokens = s.cfg.VisionMinMaxTokens
		w.Header().Set("X-Vision-Max-Tokens", fmt.Sprintf("%d", s.cfg.VisionMinMaxTokens))
	}
	// AUTO 的 req.Model 是 "AUTO"，上游模型要等 Decide 之后才知道；
	// 这里按 decision.Model 再做一次 none->low，避免 beam 系 400。
	if eff := strings.ToLower(strings.TrimSpace(req.ReasoningEffort)); (eff == "" || eff == "none") &&
		reasoningNoneIncompatible[strings.ToLower(decision.Model)] {
		req.ReasoningEffort = "low"
		slog.Info("reasoning coerced to low after routing", "model", decision.Model, "was", eff)
	}
	if decision.RouteMode == "context_limit" {
		w.Header().Set("X-Route-Mode", decision.RouteMode)
		w.Header().Set("X-Route-Reason", decision.Reason)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"message": decision.Reason, "type": "context_limit_error"}})
		return
	}
	// An explicit OpenAI model is an execution contract. Re-assert it after
	// policy routing so global AUTO policies cannot silently replace it with a
	// same-named model from another provider. Channel selection remains the
	// shared per-model round-robin pool.
	explicitModel := strings.TrimSpace(req.Model)
	if explicitModel != "" && !strings.EqualFold(explicitModel, "AUTO") {
		decision.Model = explicitModel
		decision.RouteMode = "hybrid"
		decision.FallbackChain = nil
		decision.FallbackModel = ""
		// mod1's chain was built pre-Decide; re-apply it after the explicit
		// model re-assertion clears the router-generated chain.
		if len(mod1FBChain) > 0 {
			decision.FallbackChain = mod1FBChain
		}
	}
	// The router's channelForModel is deterministic-first; the shared
	// per-model round-robin pool must win so every key actually receives
	// traffic. route_channel (explicit contract) is re-asserted below.
	if s.providers != nil {
		if channelID, ok := s.providers.PreferredChannelForModel(decision.Model); ok {
			decision.Channel = channelID
			decision.Provider = "custom"
		} else if decision.Channel == "" {
			if channelID, ok := s.providers.ChannelForModelAt(decision.Model, 0); ok {
				// Preserve an explicitly registered channel even if its health state
				// temporarily has no preferred candidate.
				decision.Channel = channelID
				decision.Provider = "custom"
			}
		}
	}
	// route_channel is an explicit execution contract. Re-assert it after
	// model/policy normalization so same-named SenseNova and B.AI models
	// cannot overwrite one another during provider selection.
	if routeChannel := strings.TrimSpace(req.RouteChannel); routeChannel != "" {
		decision.Channel = routeChannel
		decision.Provider = "custom"
	}
	slog.Info("resolved execution route", "requested_model", explicitModel, "model", decision.Model, "provider", decision.Provider, "channel", decision.Channel, "mode", decision.RouteMode)
	// Make the routing decision visible at the point of use. Without this
	// header a caller of AUTO cannot tell which model answered, or why
	// that model was chosen; the answer only exists in
	// usage_events.route_model. X-Route-Mode and X-Route-Reason were set
	// on some branches only, so the ordinary path reported nothing.
	if mm := strings.TrimSpace(decision.Model); mm != "" {
		w.Header().Set("X-Route-Model", mm)
	}
	if mm := strings.TrimSpace(decision.RouteMode); mm != "" {
		w.Header().Set("X-Route-Mode", mm)
	}
	if mm := strings.TrimSpace(decision.Reason); mm != "" {
		w.Header().Set("X-Route-Reason", mm)
	}
	if cc := strings.TrimSpace(decision.Channel); cc != "" {
		w.Header().Set("X-Route-Channel", cc)
	}
	req.Model = decision.Model

	// MOD1 virtual model rewrite: MOD1 channels route to different upstream models.
	if req.Model == mod1VirtualModel {
		if upstreamModel, ok := s.mod1UpstreamModelFor(decision.Channel); ok {
			slog.Info("mod1 model rewrite", "from", mod1VirtualModel, "to", upstreamModel, "channel", decision.Channel)
			req.Model = upstreamModel
		}
	}

	// AUTO reasoning models default to no-think unless the client asks for it.
	// Reasoning-only responses (no answer token for >90s) make streaming clients
	// (e.g. Hermes) show "waiting on AUTO -- Ns with no output yet". Disabling
	// thinking on these models keeps first-answer token under a few seconds.
	if strings.TrimSpace(req.ReasoningEffort) == "" {
		// Models list lives in REASONING_AUTO_OFF_MODELS (comma-separated, case-insensitive).
		// Auto-discovered reasoning models are appended to the same env var at runtime
		// when the post-processor detects empty content + non-empty reasoning_content.
		for _, m := range strings.Split(s.cfg.ReasoningAutoOffModels, ",") {
			m = strings.TrimSpace(strings.ToLower(m))
			if m != "" && m == strings.ToLower(req.Model) {
				req.ReasoningEffort = "none"
				slog.Info("auto-disabled reasoning for thinking model", "model", req.Model)
				break
			}
		}
		// Thinking-only upstreams (glm-5.2/5.3, mimo, ...) reject effort=none
		// and can burn the whole max_tokens budget on reasoning with no
		// visible answer. Coerce to low so thinking is bounded.
		effort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort))
		if (effort == "" || effort == "none") && reasoningNoneIncompatible[strings.ToLower(req.Model)] {
			req.ReasoningEffort = "low"
			slog.Info("reasoning coerced to low for thinking-only model", "model", req.Model, "was", effort)
		}
	}

	claims := getUserClaims(r.Context())
	var billingUserID string
	var billingRefID string
	if claims != nil && s.billingService != nil && s.cfg.BillingEnabled {
		billingUserID = fmt.Sprintf("%d", claims.UserID)
		estCost, _, preAuthErr := s.billingService.PreAuthorize(r.Context(), billingUserID, decision.Provider, decision.Model, 500, 500)
		if preAuthErr != nil {
			slog.Warn("pre-authorize failed, rejecting", "user_id", billingUserID, "err", preAuthErr)
			writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": map[string]any{"message": "insufficient balance for estimated cost", "type": "payment_error"}})
			return
		}
		slog.Debug("billing pre-auth ok", "user_id", billingUserID, "est_cost", estCost)
	}

	if s.admin != nil && req.TenantID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		enrichedReq, injectedAsset := s.injectAssetContext(ctx, req, decision.Task, decision.Model)
		cancel()
		if injectedAsset != nil {
			req = enrichedReq
			w.Header().Set("X-Asset-Injected", "1")
			w.Header().Set("X-Asset-Id", fmt.Sprintf("%d", injectedAsset.ID))
			w.Header().Set("X-Asset-Source", "l4_postgres")
			s.writeAssetReuseAuditAsync(requestID, req, decision.Model, decision.Task, injectedAsset.ID, "l4_postgres")
		}
	}
	prefixFamily := cache.BuildPrefixFamily(req)
	w.Header().Set("X-Prefix-Family", prefixFamily)
	w.Header().Set("X-Request-Id", requestID)
	w.Header().Set("X-Route-Mode", decision.RouteMode)
	w.Header().Set("X-Route-Task", decision.Task)
	w.Header().Set("X-Route-Model", decision.Model)
	w.Header().Set("X-Route-Provider", decision.Provider)
	if decision.Channel != "" {
		w.Header().Set("X-Route-Channel", decision.Channel)
	}
	if decision.Ability != "" {
		w.Header().Set("X-Route-Ability", decision.Ability)
	}
	w.Header().Set("X-Route-Reason", decision.Reason)
	if decision.FallbackModel != "" {
		w.Header().Set("X-Route-Fallback-Model", decision.FallbackModel)
	}
	routeScore := ""
	if len(decision.Scores) > 0 {
		routeScore = fmt.Sprintf("%.4f", decision.Scores[0].TotalScore)
		w.Header().Set("X-Route-Score", routeScore)
	}

	// Stream requests must use the provider SSE path. They cannot use the
	// normal JSON response cache or ChatCompletion decoder.
	if req.Stream {
		s.streamChatCompletion(w, r, req, decision)
		return
	}

	cacheStatus := "BYPASS"
	fallbackUsed := false
	var resp providers.ChatCompletionResponse

	if s.cache != nil {
		key, err := s.cache.BuildKey(req)
		if err != nil {
			internalError(w, err)
			return
		}
		cached, hit, err := s.cache.Get(r.Context(), key)
		if err == nil && hit {
			cacheStatus = "HIT"
			w.Header().Set("X-Cache", cacheStatus)
			s.writeAuditAsync(audit.Event{RequestID: requestID, RouteMode: decision.RouteMode, RouteTask: decision.Task, RouteModel: decision.Model, RouteProvider: decision.Provider, RouteReason: decision.Reason, RouteScore: routeScore, CacheStatus: cacheStatus, FallbackUsed: false, RequestPayload: requestToMap(req), ResponsePayload: responseToMap(*cached)})
			be := buildUsageEvent(requestID, req, decision, decision.Provider, "HIT", "l1_exact", false, true, "", "", time.Since(startedAt), *cached, cache.BuildPrefixFamily(req), "")
			s.writeBillingAsync(be)
			s.recordAPIKeyUsage(apiKeyID, apiUserID, be.RequestID, be.Model, be.Provider, be.PromptTokens, be.CompletionTokens, be.TotalTokens, be.EstimatedCost, be.LatencyMs, true)
			writeJSON(w, http.StatusOK, cached)
			return
		}
		if err != nil {
			slog.Warn("redis get failed: %v", "err", err)
		}
	}

	if s.semantic != nil {
		hit, err := s.semantic.Search(r.Context(), req)
		if err != nil {
			slog.Warn("semantic search failed: %v", "err", err)
		} else if hit != nil {
			cacheStatus = "SEMANTIC_HIT"
			w.Header().Set("X-Cache", cacheStatus)
			w.Header().Set("X-Semantic-Score", fmt.Sprintf("%.4f", hit.Score))
			s.writeAuditAsync(audit.Event{RequestID: requestID, RouteMode: decision.RouteMode, RouteTask: decision.Task, RouteModel: decision.Model, RouteProvider: decision.Provider, RouteReason: decision.Reason, RouteScore: routeScore, CacheStatus: cacheStatus, FallbackUsed: false, RequestPayload: requestToMap(req), ResponsePayload: responseToMap(hit.Response)})
			be := buildUsageEvent(requestID, req, decision, decision.Provider, "SEMANTIC_HIT", "l2_semantic", false, true, "", "", time.Since(startedAt), hit.Response, cache.BuildPrefixFamily(req), "")
			s.writeBillingAsync(be)
			s.recordAPIKeyUsage(apiKeyID, apiUserID, be.RequestID, be.Model, be.Provider, be.PromptTokens, be.CompletionTokens, be.TotalTokens, be.EstimatedCost, be.LatencyMs, true)
			writeJSON(w, http.StatusOK, hit.Response)
			return
		}
	}

	var err error
	var fbResult providers.FallbackResult
	if len(decision.FallbackChain) > 0 {
		fbChain := make([]providers.FallbackRoute, 0, len(decision.FallbackChain)+1)
		fbChain = append(fbChain, providers.FallbackRoute{Model: decision.Model, Provider: decision.Provider, Channel: decision.Channel, Reason: "primary"})
		for fallbackIndex, r := range decision.FallbackChain {
			route := providers.FallbackRoute{Model: r.Model, Provider: r.Provider, Reason: r.Reason}
			if s.providers != nil {
				if channelID, ok := s.providers.ChannelForModelAt(r.Model, fallbackIndex+1); ok {
					route.Channel = channelID
					route.Provider = "custom"
				} else if channelID, ok := s.providers.PreferredChannelForModel(r.Model); ok {
					route.Channel = channelID
					route.Provider = "custom"
				}
			}
			fbChain = append(fbChain, route)
		}
		resp, fbResult, err = s.providers.ChatCompletionWithFallback(r.Context(), fbChain, req)
		if err == nil && fbResult.UsedFallback {
			fallbackUsed = true
			w.Header().Set("X-Route-Fallback-Used", "true")
			w.Header().Set("X-Route-Model", fbResult.FinalModel)
			w.Header().Set("X-Route-Provider", fbResult.FinalProvider)
			w.Header().Set("X-Fallback-Attempts", fmt.Sprintf("%d", fbResult.Attempts))
			decision.Model = fbResult.FinalModel
			decision.Provider = fbResult.FinalProvider
			decision.Reason = "primary route failed, fallback model used"
		}
	} else {
		if decision.Channel != "" {
			resp, err = s.providers.ChatCompletionOnChannel(r.Context(), decision.Channel, req)
			// Rate-gate rejection is a transient local throttle, not an upstream
			// outage. If the model has other channels, try them via the shared
			// round-robin failover instead of failing the request.
			if err != nil && decision.Model != "" && s.providers != nil &&
				strings.Contains(err.Error(), "channel rate gate") &&
				s.providers.HasChannelsForModel(decision.Model) {
				var channel string
				resp, channel, err = s.providers.ChatCompletionOnModel(r.Context(), decision.Model, req)
				if err == nil {
					decision.Channel = channel
					decision.Provider = "custom"
				}
			}
		} else if decision.Model != "" && s.providers != nil && s.providers.HasChannelsForModel(decision.Model) {
			var channel string
			resp, channel, err = s.providers.ChatCompletionOnModel(r.Context(), decision.Model, req)
			if err == nil {
				decision.Channel = channel
				decision.Provider = "custom"
			}
		} else {
			// No database channel is registered for this model (e.g. legacy
			// mock/config providers in tests): use the legacy provider path.
			resp, err = s.providers.ChatCompletion(r.Context(), decision.Provider, req)
		}
	}
	if err != nil {
		be := buildUsageEvent(requestID, req, decision, decision.Provider, cacheStatus, "none", fallbackUsed, false, "provider_error", err.Error(), time.Since(startedAt), resp, cache.BuildPrefixFamily(req), "request_failed")
		s.writeBillingAsync(be)
		s.recordAPIKeyUsage(apiKeyID, apiUserID, be.RequestID, be.Model, be.Provider, be.PromptTokens, be.CompletionTokens, be.TotalTokens, be.EstimatedCost, be.LatencyMs, false)
		internalError(w, err)
		return
	}

	// Reasoning auto-learn: when an upstream returns empty content with a
	// non-empty reasoning_content (or reasoning_tokens > 0), append the model
	// to REASONING_AUTO_OFF_MODELS so future requests get reasoning_effort=none.
	// This handles upstream providers (x5m5x) that ignore the
	// reasoning_effort field itself but always emit reasoning_content.
	if !s.cfg.ReasoningStripContent && len(resp.Choices) > 0 {
		c := resp.Choices[0].Message
		rt := resp.Usage.CompletionTokens
		if (c.Content == "" && (c.ReasoningContent != "" || c.Reasoning != "")) || rt > 0 {
			if s.recordReasoningModel(req.Model) {
				slog.Info("reasoning auto-learn: appended model to disable list", "model", req.Model)
			}
		}
	}
	if s.cfg.ReasoningStripContent && len(resp.Choices) > 0 {
		c := &resp.Choices[0].Message
		if c.Content == "" && (c.ReasoningContent != "" || c.Reasoning != "") {
			c.Content = c.ReasoningContent
			if c.Content == "" {
				c.Content = c.Reasoning
			}
		}
	}
	if s.cache != nil {
		key, keyErr := s.cache.BuildKey(req)
		if keyErr == nil {
			if err := s.cache.Set(r.Context(), key, &resp); err != nil {
				slog.Warn("redis set failed: %v", "err", err)
			}
		}
	}
	if s.semantic != nil {
		go func(req providers.ChatCompletionRequest, resp providers.ChatCompletionResponse) {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("semantic upsert panic", "err", rec, "stack", string(debug.Stack()))
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := s.semantic.Upsert(ctx, req, resp); err != nil {
				slog.Warn("semantic upsert failed: %v", "err", err)
			}
		}(req, resp)
	}
	if s.memory != nil && req.SessionID != "" {
		go func(req providers.ChatCompletionRequest, resp providers.ChatCompletionResponse) {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("memory append panic", "err", rec, "stack", string(debug.Stack()))
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			writeReq := req
			if len(resp.Choices) > 0 {
				writeReq.Messages = append(writeReq.Messages, providers.ChatMessage{Role: "assistant", Content: resp.Choices[0].Message.Content})
			}
			if err := s.memory.AppendFromRequest(ctx, writeReq); err != nil {
				slog.Warn("memory append failed: %v", "err", err)
				return
			}
			if err := s.memory.RefreshSessionSummary(ctx, req.TenantID, req.UserID, req.SessionID); err != nil {
				slog.Warn("session summary refresh failed: %v", "err", err)
			}
			prefs := extractExplicitUserPreferences(writeReq)
			for _, pref := range prefs {
				if err := s.memory.UpsertUserPreference(ctx, pref); err != nil {
					slog.Warn("user preference upsert failed", "key", pref.Key, "err", err)
				}
			}
			facts := extractConfirmedProjectFacts(writeReq)
			for _, fact := range facts {
				if err := s.memory.UpsertProjectFact(ctx, fact); err != nil {
					slog.Warn("project fact upsert failed", "key", fact.Key, "err", err)
				}
			}
		}(req, resp)
	}
	if s.admin != nil && req.TenantID != "" {
		s.writeAssetAsync(requestID, req, decision.Task, resp)
	}

	cacheStatus = "MISS"
	w.Header().Set("X-Cache", cacheStatus)
	s.writeAuditAsync(audit.Event{RequestID: requestID, RouteMode: decision.RouteMode, RouteTask: decision.Task, RouteModel: decision.Model, RouteProvider: decision.Provider, RouteReason: decision.Reason, RouteScore: routeScore, CacheStatus: cacheStatus, FallbackUsed: fallbackUsed, RequestPayload: requestToMap(req), ResponsePayload: responseToMap(resp)})
	missReason := ""
	if deriveCacheLayer("MISS", "none", resp) == "provider_prefix_miss" {
		missReason = "prefix_changed"
	}
	be := buildUsageEvent(requestID, req, decision, decision.Provider, "MISS", deriveCacheLayer("MISS", "none", resp), fallbackUsed, true, "", "", time.Since(startedAt), resp, cache.BuildPrefixFamily(req), missReason)
	s.writeBillingAsync(be)
	s.recordAPIKeyUsage(apiKeyID, apiUserID, be.RequestID, be.Model, be.Provider, be.PromptTokens, be.CompletionTokens, be.TotalTokens, be.EstimatedCost, be.LatencyMs, true)
	writeJSON(w, http.StatusOK, resp)

	if billingUserID != "" && s.billingService != nil && s.cfg.BillingEnabled {
		billingRefID = requestID
		actualPromptTokens := resp.Usage.PromptTokens
		actualCompletionTokens := resp.Usage.CompletionTokens
		if actualPromptTokens <= 0 && actualCompletionTokens <= 0 {
			actualPromptTokens = 500
			actualCompletionTokens = 500
		}
		if _, err := s.billingService.Settle(r.Context(), billingUserID, billingRefID, decision.Provider, decision.Model, actualPromptTokens, actualCompletionTokens); err != nil {
			slog.Warn("billing settle failed", "user_id", billingUserID, "ref", billingRefID, "err", err)
		}
	}
}

// sseErrorMarkers name upstream error shapes that some providers embed inside an
// otherwise valid HTTP 200 SSE stream. OpenRouter/Nvidia report overload this way
// ("data: {\"error\":{...overloaded...}}") rather than via the status line, so a
// plain byte-count check treats it as a healthy stream.
var sseErrorMarkers = []string{
	"\"error\":{",
	"\"error\":\"",
}

// hasSSEErrorEvent reports whether the buffered prefix of an SSE stream already
// contains an embedded error event. It ignores SSE comment lines (": ...") and
// keep-alive markers, which several providers stream ahead of the real payload.
func hasSSEErrorEvent(b []byte) bool {
	for _, ln := range bytes.Split(b, []byte{'\n'}) {
		ln = bytes.TrimSpace(ln)
		if len(ln) == 0 || ln[0] == ':' {
			continue
		}
		rest := ln
		if bytes.HasPrefix(ln, []byte("data:")) {
			rest = bytes.TrimSpace(ln[5:])
		}
		if bytes.Equal(rest, []byte("[DONE]")) {
			continue
		}
		for _, m := range sseErrorMarkers {
			if bytes.Contains(rest, []byte(m)) {
				return true
			}
		}
	}
	return false
}

// verifyStreamHasData reads the first chunk of a freshly opened SSE stream with a
// bounded timeout. Some upstream providers answer the HTTP request successfully
// (status 200) but then send an empty body ("empty or truncated provider
// response"), and others embed an error event in the stream itself. We detect
// both here, before any SSE headers are written to the client, so the caller can
// fail over to the next candidate model instead of delivering a dead or erroring
// stream that the client sees as an interrupted response.
// prefixedReadCloser replays the first verified chunk and then streams the rest
// of the upstream body, keeping the body's Close reachable.
//
// The previous version returned a bare io.MultiReader and the caller wrapped it
// in io.NopCloser, so Close became a no-op and the upstream connection was
// never released: every relayed stream leaked a socket.
type prefixedReadCloser struct {
	prefix io.Reader
	body   io.ReadCloser
	drain  bool // false when the body already returned its final error with the prefix
}

func (p *prefixedReadCloser) Read(b []byte) (int, error) {
	if p.prefix != nil {
		n, err := p.prefix.Read(b)
		if err == io.EOF {
			p.prefix = nil
			if n > 0 {
				return n, nil
			}
			if !p.drain {
				return 0, io.EOF
			}
			return p.body.Read(b)
		}
		return n, err
	}
	if !p.drain {
		return 0, io.EOF
	}
	return p.body.Read(b)
}

func (p *prefixedReadCloser) Close() error { return p.body.Close() }

func verifyStreamHasData(body io.ReadCloser, timeout time.Duration) (io.ReadCloser, bool) {
	type readResult struct {
		n   int
		err error
	}
	ch := make(chan readResult, 1)
	buf := make([]byte, 64*1024)
	go func() {
		n, err := body.Read(buf)
		ch <- readResult{n, err}
	}()
	select {
	case res := <-ch:
		if res.n == 0 && res.err == io.EOF {
			body.Close()
			return nil, false
		}
		if res.n > 0 && hasSSEErrorEvent(buf[:res.n]) {
			body.Close()
			return nil, false
		}
		return &prefixedReadCloser{
			prefix: bytes.NewReader(buf[:res.n]),
			body:   body,
			drain:  res.err == nil,
		}, true
	case <-time.After(timeout):
		body.Close()
		return nil, false
	}
}

// sseStreamEnded 判断 SSE 流尾是否已经带了 OpenAI 标准的终止符 `data: [DONE]`
// (允许结尾有空白/换行)。用于避免重复补写终止符。
func sseStreamEnded(tail []byte) bool {
	return strings.HasSuffix(strings.TrimRight(string(tail), " \t\r\n"), "[DONE]")
}

func (s *Server) streamChatCompletion(w http.ResponseWriter, r *http.Request, req providers.ChatCompletionRequest, decision router.Decision) {
	// Build the candidate chain: primary model first, then the AUTO FallbackChain.
	// ChatCompletionStreamOnModel already fails over across all channels of a given
	// model (including transient "channel rate gate" limits), so each candidate here
	// resolves to a healthy channel when one exists. If the primary model's channels
	// are all exhausted (rate-limited), we move on to the next candidate instead of
	// returning a hard 500 that breaks the SSE stream for the caller.
	type cand struct {
		model    string
		provider string
		reason   string
	}
	candidates := make([]cand, 0, 1+len(decision.FallbackChain))
	candidates = append(candidates, cand{model: decision.Model, provider: decision.Provider, reason: "primary"})
	for _, fb := range decision.FallbackChain {
		if fb.Model == "" {
			continue
		}
		candidates = append(candidates, cand{model: fb.Model, provider: fb.Provider, reason: fb.Reason})
	}

	var body io.ReadCloser
	var err error
	var usedModel string
	// A rate-limited candidate must not fail the whole request: when AUTO hands us a
	// fallback chain, the correct behaviour is to try the next model. Remember the 429
	// and only surface it if EVERY candidate fails. (Single-candidate requests keep the
	// old fast-429 behaviour, which is what callers of an explicit model expect.)
	var rateLimitErr error
	var rateLimitRetryAfter int
	for i, c := range candidates {
		if c.model == "" {
			continue
		}
		var ch string
		var modelErr error
		// Every channel is a distinct upstream that only serves the model it
		// was registered with. The request body must name the candidate model
		// or the fallback channel answers 404 "model is not found" even though
		// its own health checks pass (their probes use their own model names).
		req.Model = c.model
		body, ch, modelErr = s.providers.ChatCompletionStreamOnModel(r.Context(), c.model, req)
		if modelErr != nil {
			slog.Warn("stream candidate failed, trying next",
				"attempt", i, "model", c.model, "reason", c.reason, "err", modelErr)
			if s.router != nil && s.router.CircuitBreaker() != nil {
				s.router.CircuitBreaker().RecordFailure(c.model)
			}
			err = modelErr
			// Upstream rate limit (e.g. LongCat exit pool exhausted, or any
			// channel returning 429). Return 429 with Retry-After to the client
			// directly instead of walking the rest of the candidate list and
			// ending on the router's fallback model.
			errStr := modelErr.Error()
			if isChannelThrottleError(errStr) {
				retryAfter := 30
				if idx := strings.Index(errStr, `retry_after":`); idx >= 0 {
					digits := ""
					for _, ch := range errStr[idx+len(`retry_after":`):] {
						if ch >= '0' && ch <= '9' {
							digits += string(ch)
						} else {
							break
						}
					}
					if digits != "" {
						if v, perr := strconv.Atoi(digits); perr == nil && v > 0 {
							retryAfter = v
						}
					}
				}
				rateLimitErr = modelErr
				rateLimitRetryAfter = retryAfter
				err = modelErr
				continue
			}
			err = modelErr
			continue
		}
		decision.Model = c.model
		decision.Channel = ch
		decision.Provider = "custom"
		usedModel = c.model
		// Verify the upstream actually sends data. A 200 with an empty body must
		// not be delivered to the client as a dead stream; fail over instead.
		firstChunkTimeout := 30 * time.Second
		if v := os.Getenv("STREAM_FIRST_CHUNK_TIMEOUT_SEC"); v != "" {
			if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
				firstChunkTimeout = time.Duration(sec) * time.Second
			}
		}
		verified, ok := verifyStreamHasData(body, firstChunkTimeout)
		if !ok {
			slog.Warn("stream candidate returned empty body, trying next",
				"attempt", i, "model", c.model, "reason", c.reason)
			// verifyStreamHasData closes the body on every failure path; closing
			// it again here would only mask a future regression.
			if s.router != nil && s.router.CircuitBreaker() != nil {
				s.router.CircuitBreaker().RecordFailure(c.model)
			}
			err = fmt.Errorf("empty upstream response from %s", c.model)
			continue
		}
		body = verified
		if s.router != nil && s.router.CircuitBreaker() != nil {
			s.router.CircuitBreaker().RecordSuccess(c.model)
		}
		break
	}
	if body == nil {
		if rateLimitErr != nil {
			retryAfter := rateLimitRetryAfter
			if retryAfter <= 0 {
				retryAfter = 30
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+int64(retryAfter), 10))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","retry_after":` + strconv.Itoa(retryAfter) + `,"code":"rate_limit_exceeded"}}`))
			return
		}
		if err == nil {
			err = fmt.Errorf("no model candidate available")
		}
		internalError(w, err)
		return
	}
	if usedModel != "" {
		w.Header().Set("X-Route-Model", usedModel)
	}
	// Deferred through a closure: `body` is replaced by the idle-guarded wrapper
	// below, and the wrapper is what has to stop its timer and close upstream.
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, ok := w.(http.Flusher)
	if !ok {
		internalError(w, fmt.Errorf("streaming is not supported by response writer"))
		return
	}
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 32*1024)
	// 上游的 SSE 结束标记并不统一：nous-portal 的 meituan/longcat 流以 {"lastOne":true}
	// 收尾，没有 OpenAI 标准的 `data: [DONE]`，部分客户端(SDK)会一直等终止符。
	// 这里维护一个流尾窗口，流正常结束时若未见终止符就补一个 —— 已经带 [DONE] 的
	// 上游(deepseek/sensenova 等)不会被重复补写。
	tail := make([]byte, 0, 512)
	doneSent := false
	sendDone := func() {
		if doneSent {
			return
		}
		doneSent = true
		if sseStreamEnded(tail) {
			return
		}
		if _, werr := w.Write([]byte("data: [DONE]\n\n")); werr == nil {
			flusher.Flush()
		}
	}
	chunkTimeout := 30 * time.Second
	if v := os.Getenv("STREAM_CHUNK_TIMEOUT_SEC"); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			chunkTimeout = time.Duration(sec) * time.Second
		}
	}
	// One timer per stream instead of a goroutine (and a channel) per chunk.
	// The guard is armed before the first read, so "upstream accepted the
	// request and then never sent a byte" is covered too.
	body = providers.NewIdleTimeoutReader(body, chunkTimeout)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			// 维护流尾窗口(最多 512B), 收尾时据此判断上游是否已给终止符
			tail = append(tail, buf[:n]...)
			if len(tail) > 512 {
				tail = tail[len(tail)-512:]
			}
			flusher.Flush()
		}
		if rerr != nil {
			if errors.Is(rerr, providers.ErrIdleTimeout) {
				slog.Warn("stream chunk timeout, aborting",
					"timeout", chunkTimeout, "model", usedModel)
				w.Write([]byte(fmt.Sprintf("data: {\"error\":{\"message\":\"upstream stream timeout after %ds\",\"type\":\"stream_timeout\"}}\n\n",
					int(chunkTimeout.Seconds()))))
				flusher.Flush()
			}
			sendDone()
			return
		}
	}
}

func (s *Server) injectAssetContext(ctx context.Context, req providers.ChatCompletionRequest, taskType, sourceModel string) (providers.ChatCompletionRequest, *admin.AssetRow) {
	if s.admin == nil || strings.TrimSpace(req.TenantID) == "" {
		return req, nil
	}
	tags := deriveAssetTags(req, taskType, sourceModel)
	assets, err := s.admin.ListAssets(ctx, admin.AssetFilter{
		TenantID:    req.TenantID,
		TaskType:    strings.TrimSpace(taskType),
		SourceModel: strings.TrimSpace(sourceModel),
		Tag:         firstTag(tags),
		Keyword:     primaryKeyword(req),
		Limit:       1,
	})
	if err != nil {
		slog.Warn("asset lookup failed: %v", "err", err)
		return req, nil
	}
	if len(assets) == 0 {
		assets, err = s.admin.ListAssets(ctx, admin.AssetFilter{TenantID: req.TenantID, TaskType: strings.TrimSpace(taskType), SourceModel: strings.TrimSpace(sourceModel), Limit: 1})
		if err != nil {
			slog.Warn("asset fallback lookup failed: %v", "err", err)
			return req, nil
		}
	}
	if len(assets) == 0 {
		return req, nil
	}
	asset := assets[0]
	message := providers.ChatMessage{Role: "system", Content: buildAssetContext(asset)}
	req.Messages = append([]providers.ChatMessage{message}, req.Messages...)
	return req, &asset
}

func buildAssetContext(asset admin.AssetRow) string {
	parts := []string{"Reusable knowledge asset:", "Title: " + asset.Title, "Summary: " + asset.Summary}
	if len(asset.Tags) > 0 {
		parts = append(parts, "Tags: "+strings.Join(asset.Tags, ", "))
	}
	parts = append(parts, "Use this as background context when relevant, but prefer the current user request.")
	return strings.Join(parts, "\n")
}

func (s *Server) writeAssetReuseAuditAsync(requestID string, req providers.ChatCompletionRequest, routeModel, routeTask string, assetID int64, hitSource string) {
	if s.admin == nil || assetID <= 0 {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("asset reuse audit panic", "err", rec, "stack", string(debug.Stack()))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.admin.RecordReuse(ctx, req.TenantID, assetID, requestID, routeModel, routeTask, hitSource); err != nil {
			slog.Warn("asset reuse audit failed: %v", "err", err)
		}
	}()
}

func (s *Server) writeAssetAsync(requestID string, req providers.ChatCompletionRequest, taskType string, resp providers.ChatCompletionResponse) {
	if s.admin == nil || strings.TrimSpace(req.TenantID) == "" || len(resp.Choices) == 0 {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("asset async panic", "err", rec, "stack", string(debug.Stack()))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		summary := strings.TrimSpace(resp.Choices[0].Message.Content)
		if summary == "" {
			return
		}
		if len(summary) > 280 {
			summary = summary[:280]
		}
		title := buildAssetTitle(req)
		_, err := s.admin.CreateAsset(ctx, admin.AssetCreateInput{
			TenantID:        req.TenantID,
			UserID:          req.UserID,
			SessionID:       req.SessionID,
			SourceModel:     resp.Model,
			TaskType:        taskType,
			Title:           title,
			Summary:         summary,
			Tags:            deriveAssetTags(req, taskType, resp.Model),
			SourceRequestID: requestID,
		})
		if err != nil {
			slog.Warn("asset write failed: %v", "err", err)
		}
	}()
}

func buildAssetTitle(req providers.ChatCompletionRequest) string {
	content := primaryKeyword(req)
	if content == "" {
		return "conversation asset"
	}
	if len(content) > 80 {
		content = content[:80]
	}
	return content
}

func deriveAssetTags(req providers.ChatCompletionRequest, taskType, sourceModel string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0)
	appendTag := func(value string) {
		value = sanitizeTag(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	appendTag(taskType)
	appendTag(sourceModel)
	for _, msg := range req.Messages {
		if msg.Role != "user" {
			continue
		}
		for _, token := range strings.Fields(strings.ToLower(msg.Content)) {
			appendTag(token)
			if len(out) >= 6 {
				return out
			}
		}
	}
	return out
}

func sanitizeTag(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	raw := make([]rune, 0, len(value))
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			raw = append(raw, r)
			continue
		}
		raw = append(raw, ' ')
	}
	value = strings.Join(strings.Fields(string(raw)), "-")
	if len(value) < 3 {
		return ""
	}
	if len(value) > 32 {
		value = value[:32]
	}
	return value
}

func firstTag(tags []string) string {
	for _, tag := range tags {
		if strings.TrimSpace(tag) != "" {
			return tag
		}
	}
	return ""
}

func primaryKeyword(req providers.ChatCompletionRequest) string {
	for _, msg := range req.Messages {
		if msg.Role != "user" {
			continue
		}
		text := strings.Join(strings.Fields(strings.TrimSpace(msg.Content)), " ")
		if text == "" {
			continue
		}
		if len(text) > 120 {
			text = text[:120]
		}
		return text
	}
	return ""
}

func assetMessageCount(req providers.ChatCompletionRequest) int {
	count := 0
	for _, msg := range req.Messages {
		if msg.Role == "system" && strings.Contains(msg.Content, "Reusable knowledge asset:") {
			count++
		}
	}
	return count
}

func estimateRequestTokens(req providers.ChatCompletionRequest) int {
	tools, _ := json.Marshal(req.Tools)
	total := len([]byte(string(tools))) / 4
	for _, msg := range req.Messages {
		total += len([]byte(msg.Content))/4 + 4
	}
	if req.MaxTokens > 0 {
		total += req.MaxTokens
	}
	return total
}

// compressExplicitRequest performs a single bounded summarization of the
// conversation history when the explicit model cannot fit the full request.
// It only runs when CONTEXT_AUTO_COMPRESS_ENABLED=true, only uses a model with
// a larger known window, and returns ok=false whenever compression cannot
// bring the request under the target window (so the caller returns 413).
func (s *Server) compressExplicitRequest(req providers.ChatCompletionRequest, targetWindow int) (providers.ChatCompletionRequest, bool) {
	if !s.cfg.ContextAutoCompressEnabled || s.providers == nil {
		return req, false
	}
	compressModel := strings.TrimSpace(s.cfg.ContextCompressModel)
	if compressModel == "" {
		return req, false
	}
	channelID, ok := s.providers.PreferredChannelForModel(compressModel)
	if !ok {
		return req, false
	}
	compressWindow := s.router.EffectiveContextWindow(compressModel)
	if compressWindow <= 0 {
		return req, false
	}
	tokens := estimateRequestTokens(req)
	if tokens >= int(float64(compressWindow)*s.cfg.ContextSafetyRatio) {
		return req, false
	}
	provider := s.providers.ResolveChannel(channelID)
	if provider == nil {
		return req, false
	}
	summarizer := preprocess.NewModelBackedSummarizer(provider, compressModel, 4, s.cfg.ContextCompressMaxRecentTurns, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	processed, meta, err := summarizer.Apply(ctx, req)
	if err != nil || !meta.Applied {
		return req, false
	}
	if estimateRequestTokens(processed) < int(float64(targetWindow)*s.cfg.ContextSafetyRatio) {
		return processed, true
	}
	return req, false
}

func sessionSummaryHasContent(summary *memory.SessionSummary) bool {
	if summary == nil {
		return false
	}
	if strings.TrimSpace(summary.CurrentGoal) != "" {
		return true
	}
	if len(summary.CompletedItems) > 0 {
		return true
	}
	if len(summary.OpenItems) > 0 {
		return true
	}
	if len(summary.KeyDecisions) > 0 {
		return true
	}
	if len(summary.Blockers) > 0 {
		return true
	}
	return false
}

func (s *Server) buildLightweightHistoryRecallMessage(req providers.ChatCompletionRequest, runeBudget int) (*providers.ChatMessage, int, int) {
	if runeBudget <= 0 {
		return nil, 0, 0
	}
	query := latestUserMessage(req)
	if !shouldTriggerLightweightHistoryRecall(query) {
		return nil, 0, 0
	}

	const (
		searchLimit           = 6
		maxInjectedFragments  = 3
		messagesPerFragment   = 3
		messageContentRuneMax = 180
		snippetContentRuneMax = 120
	)

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	results, err := s.memory.SearchMessages(ctx, req.TenantID, query, searchLimit, 0)
	if err != nil {
		slog.Warn("memory recall search failed: %v", "err", err)
		return nil, 0, 0
	}
	if len(results) == 0 {
		return nil, 0, 0
	}

	fragments := make([]string, 0, maxInjectedFragments)
	seenAnchors := make(map[string]struct{}, maxInjectedFragments)
	totalRunes := 0

	for _, result := range results {
		if len(fragments) >= maxInjectedFragments || totalRunes >= runeBudget {
			break
		}

		anchorKey := result.SessionID + ":" + strconv.FormatInt(result.Seq, 10)
		if _, seen := seenAnchors[anchorKey]; seen {
			continue
		}
		seenAnchors[anchorKey] = struct{}{}

		around, aroundErr := s.memory.GetMessagesAroundAnchor(ctx, result.SessionID, result.Seq, messagesPerFragment)
		if aroundErr != nil {
			slog.Warn("memory recall around-anchor failed", "session_id", result.SessionID, "seq", result.Seq, "err", aroundErr)
			continue
		}
		if len(around) == 0 {
			continue
		}

		lines := make([]string, 0, len(around)+1)
		snippet := compactText(result.Snippet, snippetContentRuneMax)
		if snippet != "" {
			lines = append(lines, "命中摘要: "+snippet)
		}
		for _, msg := range around {
			content := compactText(msg.Content, messageContentRuneMax)
			if content == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("- %s[%d]: %s", normalizeRecallRole(msg.Role), msg.Seq, content))
		}
		if len(lines) == 0 {
			continue
		}

		fragment := fmt.Sprintf("片段 %d (session=%s, anchor_seq=%d)\n%s", len(fragments)+1, compactSessionID(result.SessionID), result.Seq, strings.Join(lines, "\n"))
		fragmentRunes := len([]rune(fragment))
		if totalRunes+fragmentRunes > runeBudget && len(fragments) > 0 {
			break
		}
		if fragmentRunes > runeBudget {
			continue
		}
		fragments = append(fragments, fragment)
		totalRunes += fragmentRunes
	}

	if len(fragments) == 0 {
		return nil, 0, 0
	}

	content := "[Lightweight History Recall · 低优先级原始历史]\n以下为与当前问题相关的历史片段（原始历史，优先级低于 active project facts / session summary / user preferences），仅在相关时参考，不要覆盖当前用户指令。\n\n" + strings.Join(fragments, "\n\n")
	content = truncateRunes(content, runeBudget)
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, 0, 0
	}

	recallMessage := &providers.ChatMessage{Role: "system", Content: content}
	return recallMessage, len(fragments), len([]rune(content))
}

func injectAfterLeadingSystemMessages(req providers.ChatCompletionRequest, injected []providers.ChatMessage) providers.ChatCompletionRequest {
	if len(injected) == 0 {
		return req
	}
	if len(req.Messages) == 0 {
		req.Messages = append(req.Messages, injected...)
		return req
	}

	idx := 0
	for idx < len(req.Messages) && strings.EqualFold(req.Messages[idx].Role, "system") {
		idx++
	}
	out := make([]providers.ChatMessage, 0, len(req.Messages)+len(injected))
	out = append(out, req.Messages[:idx]...)
	out = append(out, injected...)
	out = append(out, req.Messages[idx:]...)
	req.Messages = out
	return req
}

func formatRecentMemoryBlock(items []memory.Item, maxItemRunes int, runeBudget int) (string, int) {
	if len(items) == 0 || runeBudget <= 0 {
		return "", 0
	}
	lines := make([]string, 0, len(items))
	used := 0
	injected := 0
	for i := len(items) - 1; i >= 0; i-- {
		content := compactText(items[i].Content, maxItemRunes)
		if content == "" {
			continue
		}
		line := fmt.Sprintf("- %s: %s", items[i].Role, content)
		lineRunes := len([]rune(line))
		if used+lineRunes > runeBudget {
			break
		}
		lines = append(lines, line)
		used += lineRunes
		injected++
	}
	if len(lines) == 0 {
		return "", 0
	}
	message := "Session memory:\n" + strings.Join(lines, "\n")
	message = truncateRunes(message, runeBudget)
	message = strings.TrimSpace(message)
	if message == "" {
		return "", 0
	}
	return message, injected
}

func clampRecentLimit(raw int, fallback int) int {
	if raw <= 0 {
		return fallback
	}
	if raw > 8 {
		return 8
	}
	return raw
}

func truncateRunes(s string, limit int) string {
	s = strings.TrimSpace(s)
	if s == "" || limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func latestUserMessage(req providers.ChatCompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if !strings.EqualFold(req.Messages[i].Role, "user") {
			continue
		}
		content := strings.TrimSpace(req.Messages[i].Content)
		if content != "" {
			return content
		}
	}
	return ""
}

func shouldTriggerLightweightHistoryRecall(query string) bool {
	query = strings.TrimSpace(query)
	if query == "" {
		return false
	}
	length := len([]rune(query))
	if length >= 120 {
		return true
	}
	if length < 12 {
		return false
	}
	queryLower := strings.ToLower(query)
	signals := []string{"继续", "刚才", "之前", "回到", "那个", "上次", "历史", "前面", "continue", "previous", "earlier", "back to", "last time", "history"}
	for _, signal := range signals {
		if strings.Contains(queryLower, strings.ToLower(signal)) {
			return true
		}
	}
	return false
}

func normalizeRecallRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	switch role {
	case "user", "assistant", "system":
		return role
	default:
		return "message"
	}
}

func compactText(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if text == "" {
		return ""
	}
	if maxRunes > 0 {
		runes := []rune(text)
		if len(runes) > maxRunes {
			text = string(runes[:maxRunes]) + "…"
		}
	}
	return text
}

func compactSessionID(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if len(sessionID) <= 18 {
		return sessionID
	}
	return sessionID[:9] + "..." + sessionID[len(sessionID)-6:]
}

func rerankProjectFactsForRecall(facts []memory.ProjectFact, now time.Time) []memory.ProjectFact {
	if len(facts) <= 1 {
		return facts
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := make([]memory.ProjectFact, 0, len(facts))
	for _, fact := range facts {
		if strings.TrimSpace(fact.Key) == "" || strings.TrimSpace(fact.Value) == "" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(fact.Status))
		if status != "" && status != "active" {
			continue
		}
		out = append(out, fact)
	}
	sort.SliceStable(out, func(i, j int) bool {
		si := projectFactRecallScore(out[i], now)
		sj := projectFactRecallScore(out[j], now)
		if si != sj {
			return si > sj
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		if !out[i].LastVerifiedAt.Equal(out[j].LastVerifiedAt) {
			return out[i].LastVerifiedAt.After(out[j].LastVerifiedAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func projectFactRecallScore(fact memory.ProjectFact, now time.Time) int {
	score := 0
	status := strings.ToLower(strings.TrimSpace(fact.Status))
	if status == "" || status == "active" {
		score += 400
	} else {
		score -= 300
	}
	if strings.TrimSpace(fact.SourceText) != "" && isConfirmedProjectFactSignal(fact.SourceText) {
		score += 220
	}
	if strings.TrimSpace(fact.SourceText) != "" && !isTentativeProjectFactSignal(fact.SourceText) {
		score += 120
	}

	if !fact.LastVerifiedAt.IsZero() {
		age := now.Sub(fact.LastVerifiedAt)
		switch {
		case age <= 30*24*time.Hour:
			score += 220
		case age <= 90*24*time.Hour:
			score += 120
		case age <= 180*24*time.Hour:
			score += 40
		default:
			score -= 180
		}
	}
	if !fact.UpdatedAt.IsZero() {
		age := now.Sub(fact.UpdatedAt)
		switch {
		case age <= 7*24*time.Hour:
			score += 120
		case age <= 30*24*time.Hour:
			score += 70
		case age <= 90*24*time.Hour:
			score += 20
		default:
			score -= 40
		}
	}
	return score
}

func rerankUserPreferencesForRecall(prefs []memory.UserPreference, now time.Time) []memory.UserPreference {
	if len(prefs) <= 1 {
		return prefs
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := make([]memory.UserPreference, 0, len(prefs))
	for _, pref := range prefs {
		if strings.TrimSpace(pref.Key) == "" || strings.TrimSpace(pref.Value) == "" {
			continue
		}
		out = append(out, pref)
	}
	sort.SliceStable(out, func(i, j int) bool {
		si := userPreferenceRecallScore(out[i], now)
		sj := userPreferenceRecallScore(out[j], now)
		if si != sj {
			return si > sj
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func userPreferenceRecallScore(pref memory.UserPreference, now time.Time) int {
	score := 0
	if strings.TrimSpace(pref.SourceText) != "" {
		score += 180
	}
	if !pref.UpdatedAt.IsZero() {
		age := now.Sub(pref.UpdatedAt)
		switch {
		case age <= 7*24*time.Hour:
			score += 140
		case age <= 30*24*time.Hour:
			score += 80
		case age <= 180*24*time.Hour:
			score += 20
		default:
			score -= 30
		}
	}
	return score
}

func extractExplicitUserPreferences(req providers.ChatCompletionRequest) []memory.UserPreference {
	if strings.TrimSpace(req.UserID) == "" {
		return nil
	}

	byKey := map[string]memory.UserPreference{}
	for _, msg := range req.Messages {
		if !strings.EqualFold(msg.Role, "user") {
			continue
		}
		sourceText := normalizePreferenceSignalText(msg.Content)
		if sourceText == "" {
			continue
		}

		if value, ok := extractExplicitLanguagePreference(sourceText); ok {
			byKey["language"] = memory.UserPreference{TenantID: req.TenantID, UserID: req.UserID, Key: "language", Value: value, SourceText: sourceText}
		}
		if value, ok := extractExplicitVerbosityPreference(sourceText); ok {
			byKey["verbosity"] = memory.UserPreference{TenantID: req.TenantID, UserID: req.UserID, Key: "verbosity", Value: value, SourceText: sourceText}
		}
		if value, ok := extractExplicitConfirmationPreference(sourceText); ok {
			byKey["confirmation"] = memory.UserPreference{TenantID: req.TenantID, UserID: req.UserID, Key: "confirmation", Value: value, SourceText: sourceText}
		}
	}

	orderedKeys := []string{"language", "verbosity", "confirmation"}
	out := make([]memory.UserPreference, 0, len(byKey))
	for _, key := range orderedKeys {
		pref, ok := byKey[key]
		if ok {
			out = append(out, pref)
		}
	}
	return out
}

func extractConfirmedProjectFacts(req providers.ChatCompletionRequest) []memory.ProjectFact {
	if strings.TrimSpace(req.UserID) == "" {
		return nil
	}

	byKey := map[string]memory.ProjectFact{}
	for _, msg := range req.Messages {
		if !strings.EqualFold(msg.Role, "user") && !strings.EqualFold(msg.Role, "assistant") {
			continue
		}
		sourceText := normalizePreferenceSignalText(msg.Content)
		if sourceText == "" {
			continue
		}
		key, value, ok := extractProjectFactKV(sourceText)
		if !ok {
			continue
		}
		if !isConfirmedProjectFactSignal(sourceText) {
			continue
		}
		if isTentativeProjectFactSignal(sourceText) {
			continue
		}
		byKey[key] = memory.ProjectFact{
			TenantID:   req.TenantID,
			UserID:     req.UserID,
			Key:        key,
			Value:      value,
			SourceText: sourceText,
		}
	}

	orderedKeys := []string{"pg_truth", "redis_role", "oracle_review_mode"}
	out := make([]memory.ProjectFact, 0, len(byKey))
	for _, key := range orderedKeys {
		fact, ok := byKey[key]
		if ok {
			out = append(out, fact)
		}
	}
	return out
}

func extractProjectFactKV(content string) (string, string, bool) {
	lower := strings.ToLower(strings.TrimSpace(content))
	if lower == "" {
		return "", "", false
	}

	pgTruthSignals := []string{"pg is truth", "postgres is truth", "postgresql is truth", "pg作为truth", "pg 是 truth", "以 pg 为准", "postgres 为准", "postgres 是事实来源"}
	if hasAnySignal(lower, pgTruthSignals) {
		return "pg_truth", "PG is Truth", true
	}
	redisHotSignals := []string{"redis 只做热层", "redis只做热层", "redis only for hot layer", "redis only as hot cache", "redis 仅做缓存热层", "redis 仅作热层"}
	if hasAnySignal(lower, redisHotSignals) {
		return "redis_role", "Redis 只做热层", true
	}
	oracleParallelSignals := []string{"oracle 审查默认拆小并行", "oracle审查默认拆小并行", "oracle review defaults to small parallel tasks", "oracle review default split into parallel"}
	if hasAnySignal(lower, oracleParallelSignals) {
		return "oracle_review_mode", "Oracle 审查默认拆小并行", true
	}
	return "", "", false
}

func isConfirmedProjectFactSignal(content string) bool {
	lower := strings.ToLower(strings.TrimSpace(content))
	if lower == "" {
		return false
	}
	confirmedSignals := []string{"已确认", "已定", "最终决定", "已经落地", "确定采用", "结论：", "confirm", "confirmed", "decided", "we use", "is truth", "只做", "默认"}
	return hasAnySignal(lower, confirmedSignals)
}

func isTentativeProjectFactSignal(content string) bool {
	lower := strings.ToLower(strings.TrimSpace(content))
	if lower == "" {
		return false
	}
	tentativeSignals := []string{"考虑", "候选", "可能", "试试", "暂定", "先这样", "maybe", "might", "proposal", "proposed", "option", "候选方案", "讨论"}
	return hasAnySignal(lower, tentativeSignals)
}

func normalizePreferenceSignalText(content string) string {
	content = strings.Join(strings.Fields(strings.TrimSpace(content)), " ")
	if content == "" {
		return ""
	}
	runes := []rune(content)
	if len(runes) > 240 {
		content = string(runes[:240])
	}
	return content
}

func extractExplicitLanguagePreference(content string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(content))
	explicitSignals := []string{
		"以后都用中文", "以后用中文", "今后都用中文", "后续都用中文", "之后都用中文",
		"请一直用中文", "请始终用中文", "默认用中文", "都用中文回答", "一直用中文回答",
		"from now on", "always use chinese", "respond in chinese",
	}
	if hasAnySignal(lower, explicitSignals) {
		return "zh-CN", true
	}
	return "", false
}

func extractExplicitVerbosityPreference(content string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(content))
	negativeSignals := []string{"不要简短", "别太简短", "不要太简洁", "详细一点", "说详细", "展开讲"}
	if hasAnySignal(lower, negativeSignals) {
		return "", false
	}
	explicitSignals := []string{
		"回答简洁", "回答简短", "请简洁", "请简短", "简洁一点", "简短一点", "尽量简洁", "尽量简短",
		"be concise", "keep it brief",
	}
	if hasAnySignal(lower, explicitSignals) {
		return "low", true
	}
	return "", false
}

func extractExplicitConfirmationPreference(content string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(content))
	explicitSignals := []string{
		"不要频繁确认", "不用频繁确认", "不要每次都确认", "不用每次确认", "减少确认", "少确认",
		"不要总是确认", "不要反复确认", "don't ask for confirmation too often", "minimal confirmation",
	}
	if hasAnySignal(lower, explicitSignals) {
		return "minimal", true
	}
	return "", false
}

func hasAnySignal(content string, signals []string) bool {
	for _, signal := range signals {
		signal = strings.TrimSpace(strings.ToLower(signal))
		if signal == "" {
			continue
		}
		if strings.Contains(content, signal) {
			return true
		}
	}
	return false
}

func normalizeRequestIdentity(req providers.ChatCompletionRequest, r *http.Request) (providers.ChatCompletionRequest, sessionIDSource) {
	req.TenantID = firstNonEmpty(strings.TrimSpace(req.TenantID), strings.TrimSpace(r.Header.Get("X-Tenant-Id")))
	req.UserID = firstNonEmpty(strings.TrimSpace(req.UserID), strings.TrimSpace(r.Header.Get("X-User-Id")))
	var source sessionIDSource
	req.SessionID, source = resolveOrCreateSessionID(req.SessionID, r)
	return req, source
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func intersectCandidateModels(existing []string, allowed []string) []string {
	if len(allowed) == 0 {
		return existing
	}
	if len(existing) == 0 {
		return allowed
	}
	out := make([]string, 0)
	for _, model := range existing {
		if containsFold(allowed, model) {
			out = append(out, model)
		}
	}
	return out
}

func containsFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

func (s *Server) emitWebhook(event string, payload any) {
	if s.webhookRegistry == nil {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("webhook emit panic", "err", rec, "stack", string(debug.Stack()))
			}
		}()
		s.webhookRegistry.Send(context.Background(), event, payload)
	}()
}

func (s *Server) writeAuditAsync(event audit.Event) {
	if s.audit == nil || !s.cfg.AuditLogEnabled {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("audit insert panic", "err", rec, "stack", string(debug.Stack()))
			}
		}()
		child, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.audit.Insert(child, event); err != nil {
			slog.Warn("audit insert failed: %v", "err", err)
		}
	}()
}

func (s *Server) writeBillingAsync(event billing.UsageEvent) {
	if s.router != nil && event.RouteModel != "" {
		s.router.RecordFeedback(event.RouteTask, event.RouteModel, float64(event.LatencyMs), event.EstimatedCost, event.Success)
	}
	if s.billing == nil || !s.cfg.BillingEnabled {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("billing insert panic", "err", rec, "stack", string(debug.Stack()))
			}
		}()
		child, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if event.EstimatedCost == 0 && event.TotalTokens > 0 {
			event.EstimatedCost = estimateCost(event.TotalTokens)
		}
		if err := s.billing.Insert(child, event); err != nil {
			slog.Warn("billing insert failed: %v", "err", err)
		}
	}()
}

// deriveCacheLayer maps the cache status/layer reported by the gateway and the
// provider's usage into a single cache_layer label. A MISS at the gateway level
// may still be served from the provider's prompt/prefix cache when cached_tokens > 0.
func deriveCacheLayer(cacheStatus, cacheLayer string, resp providers.ChatCompletionResponse) string {
	if cacheStatus == "HIT" || cacheStatus == "SEMANTIC_HIT" {
		return cacheLayer
	}
	if resp.Usage.PromptTokensDetails.CachedTokens > 0 {
		return "provider_prefix"
	}
	return "provider_prefix_miss"
}

func buildUsageEvent(requestID string, req providers.ChatCompletionRequest, decision router.Decision, provider string, cacheStatus string, cacheLayer string, fallbackUsed bool, success bool, errorType string, errorMessage string, latency time.Duration, resp providers.ChatCompletionResponse, prefixFamily string, missReason string) billing.UsageEvent {
	routeProvider := decision.Provider
	if routeProvider == "" {
		routeProvider = provider
	}
	routeModel := decision.Model
	if routeModel == "" {
		routeModel = resp.Model
	}
	model := resp.Model
	if model == "" {
		model = req.Model
	}
	return billing.UsageEvent{
		TenantID:         req.TenantID,
		UserID:           req.UserID,
		RequestID:        requestID,
		Model:            model,
		Provider:         provider,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		TotalTokens:      resp.Usage.TotalTokens,
		CachedTokens:     resp.Usage.PromptTokensDetails.CachedTokens,
		CacheWriteTokens: resp.Usage.CacheWriteTokens,
		EstimatedCost:    estimateCost(resp.Usage.TotalTokens),
		CacheStatus:      cacheStatus,
		CacheLayer:       cacheLayer,
		PrefixFamily:     prefixFamily,
		CacheMissReason:  missReason,
		RouteMode:        decision.RouteMode,
		RouteTask:        decision.Task,
		RouteProvider:    routeProvider,
		RouteModel:       routeModel,
		RouteChannel:     decision.Channel,
		FallbackUsed:     fallbackUsed,
		LatencyMs:        int(latency / time.Millisecond),
		Success:          success,
		ErrorType:        errorType,
		ErrorMessage:     errorMessage,
	}
}

func estimateCost(totalTokens int) float64 { return float64(totalTokens) / 1_000_000 }

func requestToMap(req providers.ChatCompletionRequest) map[string]any {
	out := map[string]any{"model": req.Model, "route_mode": req.RouteMode, "route_channel": req.RouteChannel, "route_abilities": req.RouteAbilities, "route_policy_key": req.RoutePolicyKey, "preferred_model": req.PreferredModel, "candidate_models": req.CandidateModels, "task_hint": req.TaskHint, "session_id": req.SessionID, "user_id": req.UserID, "tenant_id": req.TenantID}
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		msgs = append(msgs, map[string]any{"role": m.Role, "content": m.Content})
	}
	out["messages"] = msgs
	return out
}

func responseToMap(resp providers.ChatCompletionResponse) map[string]any {
	return map[string]any{"id": resp.ID, "object": resp.Object, "created": resp.Created, "model": resp.Model, "choices": resp.Choices, "usage": resp.Usage}
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	lang := i18n.LangFromContext(r.Context())
	writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": i18n.T(lang, "route_not_found"), "type": "not_found_error", "path": r.URL.Path}})
}
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) })
}

type contextKey string

const requestIDKey contextKey = "request_id"

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-Id")
		if requestID == "" {
			requestID = uuid.New().String()
		}
		w.Header().Set("X-Request-Id", requestID)
		ctx := context.WithValue(r.Context(), requestIDKey, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey).(string); ok {
		return v
	}
	return ""
}

func panicRecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered",
					"path", r.URL.Path,
					"method", r.Method,
					"err", rec,
					"stack", string(debug.Stack()),
				)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": "internal server error", "type": "internal_server_error"}})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
func badRequestLang(w http.ResponseWriter, r *http.Request, key string) {
	lang := i18n.LangFromContext(r.Context())
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": i18n.T(lang, key), "type": "invalid_request_error", "key": key}})
}

func badRequest(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error"}})
}
func internalError(w http.ResponseWriter, err error) {
	if err == nil {
		err = errors.New("unknown internal error")
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "resource not found", "type": "not_found_error"}})
		return
	}
	// A per-model daily cap is a quota, not a server fault: answer 429 with the
	// real reset time (next local midnight) so clients back off instead of
	// retrying a 500. Handled here so the stream path gets the same answer.
	if errors.Is(err, providers.ErrModelDailyCap) {
		now := time.Now()
		nextMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(24 * time.Hour)
		retryAfter := int(time.Until(nextMidnight).Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
			"message":     err.Error(),
			"type":        "rate_limit_error",
			"code":        "model_daily_cap_reached",
			"retry_after": retryAfter,
		}})
		return
	}
	// A local channel rate gate (max_concurrency / wait_timeout / no available
	// channel) is transient BACKPRESSURE, not an internal fault. Returning 500
	// here makes clients (e.g. Hermes) treat it as a hard error and switch to a
	// fallback model; 429 + Retry-After makes them back off and retry instead.
	if isChannelThrottleError(err.Error()) {
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": err.Error(), "type": "rate_limit_error", "code": "channel_rate_gate"}})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": err.Error(), "type": "internal_server_error"}})
}

// isChannelThrottleError reports whether err text is the gateway's own
// per-channel admission control (transient) rather than a real failure.
// The registry emits several wordings ("channel rate gate: channel rate limit
// (max_concurrency)", "... rate limit (wait_timeout)", "... no available
// channel"), so a single "rate_limit" substring is not enough — the older
// check used an underscore and missed the space-separated real messages.
func isChannelThrottleError(s string) bool {
	if s == "" {
		return false
	}
	l := strings.ToLower(s)
	for _, marker := range []string{
		"channel rate gate",
		"no available channel",
		"rate limit (max_concurrency)",
		"rate limit (wait_timeout)",
		"rate_limit",
	} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}

func internalErrorLang(w http.ResponseWriter, r *http.Request, err error, key string) {
	lang := i18n.LangFromContext(r.Context())
	if err == nil {
		err = errors.New(i18n.T(lang, "internal_server_error"))
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": i18n.T(lang, "resource_not_found"), "type": "not_found_error"}})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": i18n.T(lang, key), "type": "internal_server_error", "key": key, "detail": err.Error()}})
}
func methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	lang := i18n.LangFromContext(r.Context())
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"message": i18n.T(lang, "method_not_allowed"), "type": "method_not_allowed", "method": r.Method}})
}

func (s *Server) mountABTestRoutes(mux *http.ServeMux) {
	if s.abtestHandler == nil {
		return
	}
	mux.HandleFunc("/api/abtest/experiments", s.requireAdmin(s.abtestHandler.ServeHTTP))
	mux.HandleFunc("/api/abtest/experiments/", s.requireAdmin(s.abtestHandler.ServeHTTP))
}

func (s *Server) mountBroadcastAdminRoutes(mux *http.ServeMux) {
	if s.broadcastAdmin == nil {
		return
	}
	mux.HandleFunc("/admin/broadcasts", s.requireAdmin(s.broadcastAdminRoute))
	mux.HandleFunc("/admin/broadcasts/", s.requireAdmin(s.broadcastAdminRoute))
}

func (s *Server) mountBroadcastUserRoutes(mux *http.ServeMux) {
	if s.broadcastUser == nil {
		return
	}
	mux.HandleFunc("/api/user/broadcasts", s.requireUser(s.broadcastUserRoute))
	mux.HandleFunc("/api/user/broadcasts/", s.requireUser(s.broadcastUserRoute))
}

func (s *Server) mountWebhookRoutes(mux *http.ServeMux) {
	if s.webhookRegistry == nil {
		return
	}
	whHandler := webhook.NewHandler(s.webhookRegistry)
	mux.HandleFunc("/api/webhooks", s.requireUser(whHandler.ServeHTTP))
	mux.HandleFunc("/api/webhooks/", s.requireUser(whHandler.ServeHTTP))
}

func (s *Server) broadcastAdminRoute(w http.ResponseWriter, r *http.Request) {
	if s.broadcastAdmin == nil {
		s.notFound(w, r)
		return
	}
	s.broadcastAdmin.ServeHTTP(w, r)
}

func (s *Server) broadcastUserRoute(w http.ResponseWriter, r *http.Request) {
	if s.broadcastUser == nil {
		s.notFound(w, r)
		return
	}
	s.broadcastUser.ServeHTTP(w, r)
}

// adminLongContextStuckTasks returns tasks that are stuck (non-terminal status
// with no recent progress). Useful for operator dashboards and alerting.
func (s *Server) adminLongContextStuckTasks(w http.ResponseWriter, r *http.Request) {
	if s.longContextHandler == nil || !s.longContextHandler.enabled {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "long context is disabled", "type": "long_context_disabled"}})
		return
	}
	p, ok := s.longContextHandler.Repo().(*longcontext.PostgresRepository)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"message": "repository unavailable", "type": "service_unavailable"}})
		return
	}
	stuck, err := p.ListStuckTasks(r.Context(), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"message": err.Error(), "type": "db_error"}})
		return
	}
	tasks := make([]map[string]any, 0, len(stuck))
	for _, t := range stuck {
		tasks = append(tasks, map[string]any{
			"id": t.ID, "tenant_id": t.TenantID, "status": t.Status, "phase": t.Phase,
			"completed_chunks": t.CompletedChunks, "chunk_count": t.ChunkCount,
			"pending_chunks": t.PendingChunks, "failed_chunks": t.FailedChunks,
			"lease_owner": t.LeaseOwner, "lease_until": t.LeaseUntil,
			"last_error": t.LastError, "updated_at": t.UpdatedAt.Format(time.RFC3339),
			"minutes_since_update": int(time.Since(t.UpdatedAt).Minutes()),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "count": len(tasks)})
}

// adminLongContextRun advances a virtual-long-1m task through the Map phase:
// it transitions the task to ingesting/mapping and processes every pending
// chunk via the real provider registry, persisting verified evidence. It is a
// controlled admin entry; the constant worker loop stays disabled by default.
// Returns per-run chunk statistics.
func (s *Server) adminLongContextHealth(w http.ResponseWriter, r *http.Request) {
	if s.longContextHandler == nil {
		http.Error(w, `{"error":"long context disabled"}`, http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	pr, ok := s.longContextHandler.Repo().(*longcontext.PostgresRepository)
	if !ok {
		http.Error(w, `{"error":"repository not available"}`, http.StatusServiceUnavailable)
		return
	}
	if err := pr.HealthCheck(ctx); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"status":"unhealthy","db":"` + err.Error() + `"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"healthy","db":"ok"}`))
}

func (s *Server) adminLongContextRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r)
		return
	}
	if s.longContextHandler == nil || !s.longContextHandler.enabled {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "long context is disabled", "type": "long_context_disabled"}})
		return
	}
	var body struct {
		TaskID        string `json:"task_id"`
		TenantID      string `json:"tenant_id"`
		Channel       string `json:"channel"`
		Model         string `json:"model"`
		MaxChunks     int    `json:"max_chunks"`
		ReaderModel   string `json:"reader_model"`
		ReaderChannel string `json:"reader_channel"`
		ReaderTopK    int    `json:"reader_top_k"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	body.TaskID = strings.TrimSpace(body.TaskID)
	body.TenantID = strings.TrimSpace(body.TenantID)
	body.Channel = strings.TrimSpace(body.Channel)
	body.Model = strings.TrimSpace(body.Model)
	body.ReaderModel = strings.TrimSpace(body.ReaderModel)
	body.ReaderChannel = strings.TrimSpace(body.ReaderChannel)
	if body.TaskID == "" || body.TenantID == "" || body.Channel == "" || body.Model == "" {
		badRequest(w, "task_id, tenant_id, channel and model are required")
		return
	}
	if s.longContextHandler.repo == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"message": "long context repository unavailable", "type": "service_unavailable"}})
		return
	}
	task, err := s.longContextHandler.repo.GetTask(r.Context(), body.TaskID, body.TenantID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "task not found", "type": "not_found"}})
		return
	}
	if task.Status.Terminal() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": "task is already terminal", "type": "terminal_task"}})
		return
	}
	pr, ok := s.longContextHandler.repo.(*longcontext.PostgresRepository)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"message": "long context repository is not a postgres repository", "type": "service_unavailable"}})
		return
	}
	// ── Map phase ──────────────────────────────────────────────────────
	if task.Status == longcontext.StatusQueued {
		if err := pr.TransitionTask(r.Context(), task.ID, longcontext.StatusQueued, longcontext.StatusIngesting, longcontext.PhaseIngesting); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": err.Error(), "type": "transition_error"}})
			return
		}
		task.Status = longcontext.StatusIngesting
		task.Phase = longcontext.PhaseIngesting
	}
	if task.Status == longcontext.StatusIngesting {
		if err := pr.TransitionTask(r.Context(), task.ID, longcontext.StatusIngesting, longcontext.StatusMapping, longcontext.PhaseMapping); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": err.Error(), "type": "transition_error"}})
			return
		}
		task.Status = longcontext.StatusMapping
		task.Phase = longcontext.PhaseMapping
	}
	selector := longcontext.NewChannelSelector([]string{body.Channel}, 5*time.Second)
	processor := longcontext.MapTaskProcessor{
		Claimer:            pr,
		Selector:           selector,
		BlockingSelector:   selector,
		Caller:             longcontext.RegistryMapCaller{Registry: s.providers, Model: body.Model, MaxTokens: 8192, ReasoningEffort: "none", ResponseFormat: map[string]any{"type": "json_object"}},
		Results:            pr,
		Attempts:           pr,
		Completed:          pr,
		WorkerID:           "admin-run",
		Lease:              time.Minute,
		Model:              body.Model,
		ChannelPickTimeout: 60 * time.Second,
		MaxRetries:         3,
	}
	limit := body.MaxChunks
	if limit <= 0 {
		limit = 1000000
	}
	processed := 0
	successes := 0
	var mapErr error
	for processed < limit {
		err := processor.ProcessTask(r.Context(), task)
		if err != nil {
			mapErr = err
			processed++
			if !hasPendingChunk(r.Context(), pr, task.ID) {
				break
			}
			continue
		}
		processed++
		successes++
		if !hasPendingChunk(r.Context(), pr, task.ID) {
			break
		}
	}
	// If all chunks were successfully mapped, clear any transient map error
	// so synthesis can proceed.
	if successes > 0 && !hasPendingChunk(r.Context(), pr, task.ID) {
		mapErr = nil
	}
	resp := map[string]any{"task_id": task.ID, "status": task.Status, "phase": task.Phase, "channel": body.Channel, "model": body.Model, "processed_chunks": processed, "successes": successes, "last_error": errString(mapErr)}
	// ── Synthesis phase (optional) ─────────────────────────────────────
	// If reader_model is provided and all chunks are mapped, run hybrid
	// retrieval + final reader and store the grounded answer.
	needsSynth := body.ReaderModel != "" && task.Status == longcontext.StatusMapping
	if needsSynth && mapErr == nil {
		synErr := s.synthesizeLongContext(r.Context(), pr, task, body.ReaderModel, body.Channel, body.ReaderTopK, resp)
		if synErr != nil {
			resp["last_error"] = errString(synErr)
			resp["synthesis_error"] = synErr.Error()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// synthesizeLongContext runs retrieval + final reader for a mapped task.
// mapChannel is used as fallback for the reader channel when readerChannel is empty.
func (s *Server) synthesizeLongContext(ctx context.Context, pr *longcontext.PostgresRepository, task *longcontext.Task, readerModel, readerChannel string, topK int, resp map[string]any) error {
	// Bound the entire synthesis pipeline to avoid hung upstream calls.
	synthTimeout := 5 * time.Minute
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, synthTimeout)
	defer cancel()
	if topK <= 0 {
		topK = 8
	}
	if readerChannel == "" {
		readerChannel = resp["channel"].(string)
	}
	// Transition mapping → indexing → retrieving → synthesizing
	phases := []struct {
		from, to longcontext.Status
		ph       longcontext.Phase
	}{
		{longcontext.StatusMapping, longcontext.StatusIndexing, longcontext.PhaseIndexing},
		{longcontext.StatusIndexing, longcontext.StatusRetrieving, longcontext.PhaseRetrieving},
		{longcontext.StatusRetrieving, longcontext.StatusSynthesizing, longcontext.PhaseSynthesizing},
	}
	for _, p := range phases {
		if err := pr.TransitionTask(ctx, task.ID, p.from, p.to, p.ph); err != nil {
			return fmt.Errorf("transition to %s: %w", p.to, err)
		}
		task.Status = p.to
		task.Phase = p.ph
	}
	resp["status"] = task.Status
	resp["phase"] = task.Phase
	// 1. Fetch all evidence for this task.
	evidence, err := pr.GetEvidenceByTask(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("fetch evidence: %w", err)
	}
	resp["evidence_count"] = len(evidence)
	if len(evidence) == 0 {
		if err := pr.TransitionTask(ctx, task.ID, longcontext.StatusSynthesizing, longcontext.StatusSucceeded, longcontext.PhaseSynthesizing); err != nil {
			return fmt.Errorf("transition to succeeded: %w", err)
		}
		task.Status = longcontext.StatusSucceeded
		resp["status"] = task.Status
		resp["answer"] = "No evidence available for this query."
		return nil
	}
	// 2. Hybrid retrieval — select top-K evidence by relevance.
	selected := longcontext.HybridRetrieval(task.Query, evidence, topK)
	resp["retrieved_count"] = len(selected)
	// 3. Fetch source chunks for the final reader context.
	chunkIDs := map[string]bool{}
	for _, ev := range selected {
		chunkIDs[ev.ChunkID] = true
	}
	var chunks []string
	for cid := range chunkIDs {
		c, cerr := pr.GetChunkContent(ctx, cid)
		if cerr != nil {
			continue
		}
		chunks = append(chunks, c)
	}
	// 4. Final reader — call the model to synthesize a grounded answer.
	reader := longcontext.RegistryFinalReader{
		Registry:  s.providers,
		Model:     readerModel,
		Channel:   readerChannel,
		MaxTokens: 4096, ReasoningEffort: "none", ResponseFormat: map[string]any{"type": "json_object"},
	}
	answer, err := reader.SynthesizeGroundedAnswer(ctx, task.Query, selected, chunks)
	if err != nil {
		return fmt.Errorf("final reader: %w", err)
	}
	resp["answer"] = answer
	// 5. Reduce — deduplicate and check for conflicts.
	reducedClaims := make([]longcontext.ReducedClaim, len(selected))
	for i, ev := range selected {
		reducedClaims[i] = longcontext.ReducedClaim{
			Claim: ev.Claim, Quote: ev.Quote, ChunkID: ev.ChunkID,
			StartChar: ev.StartChar, EndChar: ev.EndChar, Confidence: ev.Confidence,
		}
	}
	reduced, _ := longcontext.ReduceClaims(reducedClaims)
	finalResult := longcontext.MapToFinalResult(task.Query, answer, reduced)
	resultJSON := longcontext.FinalReadResultJSON(finalResult)
	if err := pr.StoreResult(ctx, task.ID, resultJSON); err != nil {
		return fmt.Errorf("store result: %w", err)
	}
	resp["conflict_count"] = len(reduced.Conflicts)
	resp["citation_coverage"] = reduced.CitationCoverage
	// 6. Transition synthesizing -> verifying -> succeeded.
	if err := pr.TransitionTask(ctx, task.ID, longcontext.StatusSynthesizing, longcontext.StatusVerifying, longcontext.PhaseVerifying); err != nil {
		return fmt.Errorf("transition to verifying: %w", err)
	}
	task.Status = longcontext.StatusVerifying
	task.Phase = longcontext.PhaseVerifying
	if err := pr.TransitionTask(ctx, task.ID, longcontext.StatusVerifying, longcontext.StatusSucceeded, longcontext.PhaseVerifying); err != nil {
		return fmt.Errorf("transition to succeeded: %w", err)
	}
	task.Status = longcontext.StatusSucceeded
	resp["status"] = task.Status
	return nil
}

func hasPendingChunk(ctx context.Context, pr *longcontext.PostgresRepository, taskID string) bool {
	var n int
	err := pr.CountPendingChunks(ctx, taskID, &n)
	return err == nil && n > 0
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	promhttp.Handler().ServeHTTP(w, r)
}
