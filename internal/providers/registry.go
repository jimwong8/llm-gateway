package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"llm-gateway/gateway/internal/config"
)

type ProviderHealth struct {
	Name         string
	Type         string
	Enabled      bool
	Status       string
	FailureCount int
	LastError    string
	LatencyMS    int64
	CheckedAt    time.Time
	OpenedUntil  time.Time
}

type providerState struct {
	ProviderHealth
}

type Registry struct {
	providers          map[string]Provider
	channelProviders   map[string]Provider
	channelModels      map[string][]Provider
	channelNext        map[string]uint64
	channelModelIDs    map[string][]string
	channelModelsList  map[string][]string
	fallback           Provider
	localGates         map[string]*channelGate
	localGateMu        sync.Mutex
	states             map[string]*providerState
	maxRetries         int
	failureThreshold   int
	openInterval       time.Duration
	channelConcurrency int
	channelInterval    time.Duration
	mu                 sync.RWMutex
	redis              *redis.Client
	channelGateTTL     time.Duration
	channelRPM         int
	coolDowns          map[string]time.Time
	modelCoolDowns     map[string]time.Time
	modelCoolStreak    map[string]int
	budgetMu           sync.Mutex
	budgetWindow       map[string]*channelBudget
	budgetCalls        int
	budgetSpan         time.Duration
	budgetPrefixes     []string
	budgetEnv          string
	dailyMu            sync.Mutex
	dailyCounts        map[string]int
	modelCaps          map[string]int
}

// channelBudget tracks one rolling window of upstream calls for a single
// channel. SensEnova's free token plan is a rolling 5-hour quota per key, so
// call-count throttling per channel keeps a burst from burning a whole key and
// returning 429 for the next request on it.
type channelBudget struct {
	start time.Time
	calls int
}

func NewRegistry(cfg config.Config, fallback Provider, items ...Provider) *Registry {
	out := &Registry{
		providers:          map[string]Provider{},
		channelProviders:   map[string]Provider{},
		channelModels:      map[string][]Provider{},
		channelNext:        map[string]uint64{},
		channelModelIDs:    map[string][]string{},
		channelModelsList:  map[string][]string{},
		states:             map[string]*providerState{},
		fallback:           fallback,
		maxRetries:         max(0, cfg.ProviderMaxRetries),
		failureThreshold:   max(1, cfg.ProviderFailureThreshold),
		openInterval:       time.Duration(max(1, cfg.ProviderOpenSeconds)) * time.Second,
		channelConcurrency: max(1, cfg.ProviderChannelMaxConcurrency),
		channelInterval:    time.Duration(max(0, cfg.ProviderChannelMinIntervalMS)) * time.Millisecond,
		redis:              nil,
		channelGateTTL:     5 * time.Minute,
		channelRPM:         max(0, cfg.ProviderChannelRPM),
		coolDowns:          map[string]time.Time{},
		modelCoolDowns:     map[string]time.Time{},
		modelCoolStreak:    map[string]int{},
		budgetWindow:       map[string]*channelBudget{},
		budgetCalls:        envIntDefault("GATEWAY_CHANNEL_5H_BUDGET", 0),
		budgetSpan:         5 * time.Hour,
		budgetPrefixes:     envListDefault("GATEWAY_CHANNEL_5H_BUDGET_PREFIXES", "sensenova-"),
		dailyCounts:        dailyCountsInit(),
		modelCaps:          dailyCapEnv(),
		budgetEnv:          os.Getenv("GATEWAY_CHANNEL_5H_BUDGET"),
		localGates:         map[string]*channelGate{},
	}
	for _, item := range items {
		out.add(item)
	}
	out.add(fallback)
	if strings.TrimSpace(cfg.RedisAddr) != "" {
		out.redis = redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB})
	}
	return out
}

func (r *Registry) add(item Provider) {
	if item == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(item.Name()))
	if name == "" {
		return
	}
	r.providers[name] = item
	if _, ok := r.states[name]; !ok {
		r.states[name] = &providerState{ProviderHealth: ProviderHealth{Name: item.Name(), Type: providerType(item.Name()), Enabled: true, Status: "ok"}}
	}
}

// RegisterChannelProvider registers an isolated upstream credential instance.
// The channel ID is intentionally separate from the provider name so multiple
// keys sharing one Base URL never share health, limits, or credentials.
func (r *Registry) RegisterChannelProvider(channelID string, provider Provider) {
	if provider == nil || strings.TrimSpace(channelID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	channelKey := strings.ToLower(strings.TrimSpace(channelID))
	r.channelProviders[channelKey] = provider
	r.providers[strings.ToLower(strings.TrimSpace(provider.Name()))] = provider
	if _, ok := r.states[strings.ToLower(strings.TrimSpace(provider.Name()))]; !ok {
		r.states[strings.ToLower(strings.TrimSpace(provider.Name()))] = &providerState{ProviderHealth: ProviderHealth{Name: provider.Name(), Type: providerType(provider.Name()), Enabled: true, Status: "ok"}}
	}
}

func (r *Registry) RegisterChannelModel(channelID, model string, provider Provider) {
	if provider == nil || strings.TrimSpace(channelID) == "" || strings.TrimSpace(model) == "" {
		return
	}
	r.RegisterChannelProvider(channelID, provider)
	r.mu.Lock()
	defer r.mu.Unlock()
	modelKey := strings.ToLower(strings.TrimSpace(model))
	r.channelModels[modelKey] = append(r.channelModels[modelKey], provider)
	r.channelModelIDs[modelKey] = append(r.channelModelIDs[modelKey], strings.TrimSpace(channelID))
	// Keep the full model list per channel so virtual-model channels
	// (e.g. {mod1, glm-5.2}) can be rewritten to their real upstream model
	// at runtime without a hardcoded channel-ID table.
	cid := strings.TrimSpace(channelID)
	r.channelModelsList[cid] = append(r.channelModelsList[cid], strings.TrimSpace(model))
}

// ChannelRegistration is one (channel, model, provider) binding loaded from the
// database. It is the unit consumed by ReplaceChannelRegistry.
type ChannelRegistration struct {
	ChannelID string
	Model     string
	Provider  Provider
}

// ReplaceChannelRegistry atomically swaps every DB-backed channel binding.
//
// This is what makes the self-healing loop possible: the health-checker (or the
// admin console) only edits the channels table, while the running gateway used
// to load channels exactly once at startup. After a replace, a channel that was
// frozen disappears immediately from model routing (AUTO pool, failover chains,
// per-channel calls) and an unfrozen one becomes usable without a restart.
//
// Built-in named providers and circuit-breaker states of channels that survive
// the swap are preserved; providers belonging ONLY to dropped channels are
// removed so `Resolve(name)` cannot hand out a dead channel.
func (r *Registry) ReplaceChannelRegistry(regs []ChannelRegistration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	previous := r.channelProviders
	r.channelProviders = make(map[string]Provider, len(regs))
	r.channelModels = make(map[string][]Provider)
	r.channelModelIDs = make(map[string][]string)
	r.channelModelsList = make(map[string][]string)
	r.channelNext = make(map[string]uint64)
	for _, reg := range regs {
		if reg.Provider == nil {
			continue
		}
		cid := strings.TrimSpace(reg.ChannelID)
		model := strings.TrimSpace(reg.Model)
		if cid == "" || model == "" {
			continue
		}
		pname := strings.ToLower(strings.TrimSpace(reg.Provider.Name()))
		r.channelProviders[strings.ToLower(cid)] = reg.Provider
		if pname != "" {
			r.providers[pname] = reg.Provider
			if _, ok := r.states[pname]; !ok {
				r.states[pname] = &providerState{ProviderHealth: ProviderHealth{Name: reg.Provider.Name(), Type: providerType(reg.Provider.Name()), Enabled: true, Status: "ok"}}
			}
		}
		modelKey := strings.ToLower(model)
		r.channelModels[modelKey] = append(r.channelModels[modelKey], reg.Provider)
		r.channelModelIDs[modelKey] = append(r.channelModelIDs[modelKey], cid)
		r.channelModelsList[cid] = append(r.channelModelsList[cid], model)
	}
	for key, p := range previous {
		if p == nil {
			continue
		}
		if _, kept := r.channelProviders[key]; kept {
			continue
		}
		pname := strings.ToLower(strings.TrimSpace(p.Name()))
		if pname == "" {
			continue
		}
		delete(r.providers, pname)
		delete(r.states, pname)
	}
}

// ChannelModels returns every model registered for a channel.
func (r *Registry) ChannelModels(channelID string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.channelModelsList[strings.TrimSpace(channelID)]...)
}

// UpstreamModelForChannel derives the real upstream model name of a virtual
// model channel: the first registered model that is not the virtual alias
// itself. Returns false when the channel has no such model.
func (r *Registry) UpstreamModelForChannel(channelID, virtualModel string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, m := range r.channelModelsList[strings.TrimSpace(channelID)] {
		if m != "" && !strings.EqualFold(m, virtualModel) {
			return m, true
		}
	}
	return "", false
}

// HasChannelsForModel reports whether any database-backed channel is
// registered for the model. Callers use it to choose between the channel
// dispatch path and the legacy configured-provider path.
func (r *Registry) HasChannelsForModel(model string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.channelModelIDs[strings.ToLower(strings.TrimSpace(model))]) > 0
}

// PreferredChannelForModel returns the first registered real channel for a model.
// It is used as a final guard against synthetic legacy channels such as openai:model.
// ChannelForModelAt returns a distinct registered channel for a model by
// stable registration index. It enables fallback to try different credentials.
//
// Channels that are cooling down (429/quota) or over their rolling budget are
// skipped; the scan wraps around, so an index past the end simply starts the
// circle at index%len(ids). Returning one of them only buys a
// guaranteed failure: the fallback chain used to land on an exhausted SenseNova
// key every couple of minutes because the index-based lookup ignored the shared
// cooldown that PreferredChannelForModel already honours.
func (r *Registry) ChannelForModelAt(model string, index int) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := r.channelModelIDs[strings.ToLower(strings.TrimSpace(model))]
	if len(ids) == 0 || index < 0 {
		return "", false
	}
	for offset := 0; offset < len(ids); offset++ {
		id := ids[(index+offset)%len(ids)]
		if r.isChannelCoolingDown(id) || r.isModelCoolingDown(id, model) || r.budgetExhausted(id) {
			continue
		}
		return id, true
	}
	return "", false
}

// ModelAvailable reports whether at least one registered channel for the model
// is currently usable (not cooling, not over budget).
//
// AUTO picker used to score pool members purely by historical health, so a
// model whose every channel was in a 20-minute quota cooldown kept winning the
// pick and each request burned seconds discovering it was dead. The picker now
// asks this first.
func (r *Registry) ModelAvailable(model string) bool {
	if r == nil {
		return true
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := r.channelModelIDs[strings.ToLower(model)]
	for _, id := range ids {
		if r.isChannelCoolingDown(id) || r.isModelCoolingDown(id, model) || r.budgetExhausted(id) {
			continue
		}
		return true
	}
	return false
}

// channelCooldownKey is the Redis key that holds the shared cooldown of a
// channel.
//
// The cooldown has to be SHARED. The gateway runs three instances behind one
// nginx, and a SenseNova key that is rate limited is rate limited for all of
// them: with a per-process map each instance kept discovering the same
// exhausted key on its own, so a burst of council traffic produced five
// "channel rate gate" errors in the same second — one per instance and per
// candidate — instead of one error and a rotation to a key that still had
// quota. With nine independent SenseNova keys behind the model, the rotation
// is only worth anything if every instance knows which keys are currently
// exhausted.
func channelCooldownKey(id string) string {
	return "llm-gateway:channel-cooldown:" + strings.ToLower(strings.TrimSpace(id))
}

type cooldownPrefixRule struct {
	prefix   string
	duration time.Duration
}

var (
	cooldownPrefixMu    sync.Mutex
	cooldownPrefixRaw   string
	cooldownPrefixCache []cooldownPrefixRule
)

// cooldownPrefixRules parses CHANNEL_COOLDOWN_PREFIXES once per distinct value.
// The parser used to run inside the per-failure path; the cache keeps the hot
// routing loop allocation-free while still following an env edit.
func cooldownPrefixRules() []cooldownPrefixRule {
	raw := strings.TrimSpace(os.Getenv("CHANNEL_COOLDOWN_PREFIXES"))
	cooldownPrefixMu.Lock()
	defer cooldownPrefixMu.Unlock()
	if raw == cooldownPrefixRaw {
		return cooldownPrefixCache
	}
	var rules []cooldownPrefixRule
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pfx, secStr, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		pfx = strings.ToLower(strings.TrimSpace(pfx))
		n, err := strconv.Atoi(strings.TrimSpace(secStr))
		if pfx == "" || err != nil || n <= 0 {
			continue
		}
		rules = append(rules, cooldownPrefixRule{prefix: pfx, duration: time.Duration(n) * time.Second})
	}
	cooldownPrefixRaw = raw
	cooldownPrefixCache = rules
	return rules
}

// cooldownRedisTimeout bounds every cooldown lookup: routing must not block on a
// slow Redis, it must fall back to the in-process map instead.
const cooldownRedisTimeout = 150 * time.Millisecond

// channelCooldownDuration is how long an exhausted channel is skipped when no
// per-prefix override matches. The default matches the previous behaviour.
func channelCooldownDuration() time.Duration {
	return channelCooldownDurationFor("")
}

// channelCooldownDurationFor returns the cooldown for one channel id, honouring
// CHANNEL_COOLDOWN_PREFIXES ("prefix:seconds,prefix:seconds"; the longest
// matching prefix wins).
//
// A 429 from SenseNova means the key's rolling 5h credit pool is empty, not
// that the upstream is down. With the single global 45s cooldown the router
// rediscovered the same exhausted key every 45 seconds and burned a round trip
// on it, three instances at a time; the exhausted keys then dominated the
// rotation while the four keys that still had credit sat idle. Per-prefix
// cooldowns let a quota-shaped channel step aside for a realistic duration.
func channelCooldownDurationFor(id string) time.Duration {
	low := strings.ToLower(strings.TrimSpace(id))
	if low != "" {
		var best time.Duration
		bestLen := -1
		for _, rule := range cooldownPrefixRules() {
			if !strings.HasPrefix(low, rule.prefix) {
				continue
			}
			if len(rule.prefix) > bestLen {
				bestLen = len(rule.prefix)
				best = rule.duration
			}
		}
		if best > 0 {
			return best
		}
	}
	if v := strings.TrimSpace(os.Getenv("CHANNEL_COOLDOWN_SECONDS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 30 * time.Second
}

// isChannelCoolingDown reports whether the channel is currently skipped.
// The shared Redis state is checked first; the local map is the fallback
// when Redis is unavailable.
func (r *Registry) isChannelCoolingDown(id string) bool {
	key := strings.ToLower(strings.TrimSpace(id))
	if r.redis != nil {
		if n, err := r.redis.Exists(context.Background(), channelCooldownKey(key)).Result(); err == nil && n > 0 {
			return true
		}
	}
	coolUntil := r.coolDowns[key]
	return !coolUntil.IsZero() && time.Now().Before(coolUntil)
}

// markChannelCooldownLocked puts a channel on cooldown locally and in the
// shared state. The caller holds r.mu.
func (r *Registry) markChannelCooldownLocked(name string, d time.Duration) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.coolDowns[key] = time.Now().Add(d)
	if r.redis != nil {
		_ = r.redis.Set(context.Background(), channelCooldownKey(key), "1", d).Err()
	}
}

// quotaExhaustedMarkers identify the 429s that mean "this account's pool is
// empty for the rest of the window" rather than "you are going too fast".
// SenseNova answers two very different bodies: `{"code":8,"message":"rps
// exhausted"}` (quota) and `{"message":"inference exceeds tpm/rpm limit"}`
// (transient). Treating the transient one as a 20 minute quota penalty is what
// kept healthy keys parked while the pool was fine.
var quotaExhaustedMarkers = []string{
	"quota_exceeded",
	"rps exhausted",
	"\"code\": 8",
	"\"code\":8",
	"freeusagelimiterror",
	"free usage limit",
	"insufficient",
	"credit",
	"余额",
	"积分不足",
}

// isQuotaExhaustedError reports whether a 429 body says the quota pool is empty.
func isQuotaExhaustedError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, marker := range quotaExhaustedMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

// rateLimitCooldown is how long a transient rpm/tpm 429 parks a (channel, model)
// pair. Short on purpose: the window rolls within seconds.
func rateLimitCooldown() time.Duration {
	if v := strings.TrimSpace(os.Getenv("CHANNEL_RATE_COOLDOWN_SECONDS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 60 * time.Second
}

// modelCooldownKey is the shared cooldown of one (channel, model) pair.
//
// A 429 is a per-model throttle, not a channel outage: SenseNova keeps a
// dedicated credit pool for flash-lite next to its general pool, so an
// exhausted general pool says nothing about the sibling model on the same key.
// Cooling the whole channel on a 429 blacked out a model that still had
// credit, which is why a burst of glm-5.2 traffic also stopped flash-lite.
func modelCooldownKey(channel, model string) string {
	return "llm-gateway:model-cooldown:" + strings.ToLower(strings.TrimSpace(channel)) +
		"|" + strings.ToLower(strings.TrimSpace(model))
}

func modelCooldownLocalKey(channel, model string) string {
	return strings.ToLower(strings.TrimSpace(channel)) + "|" + strings.ToLower(strings.TrimSpace(model))
}

// modelCooldownMaxBackoff caps the escalated cooldown of a repeatedly throttled
// (channel, model) pair.
const modelCooldownMaxBackoff = 2 * time.Hour

// escalateModelCooldown doubles the cooldown for every consecutive throttle on
// the same pair (20m -> 40m -> 80m -> 2h). A pool that is simply out of credit
// for the rest of the window should stop being probed every 20 minutes; a pair
// that recovers gets its streak cleared by the next success.
func (r *Registry) escalateModelCooldown(base time.Duration, streak int) time.Duration {
	if base <= 0 {
		return base
	}
	if streak < 1 {
		streak = 1
	}
	d := base
	for i := 1; i < streak && d < modelCooldownMaxBackoff; i++ {
		d *= 2
	}
	if d > modelCooldownMaxBackoff {
		d = modelCooldownMaxBackoff
	}
	return d
}

// markModelCooldownLocked cools one (channel, model) pair. The caller holds r.mu.
func (r *Registry) markModelCooldownLocked(channel, model string, d time.Duration) {
	if strings.TrimSpace(channel) == "" || strings.TrimSpace(model) == "" || d <= 0 {
		return
	}
	if r.modelCoolStreak == nil {
		r.modelCoolStreak = map[string]int{}
	}
	local := modelCooldownLocalKey(channel, model)
	r.modelCoolStreak[local]++
	// 上游用 Retry-After 给了确切等待时间(可到 24h)时不要被 2h 升级上限压回,
	// 否则免费层日额度会在 2h 后又被白试一次。
	if d <= modelCooldownMaxBackoff {
		d = r.escalateModelCooldown(d, r.modelCoolStreak[local])
	}
	r.modelCoolDowns[local] = time.Now().Add(d)
	if r.redis != nil {
		ctx, cancel := context.WithTimeout(context.Background(), cooldownRedisTimeout)
		defer cancel()
		_ = r.redis.Set(ctx, modelCooldownKey(channel, model), "1", d).Err()
	}
}

// isModelCoolingDown reports whether this channel is throttled for this model.
func (r *Registry) isModelCoolingDown(channel, model string) bool {
	if strings.TrimSpace(channel) == "" || strings.TrimSpace(model) == "" {
		return false
	}
	if r.redis != nil {
		ctx, cancel := context.WithTimeout(context.Background(), cooldownRedisTimeout)
		n, err := r.redis.Exists(ctx, modelCooldownKey(channel, model)).Result()
		cancel()
		if err == nil {
			// Redis is the authority while it answers: the in-process map only
			// covers the window where Redis is unreachable. Without this an
			// operator (or the revive cronjob) deleting the shared key would
			// still be ignored by whichever instance had the pair in memory.
			return n > 0
		}
	}
	until, ok := r.modelCoolDowns[modelCooldownLocalKey(channel, model)]
	return ok && !until.IsZero() && time.Now().Before(until)
}

// recordModelFailure is recordFailure with the model at hand, so a quota 429 is
// scoped to the model that actually hit it instead of the whole channel.
func (r *Registry) recordModelFailure(name, model string, latency time.Duration, err error) {
	if !isThrottleError(err) || strings.TrimSpace(model) == "" {
		r.recordFailure(name, latency, err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.ensureStateLocked(name)
	state.Status = "error"
	state.LastError = err.Error()
	state.LatencyMS = latency.Milliseconds()
	state.CheckedAt = time.Now().UTC()
	cool := rateLimitCooldown()
	if isQuotaExhaustedError(err) {
		cool = channelCooldownDurationFor(name)
	}
	// 上游明确给了 Retry-After 就按它冷却(上限 24h): 免费层日额度用完会返回
	// "77892" 秒, 继续每 20 分钟试一次只是白烧请求。
	cool = retryAfterRefined(err, cool)
	r.markModelCooldownLocked(name, model, cool)
}

// budgetApplies reports whether a channel falls under the rolling call budget.
func (r *Registry) budgetApplies(id string) bool {
	if r == nil || r.budgetCalls <= 0 || len(r.budgetPrefixes) == 0 {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(id))
	for _, pre := range r.budgetPrefixes {
		if pre != "" && strings.HasPrefix(low, pre) {
			return true
		}
	}
	return false
}

func (r *Registry) budgetRedisKey(id string) string {
	return "llm-gateway:chanbudget:" + strings.ToLower(strings.TrimSpace(id))
}

// budgetExhausted is true when the channel's rolling window is spent. The
// counter lives in Redis so every gateway instance sees the same number: the
// quota belongs to the upstream key, not to this process. Without Redis the
// per-process map is used as a best-effort fallback.
func (r *Registry) budgetExhausted(id string) bool {
	if !r.budgetApplies(id) {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(id))
	if r.redis != nil {
		n, err := r.redis.Get(context.Background(), r.budgetRedisKey(key)).Int()
		if err != nil {
			return false
		}
		return n >= r.budgetCalls
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	b := r.budgetWindow[key]
	if b == nil {
		return false
	}
	if time.Since(b.start) >= r.budgetSpan {
		delete(r.budgetWindow, key)
		return false
	}
	return b.calls >= r.budgetCalls
}

// recordChannelCall counts one attempt against the channel's rolling window.
// Attempts (not successes) are counted on purpose: a rejected request still
// consumes the key's allowance on some upstreams and always costs latency.
func (r *Registry) recordChannelCall(id string) {
	if !r.budgetApplies(id) {
		return
	}
	key := strings.ToLower(strings.TrimSpace(id))
	if r.redis != nil {
		ctx := context.Background()
		n, err := r.redis.Incr(ctx, r.budgetRedisKey(key)).Result()
		if err == nil && n == 1 {
			// First call in this window: start the rolling 5h clock.
			_ = r.redis.Expire(ctx, r.budgetRedisKey(key), r.budgetSpan).Err()
		}
		return
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	b := r.budgetWindow[key]
	if b == nil || time.Since(b.start) >= r.budgetSpan {
		b = &channelBudget{start: time.Now()}
		r.budgetWindow[key] = b
	}
	b.calls++
}

func envIntDefault(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func envListDefault(name, def string) []string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		v = def
	}
	out := []string{}
	for _, part := range strings.Split(v, ",") {
		if s := strings.ToLower(strings.TrimSpace(part)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (r *Registry) PreferredChannelForModel(model string) (string, bool) {
	modelKey := strings.ToLower(strings.TrimSpace(model))
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := r.channelModelIDs[modelKey]
	if len(ids) == 0 {
		return "", false
	}
	// The two production instances share Redis. Use one Redis counter per
	// model so round-robin ordering is global, not one sequence per process.
	start := int(r.channelNext[modelKey] % uint64(len(ids)))
	if r.redis != nil {
		if n, err := r.redis.Incr(context.Background(), "llm-gateway:channel-round-robin:"+modelKey).Result(); err == nil {
			start = int((n - 1) % int64(len(ids)))
			_ = r.redis.Expire(context.Background(), "llm-gateway:channel-round-robin:"+modelKey, 24*time.Hour).Err()
		}
	}

	now := time.Now()
	for offset := 0; offset < len(ids); offset++ {
		idx := (start + offset) % len(ids)
		id := ids[idx]
		state := r.states[strings.ToLower(strings.TrimSpace(id))]
		if state == nil || state.OpenedUntil.IsZero() || now.After(state.OpenedUntil) {
			if r.isChannelCoolingDown(id) {
				continue
			}
			if r.isModelCoolingDown(id, modelKey) {
				continue
			}
			if r.budgetExhausted(id) {
				continue
			}
			r.channelNext[modelKey] = uint64((idx + 1) % len(ids))
			return id, true
		}
	}
	// Every registered channel is unavailable. Do not return a cooling-down
	// channel and send a request that is expected to fail; let the caller enter
	// the normal model fallback path immediately.
	return "", false
}

// channelGate is the in-process per-channel gate used when Redis is absent
// (e.g. single-instance dev deployments). It enforces the same concurrency
// and minimum-interval semantics as the distributed Redis gate.
type channelGate struct {
	mu     sync.Mutex
	cond   *sync.Cond
	active int
	lastAt time.Time
}

func (r *Registry) acquireChannel(ctx context.Context, id string) error {
	if r.redis == nil {
		key := strings.ToLower(strings.TrimSpace(id))
		r.localGateMu.Lock()
		g := r.localGates[key]
		if g == nil {
			g = &channelGate{}
			g.cond = sync.NewCond(&g.mu)
			r.localGates[key] = g
		}
		r.localGateMu.Unlock()
		g.mu.Lock()
		defer g.mu.Unlock()
		for g.active >= r.channelConcurrency {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			g.cond.Wait()
		}
		if r.channelInterval > 0 && !g.lastAt.IsZero() {
			if wait := r.channelInterval - time.Since(g.lastAt); wait > 0 {
				time.Sleep(wait)
			}
		}
		g.active++
		g.lastAt = time.Now()
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(id))
	token := fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	gateKey := "llm-gateway:channel-gate:" + key
	// Rate-gate is a per-channel throttle (min-interval / RPM bucket), not an
	// outage. Block until the window opens instead of failing immediately,
	// mirroring the local (redis==nil) path's wait-on-interval semantics.
	// Bounded so a stuck bucket cannot hang requests: give up after 3s or on
	// context cancellation, whichever comes first.
	deadline := time.Now().Add(3 * time.Second)
	var lastReason error
	for {
		now := time.Now().UnixMilli()
		acquired, err := redisChannelAcquire(ctx, r.redis, gateKey, token, r.channelConcurrency, r.channelInterval, now, r.channelGateTTL, r.channelRPM)
		if err == nil && acquired {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// Not every refusal is final. A minimum-interval or RPM refusal
			// clears on its own within a moment, so giving up on the first
			// one turned a 100ms wait into a hard failure. Only a cooldown
			// is final for this channel: another key must be tried instead.
			lastReason = err
			if !gateRefusalIsWaitable(err) {
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		// Sleep just past the per-channel interval so the next attempt lands in
		// a fresh window; capped by remaining budget.
		wait := r.channelInterval
		if wait <= 0 {
			wait = 100 * time.Millisecond
		}
		if rem := time.Until(deadline); wait > rem {
			wait = rem
		}
		if wait > 0 {
			time.Sleep(wait)
		}
	}
	if lastReason != nil {
		return lastReason
	}
	return fmt.Errorf("channel rate limit (wait_timeout)")
}

func redisChannelAcquire(ctx context.Context, client *redis.Client, key, token string, maxConcurrency int, interval time.Duration, now int64, ttl time.Duration, rpm int) (bool, error) {
	script := redis.NewScript(`local active=tonumber(redis.call('HGET',KEYS[1],'active') or '0')
local last=tonumber(redis.call('HGET',KEYS[1],'last_ms') or '0')
local minute=ARGV[2]-ARGV[2]%60000
local bucket=tonumber(redis.call('HGET',KEYS[1],'rpm:'..minute) or '0')
-- Stale-owner takeover: if active is stuck at max concurrency but no request
-- activity for 60s, the slot is leaked (stream abandoned without release).
-- Reset the counter so the gate self-heals instead of blocking for TTL.
if active >= tonumber(ARGV[1]) and tonumber(ARGV[2])-last > 60000 then
	redis.call('HSET',KEYS[1],'active',0)
	local fields=redis.call('HKEYS',KEYS[1])
	for i,k in ipairs(fields) do
		if string.sub(k,1,6)=='owner:' then redis.call('HDEL',KEYS[1],k) end
	end
	active=0
end
-- Return a NEGATIVE reason code instead of a bare 0, so a refusal can be
-- attributed to a specific limit. A bare 0 made "channel rate limit"
-- unattributable: the concurrency cap, the minimum interval, the RPM bucket
-- and the shared cooldown all produced the same opaque error, and the
-- high-frequency sampling of the gate state showed none of them binding.
-- Record the refusal site before returning, so the state that caused it can
-- be read back. Without this the gate refused on a limit that no external
-- sample could see active, and the reason stayed unattributable.
if active >= tonumber(ARGV[1]) then
  redis.call('HSET',KEYS[1],'last_reject','max_concurrency active='..active..' max='..ARGV[1]..' now='..ARGV[2]..' last='..last..' interval='..ARGV[3]..' rpm='..ARGV[6]..' bucket='..bucket)
  return -1
end
if tonumber(ARGV[3]) > 0 and (tonumber(ARGV[2])-last) < tonumber(ARGV[3]) then
  redis.call('HSET',KEYS[1],'last_reject','min_interval now='..ARGV[2]..' last='..last..' interval='..ARGV[3])
  return -2
end
if tonumber(ARGV[6]) > 0 and bucket >= tonumber(ARGV[6]) then
  redis.call('HSET',KEYS[1],'last_reject','rpm_bucket bucket='..bucket..' rpm='..ARGV[6])
  return -3
end
local cool=tonumber(redis.call('HGET',KEYS[1],'cool_until') or '0')
if cool > 0 and tonumber(ARGV[2]) < cool then
  redis.call('HSET',KEYS[1],'last_reject','cooldown cool_until='..cool..' now='..ARGV[2])
  return -4
end
redis.call('HINCRBY',KEYS[1],'active',1)
redis.call('HSET',KEYS[1],'last_ms',ARGV[2],'owner:'..ARGV[4],1)
if tonumber(ARGV[6]) > 0 then redis.call('HINCRBY',KEYS[1],'rpm:'..minute,1) end
redis.call('EXPIRE',KEYS[1],ARGV[5])
return 1`)
	value, err := script.Run(ctx, client, []string{key}, maxConcurrency, now, interval.Milliseconds(), token, int(ttl.Seconds()), rpm).Int()
	if err != nil {
		return false, err
	}
	if value < 0 {
		return false, fmt.Errorf("channel rate limit (%s)", rateGateReason(value))
	}
	return value == 1, nil
}

// gateRefusalIsWaitable reports whether a refusal clears by waiting.
//
//	min_interval — clears in a few hundred milliseconds
//	rpm_bucket   — clears when the minute rolls over
//	max_concurrency — clears when a request finishes
//	cooldown     — does NOT clear on its own; the channel must be swapped
func gateRefusalIsWaitable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return !strings.Contains(msg, "(cooldown)")
}

// rateGateReason names the limit that refused the request.
func rateGateReason(code int) string {
	switch code {
	case -1:
		return "max_concurrency"
	case -2:
		return "min_interval"
	case -3:
		return "rpm_bucket"
	case -4:
		return "cooldown"
	}
	return fmt.Sprintf("unknown_%d", code)
}

func (r *Registry) releaseChannel(id string) {
	if r.redis == nil {
		key := strings.ToLower(strings.TrimSpace(id))
		r.localGateMu.Lock()
		g := r.localGates[key]
		r.localGateMu.Unlock()
		if g == nil {
			return
		}
		g.mu.Lock()
		if g.active > 0 {
			g.active--
		}
		g.cond.Signal()
		g.mu.Unlock()
		return
	}
	key := strings.ToLower(strings.TrimSpace(id))
	// Best-effort decrement; TTL recovers leaked slots.
	_, _ = r.redis.HIncrBy(context.Background(), "llm-gateway:channel-gate:"+key, "active", -1).Result()
}

// CleanupStaleGates removes all channel gate keys on startup to prevent
// stale active counters from blocking requests after a restart.
func (r *Registry) CleanupStaleGates() {
	if r.redis == nil {
		return
	}
	keys, err := r.redis.Keys(context.Background(), "llm-gateway:channel-gate:*").Result()
	if err != nil {
		return
	}
	for _, key := range keys {
		_ = r.redis.Del(context.Background(), key).Err()
	}
	if len(keys) > 0 {
		slog.Info("cleaned stale channel gates", "count", len(keys))
	}
}

func (r *Registry) ResolveChannel(channelID string) Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.channelProviders[strings.ToLower(strings.TrimSpace(channelID))]
}

func (r *Registry) ChatCompletionStream(ctx context.Context, providerName string, req ChatCompletionRequest) (io.ReadCloser, error) {
	provider := r.Resolve(providerName)
	// Keep stream provider selection consistent with non-streaming requests:
	// configured channel credentials take precedence for the model.
	if strings.EqualFold(providerName, "openai") {
		if channelProvider := r.providerForModel(req.Model); channelProvider != nil {
			provider = channelProvider
		}
	}
	if s, ok := provider.(interface {
		ChatCompletionStream(context.Context, ChatCompletionRequest) (io.ReadCloser, error)
	}); ok {
		return s.ChatCompletionStream(ctx, req)
	}
	return nil, fmt.Errorf("provider %s does not support streaming", providerName)
}

func (r *Registry) ChatCompletionStreamOnModel(ctx context.Context, model string, req ChatCompletionRequest) (io.ReadCloser, string, error) {
	if r.modelDailyCapReached(model) {
		return nil, "", r.modelDailyCapError(model)
	}
	var lastErr error
	seen := map[string]bool{}
	for attempt := 0; attempt < 8; attempt++ {
		if ctx.Err() != nil {
			break // caller's deadline fired: do not burn the remaining channels on it
		}
		channel, ok := r.PreferredChannelForModel(model)
		if !ok || seen[channel] {
			break
		}
		seen[channel] = true
		stream, err := r.ChatCompletionStreamOnChannel(ctx, channel, req)
		if err == nil {
			// Counting happens inside …OnChannel, which every path funnels
			// through; recording again here would double-count one call.
			return stream, channel, nil
		}
		lastErr = err
		// Record the failure here: the stream path never went through
		// chatCompletionProvider, so a 429 on one key left no cooldown behind
		// and every subsequent burst paid the same round trip on it again.
		r.recordModelFailure(channel, model, 0, err)
		// A failing credential must not terminate same-model stream failover.
		// The shared cursor advances, so the next iteration tries another key.
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("channel rate gate: no available channel")
	}
	return nil, "", lastErr
}

func (r *Registry) ChatCompletionStreamOnChannel(ctx context.Context, channelID string, req ChatCompletionRequest) (io.ReadCloser, error) {
	// A stream cannot be retried after deltas went out, so a reasoning model
	// with a tiny max_tokens would hand the client a reasoning-only answer.
	applyMinOutputBudget(&req)
	provider := r.ResolveChannel(channelID)
	if provider == nil {
		return nil, fmt.Errorf("channel provider not found: %s", channelID)
	}
	// Same reason as the non-streaming path: the router often preselects the
	// channel, so the daily cap must live here to be enforced at all.
	if r.modelDailyCapReached(req.Model) {
		return nil, r.modelDailyCapError(req.Model)
	}
	if r.budgetExhausted(channelID) {
		return nil, fmt.Errorf("channel rate gate: 5h call budget exhausted for %s", channelID)
	}
	if err := r.acquireChannel(ctx, channelID); err != nil {
		return nil, fmt.Errorf("channel rate gate: %w", err)
	}
	r.recordChannelCall(channelID)
	stream, err := r.ChatCompletionStream(ctx, provider.Name(), req)
	if err != nil {
		r.releaseChannel(channelID)
		return nil, err
	}
	r.recordModelDailyUse(req.Model)
	return &gatedReadCloser{ReadCloser: stream, release: func() { r.releaseChannel(channelID) }}, nil
}

type gatedReadCloser struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (g *gatedReadCloser) Close() error { g.once.Do(g.release); return g.ReadCloser.Close() }

// ChatCompletionOnModel selects the next channel for a model and retries a
// bounded number of times when a channel is temporarily blocked by the local
// rate gate. Provider failures are returned immediately to the normal model
// fallback path; rate-gate exhaustion is returned as a distinct error.
func (r *Registry) ChatCompletionOnModel(ctx context.Context, model string, req ChatCompletionRequest) (ChatCompletionResponse, string, error) {
	if r.modelDailyCapReached(model) {
		return ChatCompletionResponse{}, "", r.modelDailyCapError(model)
	}
	var lastErr error
	seen := map[string]bool{}
	for attempt := 0; attempt < 8; attempt++ {
		if ctx.Err() != nil {
			break // caller's deadline fired: do not burn the remaining channels on it
		}
		channel, ok := r.PreferredChannelForModel(model)
		if !ok || seen[channel] {
			break
		}
		seen[channel] = true
		resp, err := r.ChatCompletionOnChannel(ctx, channel, req)
		if err == nil {
			if resp.Usage.PromptTokens == 0 && resp.Usage.CompletionTokens == 0 {
				resp.Usage = estimateUsage(req, resp)
			}
			return resp, channel, nil
		}
		lastErr = err
		// A failing credential must not terminate same-model failover.
		// PreferredChannelForModel advances the shared cursor, so the next
		// iteration tries the next distinct channel/key.
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("channel rate gate: no available channel")
	}
	return ChatCompletionResponse{}, "", lastErr
}

// estimateUsage fills in a token count for upstreams that return no usage
// block. It is an estimate, not a measurement: it is used so that accounting
// and the usage field stay in the right order of magnitude, not as a basis
// for charging. The real values are always used when the upstream provides
// them.
//
// The ratios are the conservative end: Chinese text runs roughly 1.5
// characters per token, English roughly 4, and the mixed output of this
// deployment lands between the two.
func estimateUsage(req ChatCompletionRequest, resp ChatCompletionResponse) CompletionUsage {
	promptChars := 0
	for _, m := range req.Messages {
		promptChars += len(m.Content)
	}
	completionChars := 0
	for _, c := range resp.Choices {
		completionChars += len(c.Message.Content) + len(c.Message.ReasoningContent)
	}
	promptTokens := (promptChars + 1) / 2
	completionTokens := (completionChars + 1) / 2
	if promptTokens == 0 {
		promptTokens = 1
	}
	if completionTokens == 0 {
		completionTokens = 1
	}
	return CompletionUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	}
}

func (r *Registry) ChatCompletionOnChannel(ctx context.Context, channelID string, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	provider := r.ResolveChannel(channelID)
	if provider == nil {
		return ChatCompletionResponse{}, fmt.Errorf("channel provider not found: %s", channelID)
	}
	// The main request path preselects a channel and calls this method
	// directly, so the per-model daily cap has to be enforced here: hooking
	// only the model-level helpers left the cap unenforced for every
	// router-decided request.
	if r.modelDailyCapReached(req.Model) {
		return ChatCompletionResponse{}, r.modelDailyCapError(req.Model)
	}
	// A router-preselected channel bypasses PreferredChannelForModel, so the
	// rolling 5h call budget has to be enforced here too. The error text keeps
	// the "channel rate gate" prefix so callers fail over to another channel.
	if r.budgetExhausted(channelID) {
		return ChatCompletionResponse{}, fmt.Errorf("channel rate gate: 5h call budget exhausted for %s", channelID)
	}
	if err := r.acquireChannel(ctx, channelID); err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("channel rate gate: %w", err)
	}
	defer r.releaseChannel(channelID)
	r.recordChannelCall(channelID)
	resp, err := r.chatCompletionProvider(ctx, provider, req)
	if err == nil {
		r.recordModelDailyUse(req.Model)
	}
	return resp, err
}

func (r *Registry) Resolve(name string) Provider {
	if provider, ok := r.providers[strings.ToLower(strings.TrimSpace(name))]; ok {
		return provider
	}
	return r.fallback
}

func (r *Registry) providerForModel(model string) Provider {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.channelModels[strings.ToLower(strings.TrimSpace(model))]
	if len(list) == 0 {
		return nil
	}
	// Prefer channels in the order registered by the database ranking:
	// higher measured weight first, then lower measured latency. Skip open
	// circuits so a failing key does not starve healthy siblings.
	for _, p := range list {
		if !r.isOpenLocked(p.Name()) {
			return p
		}
	}
	return list[0]
}

func (r *Registry) isOpenLocked(name string) bool {
	state := r.states[strings.ToLower(strings.TrimSpace(name))]
	if state == nil {
		return false
	}
	return !state.OpenedUntil.IsZero() && time.Now().Before(state.OpenedUntil)
}

func (r *Registry) ChatCompletion(ctx context.Context, providerName string, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	provider := r.Resolve(providerName)
	if strings.EqualFold(providerName, "openai") {
		if channelProvider := r.providerForModel(req.Model); channelProvider != nil {
			provider = channelProvider
		}
	}
	if provider == nil {
		return ChatCompletionResponse{}, fmt.Errorf("provider not found: %s", providerName)
	}
	return r.chatCompletionProvider(ctx, provider, req)
}

func (r *Registry) chatCompletionProvider(ctx context.Context, provider Provider, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	applyMinOutputBudget(&req)
	name := strings.ToLower(strings.TrimSpace(provider.Name()))
	if err := r.beforeCall(name); err != nil {
		return ChatCompletionResponse{}, err
	}

	attempts := r.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	budgetBumped := false
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		started := time.Now()
		resp, err := provider.ChatCompletion(ctx, req)
		latency := time.Since(started)
		if err == nil {
			if responseIsEmptyOrTruncated(resp) {
				err = fmt.Errorf("empty or truncated provider response")
			} else if !budgetBumped && reasoningBudgetExhausted(resp) && bumpReasoningBudget(&req) {
				// Reasoning models (e.g. nex-n2.6) can spend the whole output
				// budget on reasoning tokens and return content="". The body is
				// valid JSON but carries no answer, so probes score the model as
				// broken. Retry once with a larger budget instead.
				budgetBumped = true
				slog.Info("reasoning budget exhausted, retrying with larger max_tokens",
					"provider", name, "model", req.Model, "max_tokens", req.MaxTokens)
				attempt-- // the budget bump must not consume a failure attempt
				continue
			} else {
				r.recordSuccess(name, latency)
				return resp, nil
			}
		}
		lastErr = err
		r.recordModelFailure(name, req.Model, latency, err)
		if attempt == attempts || ctx.Err() != nil || !shouldRetry(name) {
			break
		}
		time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		if err := r.beforeCall(name); err != nil {
			return ChatCompletionResponse{}, err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("provider request failed: %s", name)
	}
	return ChatCompletionResponse{}, lastErr
}

const (
	// reasoningRetryMinBudget is the floor used when a reasoning model burned its
	// whole output budget on reasoning: 128 tokens is enough for most models to
	// emit a short answer.
	reasoningRetryMinBudget = 128
	// reasoningRetryMaxBudget caps the automatic bump so a misdetected response
	// cannot turn a cheap call into an expensive one.
	reasoningRetryMaxBudget = 32768
)

// reasoningBudgetExhausted reports a response whose entire output budget went to
// reasoning tokens: finish_reason=length, empty content, no tool calls and a
// non-empty reasoning block. Callers see such a body as an empty answer.
func reasoningBudgetExhausted(resp ChatCompletionResponse) bool {
	if len(resp.Choices) == 0 {
		return false
	}
	choice := resp.Choices[0]
	if len(choice.Message.ToolCalls) > 0 {
		return false
	}
	if strings.TrimSpace(choice.Message.Content) != "" {
		return false
	}
	if choice.FinishReason != "length" {
		return false
	}
	hasReasoning := strings.TrimSpace(choice.Message.Reasoning) != "" ||
		strings.TrimSpace(choice.Message.ReasoningContent) != ""
	return hasReasoning
}

// bumpReasoningBudget raises req.MaxTokens for one retry. It reports false when
// the request carries no explicit budget (the upstream default already applies)
// or the budget is already at the ceiling.
func bumpReasoningBudget(req *ChatCompletionRequest) bool {
	if req == nil || req.MaxTokens <= 0 {
		return false
	}
	next := req.MaxTokens * 2
	if next < reasoningRetryMinBudget {
		next = reasoningRetryMinBudget
	}
	if next > reasoningRetryMaxBudget {
		next = reasoningRetryMaxBudget
	}
	if next <= req.MaxTokens {
		return false
	}
	req.MaxTokens = next
	return true
}

func responseIsEmptyOrTruncated(resp ChatCompletionResponse) bool {
	if len(resp.Choices) == 0 {
		return true
	}
	choice := resp.Choices[0]
	// Tool-call replies carry content=null by design: a valid response may hold
	// only tool_calls. Treating them as empty breaks function calling entirely.
	if len(choice.Message.ToolCalls) > 0 {
		return false
	}
	// Reasoning models (e.g. SenseNova) may consume all tokens in reasoning
	// leaving content empty. If reasoning has content, the response is valid.
	hasReasoning := strings.TrimSpace(choice.Message.Reasoning) != "" || strings.TrimSpace(choice.Message.ReasoningContent) != ""
	if choice.FinishReason == "length" && !hasReasoning {
		return true
	}
	if choice.FinishReason == "length" && hasReasoning {
		return false // reasoning-only response is valid
	}
	return strings.TrimSpace(choice.Message.Content) == "" && !hasReasoning
}

func (r *Registry) beforeCall(name string) error {
	r.mu.RLock()
	state := r.states[name]
	if state == nil {
		r.mu.RUnlock()
		return nil
	}
	openedUntil := state.OpenedUntil
	r.mu.RUnlock()
	if !openedUntil.IsZero() && time.Now().Before(openedUntil) {
		return fmt.Errorf("provider circuit open: %s until %s", name, openedUntil.UTC().Format(time.RFC3339))
	}
	return nil
}

func (r *Registry) recordSuccess(name string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.ensureStateLocked(name)
	state.Status = "ok"
	state.Enabled = true
	state.FailureCount = 0
	state.LastError = ""
	state.LatencyMS = latency.Milliseconds()
	state.CheckedAt = time.Now().UTC()
	state.OpenedUntil = time.Time{}
	// A success on this channel means the throttle cleared: drop both the
	// escalation and the cooldown for every model it serves, otherwise the pair
	// stays "cooling" until the TTL expires right after it just answered, and
	// the router keeps skipping a channel that is demonstrably working.
	if len(r.modelCoolStreak) > 0 || len(r.modelCoolDowns) > 0 {
		pfx := strings.ToLower(strings.TrimSpace(name)) + "|"
		for k := range r.modelCoolStreak {
			if strings.HasPrefix(k, pfx) {
				delete(r.modelCoolStreak, k)
			}
		}
		for k := range r.modelCoolDowns {
			if !strings.HasPrefix(k, pfx) {
				continue
			}
			delete(r.modelCoolDowns, k)
			if r.redis != nil {
				if model, ok := strings.CutPrefix(k, pfx); ok {
					ctx, cancel := context.WithTimeout(context.Background(), cooldownRedisTimeout)
					_ = r.redis.Del(ctx, modelCooldownKey(name, model)).Err()
					cancel()
				}
			}
		}
	}
}

func (r *Registry) recordFailure(name string, latency time.Duration, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.ensureStateLocked(name)
	state.Enabled = true
	state.LastError = err.Error()
	state.LatencyMS = latency.Milliseconds()
	state.CheckedAt = time.Now().UTC()
	// A 429 (rate limit / quota) is a per-model throttle, not a channel outage.
	// Mark it error so observability sees it, but do not count toward the
	// channel-wide circuit breaker — otherwise one exhausted model (e.g.
	// glm-5.2 quota) takes down every sibling model on the same channel.
	if isThrottleError(err) {
		state.Status = "error"
		// Put the channel on cooldown so other instances skip it too.
		r.markChannelCooldownLocked(name, channelCooldownDurationFor(name))
		return
	}
	state.FailureCount++
	state.Status = "error"
	if state.FailureCount >= r.failureThreshold {
		state.Status = "open"
		state.OpenedUntil = time.Now().UTC().Add(r.openInterval)
	}
}

func (r *Registry) RecordProbe(name string, enabled bool, status string, detail string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.ensureStateLocked(name)
	state.Enabled = enabled
	state.Status = strings.TrimSpace(status)
	if state.Status == "" {
		state.Status = "unknown"
	}
	state.LastError = strings.TrimSpace(detail)
	state.LatencyMS = latency.Milliseconds()
	state.CheckedAt = time.Now().UTC()
	if state.Status == "ok" || state.Status == "disabled" {
		state.FailureCount = 0
		if state.Status == "ok" {
			state.OpenedUntil = time.Time{}
		}
	}
}

// IsProviderOpen reports whether the given provider name is currently
// circuit-open (recent sustained failures). The router uses this to skip
// models whose upstream is unavailable so AUTO routing does not select a
// broken channel.
func (r *Registry) IsProviderOpen(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return false
	}
	state, ok := r.states[key]
	if !ok {
		return false
	}
	return !state.OpenedUntil.IsZero() && time.Now().Before(state.OpenedUntil)
}

func (r *Registry) HealthStatuses() []ProviderHealth {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ProviderHealth, 0, len(r.states))
	for _, state := range r.states {
		out = append(out, state.ProviderHealth)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func (r *Registry) ensureStateLocked(name string) *providerState {
	key := strings.ToLower(strings.TrimSpace(name))
	if state, ok := r.states[key]; ok {
		return state
	}
	state := &providerState{ProviderHealth: ProviderHealth{Name: name, Type: providerType(name), Enabled: true, Status: "unknown"}}
	r.states[key] = state
	return state
}

func providerType(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasPrefix(lower, "mock"):
		return "mock"
	case strings.Contains(lower, "openai"):
		return "openai"
	default:
		return "provider"
	}
}

func shouldRetry(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return !strings.HasPrefix(lower, "mock")
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

type FallbackRoute struct {
	Model    string
	Provider string
	Channel  string
	Reason   string
}

type FallbackResult struct {
	UsedFallback  bool
	Attempts      int
	FinalProvider string
	FinalModel    string
}

func (r *Registry) ChatCompletionWithFallback(ctx context.Context, chain []FallbackRoute, req ChatCompletionRequest) (ChatCompletionResponse, FallbackResult, error) {
	result := FallbackResult{}
	if len(chain) == 0 {
		return ChatCompletionResponse{}, result, fmt.Errorf("fallback chain is empty")
	}
	var lastErr error
	for i, route := range chain {
		providerName := route.Provider
		if providerName == "" {
			providerName = r.Resolve(route.Model).Name()
		}
		provider := r.Resolve(providerName)
		if route.Channel != "" {
			if channelProvider := r.ResolveChannel(route.Channel); channelProvider != nil {
				provider = channelProvider
			}
		}
		if provider == nil {
			lastErr = fmt.Errorf("provider not found: %s", providerName)
			continue
		}
		channelAcquired := ""
		if route.Channel != "" {
			if err := r.acquireChannel(ctx, route.Channel); err != nil {
				lastErr = err
				continue
			}
			channelAcquired = route.Channel
		}
		name := strings.ToLower(strings.TrimSpace(provider.Name()))
		if err := r.beforeCall(name); err != nil {
			if channelAcquired != "" {
				r.releaseChannel(channelAcquired)
			}
			lastErr = err
			continue
		}
		attempts := r.maxRetries + 1
		if attempts < 1 {
			attempts = 1
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			started := time.Now()
			// Each channel serves exactly its own registered model: the request
			// body must name the candidate model or non-primary channels answer
			// 404/model-not-found and the whole chain fails fast (2026-10-28).
			req.Model = route.Model
			resp, err := provider.ChatCompletion(ctx, req)
			latency := time.Since(started)
			if err == nil {
				r.recordSuccess(name, latency)
				result.Attempts = i + 1
				result.FinalProvider = provider.Name()
				result.FinalModel = route.Model
				if channelAcquired != "" {
					r.releaseChannel(channelAcquired)
				}
				return resp, result, nil
			}
			lastErr = err
			// [fix-2026-11-16] 必须带 model 上报失败。
			// 原来这里调 recordFailure(name, ...) 不带 model，于是限流类错误
			// (429 / FreeUsageLimitError) 落进 recordFailure 的 throttle 分支，
			// 那个分支直接 markChannelCooldownLocked 把**整条 channel** 停掉。
			// 实测后果：一个免费模型(deepseek-v4.1-flash-free)额度耗尽，把
			// opencode-go-cli 通道整体冷却，同通道的付费模型 claude-haiku-5-5
			// 7 天成功率被拖到 12.3%(814 次请求 714 次失败)，日志里全是
			// "provider circuit open: opencode-go-cli until ..." 每 10 分钟续期。
			// recordModelFailure 会把限流派错误降到 (channel, model) 粒度的冷却，
			// 不影响同通道的其它模型。
			r.recordModelFailure(name, route.Model, latency, err)
			if attempt == attempts || ctx.Err() != nil || !shouldRetry(name) {
				break
			}
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
			if err := r.beforeCall(name); err != nil {
				lastErr = err
				break
			}
		}
		if channelAcquired != "" {
			r.releaseChannel(channelAcquired)
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("all fallback providers failed")
	}
	return ChatCompletionResponse{}, result, lastErr
}

// retryAfterRefined 用上游的 Retry-After 覆盖估算冷却时间。
// 只认比当前估算更长且不超过 24h 的值 —— 更短的值意味着对方希望我们
// 很快重试，这跟"这个 (channel,model) 已不可用"的语义相反。
const retryAfterMaxCool = 24 * time.Hour

func retryAfterRefined(err error, base time.Duration) time.Duration {
	type retryAfterer interface{ RetryAfter() time.Duration }
	var ra retryAfterer
	if !errors.As(err, &ra) {
		return base
	}
	d := ra.RetryAfter()
	if d <= 0 || d < base {
		return base
	}
	if d > retryAfterMaxCool {
		d = retryAfterMaxCool
	}
	return d
}
