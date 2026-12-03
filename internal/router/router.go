package router

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-gateway/gateway/internal/contextbudget"
	"llm-gateway/gateway/internal/providers"
)

type ModelProfile struct {
	ID           string  `json:"id"`
	Provider     string  `json:"provider"`
	Task         string  `json:"task"`
	Description  string  `json:"description"`
	Capability   float64 `json:"capability"`
	CostScore    float64 `json:"cost_score"`
	LatencyScore float64 `json:"latency_score"`
	HealthScore  float64 `json:"health_score"`
}

type CandidateScore struct {
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	Channel    string  `json:"channel,omitempty"`
	Ability    string  `json:"ability,omitempty"`
	Task       string  `json:"task"`
	TotalScore float64 `json:"total_score"`
	Reason     string  `json:"reason"`
}

type FallbackRoute struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
}

type Decision struct {
	Model         string           `json:"model"`
	Provider      string           `json:"provider"`
	Channel       string           `json:"channel,omitempty"`
	Ability       string           `json:"ability,omitempty"`
	Task          string           `json:"task"`
	RouteMode     string           `json:"route_mode"`
	Reason        string           `json:"reason"`
	Scores        []CandidateScore `json:"scores,omitempty"`
	FallbackModel string           `json:"fallback_model,omitempty"`
	FallbackChain []FallbackRoute  `json:"fallback_chain,omitempty"`
}

type Channel struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Task     string   `json:"task"`
	Enabled  bool     `json:"enabled"`
	Priority int      `json:"priority"`
	Weight   float64  `json:"weight"`
	Tags     []string `json:"tags,omitempty"`
}

type Ability struct {
	ID             string   `json:"id"`
	TenantID       string   `json:"tenant_id,omitempty"`
	RequestedModel string   `json:"requested_model,omitempty"`
	Task           string   `json:"task,omitempty"`
	ChannelIDs     []string `json:"channel_ids"`
	Enabled        bool     `json:"enabled"`
	Priority       int      `json:"priority"`
}

// autoContextWindow is the smallest declared window that may join AUTO.
// 1,000,000 (not 1,048,576) is the boundary vendors actually advertise as "1M":
// deepseek-v4.1-flash, glm-5.3-flash and deepseek-v4-pro all declare 1_000_000,
// and the old 1_048_576 test silently dropped them from every AUTO decision,
// leaving the pool with only the free/longcat members.
const autoContextWindow = 1_000_000

// autoSmallModels: verified small-window free models allowed into AUTO for
// short requests only (contextbudget.Fits still gates by real window).
// Declared via SetModelContextWindows default (1M) so unknown-model filter
// does not drop them; real capacity enforced per-request by Fits().
var autoSmallModels = map[string]int{
	"mimo-v2.5-free":                  200000,
	"muse-spark-1.3-contributor-free": 200000,
}

type Router struct {
	defaultModel       string
	defaultProv        string
	defaultPool        map[string]bool
	registry           []ModelProfile
	channels           map[string]Channel
	abilities          map[string]Ability
	globalPolicy       Policy
	prefixAffinity     map[string]string
	prefixAffinityOn   bool
	affinityAt         map[string]time.Time // local pin age; the map used to live forever
	affinityTTL        time.Duration
	affinityStore      func(family string) (string, bool) // cross-instance pin lookup
	affinitySave       func(family, model string)         // cross-instance pin write
	affinityDelete     func(family string)                // cross-instance pin removal
	modelChannels      map[string][]string
	directModels       map[string]bool
	metrics            map[string]HistoricalMetrics
	healthCheck        func(provider string) bool
	modelAvailable     func(model string) bool
	visionModels       []string       // AUTO multimodal: ordered vision-model candidates
	contextWindows     map[string]int // declared/provider context window
	safeContextWindows map[string]int // measured safe execution window
	modelScores        map[string]ModelScore
	scoresMu           sync.RWMutex
	affinityMu         sync.RWMutex
	persistScore       func(model string, health, latency float64)
	thompsonEnabled    bool
	thompsonDist       map[string][2]float64 // task:model -> [alpha, beta] posterior
	thompsonMu         sync.RWMutex
	circuitBreaker     *ModelCircuitBreaker
}

func New(defaultProvider, defaultModel string) *Router {
	return &Router{
		defaultModel:       defaultModel,
		defaultProv:        defaultProvider,
		defaultPool:        map[string]bool{},
		contextWindows:     map[string]int{},
		safeContextWindows: map[string]int{},
		registry: []ModelProfile{
			{ID: defaultModel, Provider: defaultProvider, Task: "general", Description: "default general model", Capability: 0.82, CostScore: 0.90, LatencyScore: 0.92, HealthScore: 0.95},
		},
	}
}

// CircuitBreaker returns the per-model circuit breaker for external access.
func (r *Router) CircuitBreaker() *ModelCircuitBreaker {
	return r.circuitBreaker
}

func (r *Router) initializeControlPlane() {

	if r.channels == nil {
		r.channels = map[string]Channel{}
	}
	if r.abilities == nil {
		r.abilities = map[string]Ability{}
	}
}

// SetVisionModels sets the ordered candidate list AUTO uses for multimodal
// (image) requests. Text-pool members are never used for images.
func (r *Router) SetVisionModels(models []string) {
	clean := make([]string, 0, len(models))
	for _, m := range models {
		if m = strings.TrimSpace(m); m != "" {
			clean = append(clean, m)
		}
	}
	r.visionModels = clean
}

// pickVisionModel returns the first vision model that currently has a live
// channel. When every candidate is cooling down it still returns the first
// configured model, so a multimodal request gets an explicit vision route (and
// a clear upstream error) rather than being silently sent to a text model.
func (r *Router) pickVisionModel() (string, bool) {
	if len(r.visionModels) == 0 {
		return "", false
	}
	for _, m := range r.visionModels {
		if r.modelAvailable != nil && !r.modelAvailable(m) {
			continue
		}
		if _, ok := r.channelForModel(m); !ok {
			continue
		}
		return m, true
	}
	return r.visionModels[0], true
}

func (r *Router) SetModelContextWindows(windows map[string]int) {
	if r.contextWindows == nil {
		r.contextWindows = make(map[string]int)
	}
	for model, window := range windows {
		if strings.TrimSpace(model) != "" && window > 0 {
			r.contextWindows[strings.ToLower(strings.TrimSpace(model))] = window
		}
	}
}

func (r *Router) SetModelSafeContextWindows(windows map[string]int) {
	if r.safeContextWindows == nil {
		r.safeContextWindows = make(map[string]int)
	}
	for model, window := range windows {
		if strings.TrimSpace(model) != "" && window > 0 {
			r.safeContextWindows[strings.ToLower(strings.TrimSpace(model))] = window
		}
	}
}

func (r *Router) contextWindow(model string) int {
	key := strings.ToLower(strings.TrimSpace(model))
	if window := r.safeContextWindows[key]; window > 0 {
		return window
	}
	return r.contextWindows[key]
}

func (r *Router) declaredContextWindow(model string) int {
	return r.contextWindows[strings.ToLower(strings.TrimSpace(model))]
}

// EffectiveContextWindow exposes the configured/measured safety window for a
// model so the HTTP guard and the router always agree on capacity.
func (r *Router) EffectiveContextWindow(model string) int {
	return r.contextWindow(model)
}

// MaxContextWindow returns the largest configured window (used as the AUTO
// reject ceiling at the HTTP guard).
func (r *Router) MaxContextWindow() int {
	max := 0
	for _, window := range r.contextWindows {
		if window > max {
			max = window
		}
	}
	return max
}

func requestContextTokens(req providers.ChatCompletionRequest) int {
	tools, _ := json.Marshal(req.Tools)
	messages := make([]contextbudget.Message, 0, len(req.Messages))
	for _, msg := range req.Messages {
		messages = append(messages, contextbudget.Message{Role: msg.Role, Content: msg.Content})
	}
	return contextbudget.Estimate(contextbudget.Request{Messages: messages, ToolsJSON: string(tools), MaxOutputTokens: req.MaxTokens})
}

func (r *Router) SetDefaultModelPool(models []string) {
	if r.defaultPool == nil {
		r.defaultPool = make(map[string]bool)
	}
	for _, model := range models {
		model = strings.ToLower(strings.TrimSpace(model))
		if model != "" {
			r.defaultPool[model] = true
		}
	}
}

func (r *Router) Models() []ModelProfile { return r.registry }

func (r *Router) SetChannels(channels []Channel) {
	r.initializeControlPlane()
	r.channels = map[string]Channel{}
	for _, channel := range channels {
		if strings.TrimSpace(channel.ID) == "" {
			continue
		}
		if channel.Weight == 0 {
			channel.Weight = 1
		}
		rtKey := strings.ToLower(strings.TrimSpace(channel.ID)) + ":" + strings.ToLower(strings.TrimSpace(channel.Model))
		r.channels[rtKey] = channel
	}
}

func (r *Router) SetAbilities(abilities []Ability) {
	r.initializeControlPlane()
	r.abilities = map[string]Ability{}
	for _, ability := range abilities {
		if strings.TrimSpace(ability.ID) == "" {
			continue
		}
		r.abilities[strings.ToLower(strings.TrimSpace(ability.ID))] = ability
	}
}

// SetGlobalPolicy 允许在运行时动态注入全局路由策略（常用于动态配置重载）
func (r *Router) SetGlobalPolicy(p Policy) {
	r.globalPolicy = p
}

func (r *Router) Decide(req providers.ChatCompletionRequest) Decision {
	r.initializeControlPlane()
	task := classifyTask(req)
	mode := normalizedRouteMode(req.RouteMode)

	// OpenAI clients send the explicit target in Model. Normalize it into
	// PreferredModel before policy and AUTO routing can replace it.
	if strings.TrimSpace(req.PreferredModel) == "" && strings.TrimSpace(req.Model) != "" && !strings.EqualFold(strings.TrimSpace(req.Model), "AUTO") {
		req.PreferredModel = strings.TrimSpace(req.Model)
	}

	if strings.TrimSpace(req.PreferredModel) != "" {
		if window := r.contextWindow(req.PreferredModel); window > 0 && !contextbudget.Fits(requestContextTokens(req), window, 0.9) {
			return Decision{RouteMode: "context_limit", Reason: "requested context exceeds model safety window"}
		}
		chosen := r.lookup(req.PreferredModel)
		decisionMode := "hybrid"
		if mode == "manual" {
			decisionMode = "manual"
		}
		decision := Decision{Model: chosen.ID, Provider: chosen.Provider, Task: task, RouteMode: decisionMode, Reason: "explicit model specified by caller", Scores: []CandidateScore{{Model: chosen.ID, Provider: chosen.Provider, Task: chosen.Task, TotalScore: 1.0, Reason: "explicit model override"}}}
		if channel, ok := r.channelForModel(chosen.ID); ok {
			decision.Channel = channel.ID
			decision.Provider = channel.Provider
		}
		return decision
	}

	// AUTO + multimodal (image) request: route to a vision model. Text-pool
	// members reject image content or answer nonsense, so 带图请求必须从文本池
	// 分流到已注册的视觉模型。只在真正的 AUTO 请求（无显式模型/候选/通道）生效。
	if req.HasImages() && strings.TrimSpace(req.PreferredModel) == "" &&
		strings.TrimSpace(req.RouteChannel) == "" && len(req.CandidateModels) == 0 {
		if vm, ok := r.pickVisionModel(); ok {
			decision := Decision{
				Model:     vm,
				Provider:  "custom",
				Task:      "vision",
				RouteMode: "vision",
				Reason:    "multimodal request routed to vision model",
			}
			if channel, ok2 := r.channelForModel(vm); ok2 {
				decision.Channel = channel.ID
				decision.Provider = channel.Provider
			}
			return decision
		}
	}

	// 全局策略优先（仅在没有明确模型时）
	if r.globalPolicy != nil {
		if score, err := r.globalPolicy.Execute(req, r); err == nil && score != nil {
			decision := Decision{
				Model:     score.Model,
				Provider:  score.Provider,
				Task:      task,
				RouteMode: "policy",
				Reason:    score.Reason,
				Scores:    []CandidateScore{*score},
			}
			if channel, ok := r.channelForModel(decision.Model); ok {
				decision.Channel = channel.ID
				decision.Provider = channel.Provider
			}
			return decision
		}
	}

	if decision, ok := r.decideByControlPlane(req, task, mode); ok {
		return decision
	}

	pool := filterCandidates(r.registry, req.CandidateModels)
	if len(pool) == 0 && len(r.defaultPool) > 0 {
		for _, item := range r.registry {
			if r.defaultPool[strings.ToLower(strings.TrimSpace(item.ID))] {
				pool = append(pool, item)
			}
		}
	}
	if len(pool) == 0 {
		pool = r.registry
	}
	// The homogeneous-1M window filter applies only to true AUTO requests
	// (no explicit model, no legacy task hint). Legacy task-based routing
	// scores the whole bootstrap registry so task=code can reach
	// deepseek-coder etc., which carry no declared window.
	autoPoolMode := strings.TrimSpace(req.PreferredModel) == "" && strings.TrimSpace(req.TaskHint) == "" && len(req.RouteAbilities) == 0 && strings.TrimSpace(req.RouteChannel) == ""
	if autoPoolMode && len(pool) > 0 {
		required := requestContextTokens(req)
		filtered := make([]ModelProfile, 0, len(pool))
		knownWindows := 0
		for _, item := range pool {
			window := r.declaredContextWindow(item.ID)
			// Verified small models always use their real window (declared
			// defaults to 1M for every pool model at startup, which would
			// over-admit them for long requests). Fits below still gates.
			if small, ok := autoSmallModels[strings.ToLower(strings.TrimSpace(item.ID))]; ok {
				window = small
			} else if window < autoContextWindow {
				// AUTO is a homogeneous 1M pool: a model joins it when it can
				// serve at least 1M. A model that declares MORE than 1M (e.g.
				// glm-5.2 at 2M) is not excluded by the old `!=` test — it was
				// filtered out for being too capable, leaving the pool with a
				// single candidate and every AUTO request pinned to it. Only
				// unknown (0) and smaller-window models are excluded now.
				continue
			}
			knownWindows++
			if contextbudget.Fits(required, window, 0.9) {
				filtered = append(filtered, item)
			}
		}
		if len(filtered) == 0 && knownWindows > 0 {
			return Decision{RouteMode: "long_context_required", Reason: "no candidate model fits the requested context safety window"}
		}
		pool = filtered
	}

	// 剔除当前没有任何可用渠道的成员(全部在冷却/超额), 否则评分仍会把
	// 一个 20 分钟前就被限流的模型选为第一名, 每个请求白等几十秒。
	if r.modelAvailable != nil && len(pool) > 0 {
		usable := make([]ModelProfile, 0, len(pool))
		for _, item := range pool {
			if r.modelAvailable(item.ID) {
				usable = append(usable, item)
			}
		}
		if len(usable) > 0 {
			pool = usable
		} else {
			slog.Warn("all AUTO pool members are cooling; passing through unchanged", "count", len(pool))
		}
	}

	// Sticky routing by prompt prefix (AUTO mode only, no explicit model).
	if r.prefixAffinityOn && strings.TrimSpace(req.PrefixFamily) != "" {
		r.affinityMu.RLock()
		pinned := r.prefixAffinity[req.PrefixFamily]
		at := r.affinityAt[req.PrefixFamily]
		ttl := r.affinityTTL
		r.affinityMu.RUnlock()
		// Reading a pin must not renew it: the local map used to be permanent,
		// so a pin outlived the 24h TTL the shared store applies and kept
		// steering AUTO traffic at a model nobody intended to keep.
		if pinned != "" && ttl > 0 && !at.IsZero() && time.Since(at) > ttl {
			r.affinityMu.Lock()
			delete(r.prefixAffinity, req.PrefixFamily)
			delete(r.affinityAt, req.PrefixFamily)
			r.affinityMu.Unlock()
			pinned = ""
		}
		// Cross-instance: nginx round-robins 3 gateway processes, each with its
		// own map. Consult the shared store when the local map misses.
		if pinned == "" && r.affinityStore != nil {
			if v, ok := r.affinityStore(req.PrefixFamily); ok {
				pinned = v
			}
		}
		// A pin outlives pool edits (24h TTL in Redis), so a model removed from
		// DEFAULT_MODEL_POOL would keep receiving AUTO traffic and bypass the
		// pool's capacity rules. Ignore pins that are no longer pool members.
		if pinned != "" && len(r.defaultPool) > 0 && !r.defaultPool[strings.ToLower(strings.TrimSpace(pinned))] {
			pinned = ""
		}
		// 粘性 pin 还要看"这个模型现在还有活渠道吗": longcat 这类按小时记额度的
		// 成员被 pin 住后, 桶一空就每个请求都 429, 客户端直接看到 rate limit
		// 并降级到别的模型。pin 到没有可用渠道的模型没有意义。
		if pinned != "" && r.modelAvailable != nil && !r.modelAvailable(strings.TrimSpace(pinned)) {
			slog.Info("prefix affinity pin skipped: model has no usable channel", "model", pinned)
			pinned = ""
		}
		if pinned != "" {
			if prof := r.lookup(pinned); prof.Provider != "" {
				decision := Decision{Model: prof.ID, Provider: prof.Provider, Task: task, RouteMode: "prefix_affinity", Reason: "prefix_family pinned to previous model", Scores: []CandidateScore{{Model: prof.ID, Provider: prof.Provider, Task: prof.Task, TotalScore: 1.0, Reason: "sticky prefix"}}}
				// The pinned model is a single point of failure unless the decision
				// carries a fallback chain: a dead/flaky pin (404 on its channel)
				// returned a raw 500 to the caller. Append the ranked rest of the
				// pool so the server failover loop has next candidates. (2026-10-28)
				for _, sc := range r.scoreCandidates(pool, task) {
					if strings.EqualFold(sc.Model, prof.ID) {
						continue
					}
					decision.Scores = append(decision.Scores, sc)
					decision.FallbackChain = append(decision.FallbackChain, FallbackRoute{Model: sc.Model, Provider: sc.Provider, Reason: "prefix_affinity fallback"})
				}
				if channel, ok := r.channelForModel(prof.ID); ok {
					decision.Channel = channel.ID
					decision.Provider = channel.Provider
				}
				return decision
			}
		}
	}

	scores := r.scoreCandidates(pool, task)
	if r.thompsonEnabled {
		_models := make([]string, 0, len(scores))
		for _, sc := range scores {
			_models = append(_models, sc.Model)
		}
		slog.Info("thompson candidates", "task", task, "count", len(scores), "models", _models)
		// Thompson Sampling: sample from the Beta posterior and blend.
		// Early on (few observations) the posterior dominates -> exploration;
		// as counts grow the deterministic score reasserts -> exploitation.
		for i := range scores {
			ts := r.thompsonSample(task, scores[i].Model)
			scores[i].TotalScore = 0.4*scores[i].TotalScore + 0.6*ts
		}
		sort.Slice(scores, func(i, j int) bool { return scores[i].TotalScore > scores[j].TotalScore })
	}
	if len(scores) == 0 {
		fallback := r.lookup(r.defaultModel)
		return Decision{Model: fallback.ID, Provider: fallback.Provider, Task: task, RouteMode: mode, Reason: "fallback to default model"}
	}

	best := scores[0]
	decision := Decision{Model: best.Model, Provider: best.Provider, Task: task, RouteMode: mode, Reason: best.Reason, Scores: scores}
	if channel, ok := r.channelForModel(best.Model); ok {
		decision.Channel = channel.ID
		decision.Provider = channel.Provider
	}
	if r.prefixAffinityOn && strings.TrimSpace(req.PrefixFamily) != "" {
		r.prefixAffinityPin(req.PrefixFamily, best.Model)
	}
	if len(scores) > 1 {
		decision.FallbackModel = scores[1].Model
		chain := make([]FallbackRoute, 0, len(scores)-1)
		for _, s := range scores[1:] {
			chain = append(chain, FallbackRoute{Model: s.Model, Provider: s.Provider, Reason: s.Reason})
		}
		decision.FallbackChain = chain
	}
	return decision
}

func (r *Router) decideByControlPlane(req providers.ChatCompletionRequest, task, mode string) (Decision, bool) {
	if strings.TrimSpace(req.RouteChannel) != "" {
		channel, ok := r.lookupChannel(req.RouteChannel)
		if !ok || !channel.Enabled {
			return Decision{}, false
		}
		profile := r.lookup(channel.Model)
		profile.Provider = channel.Provider
		return Decision{
			Model:     profile.ID,
			Provider:  profile.Provider,
			Channel:   channel.ID,
			Task:      task,
			RouteMode: "channel",
			Reason:    "explicit route_channel requested",
			Scores:    []CandidateScore{{Model: profile.ID, Provider: profile.Provider, Channel: channel.ID, Task: profile.Task, TotalScore: 1.0, Reason: "explicit route_channel override"}},
		}, true
	}

	if len(req.RouteAbilities) == 0 {
		return Decision{}, false
	}

	type routeCandidate struct {
		ability Ability
		channel Channel
		profile ModelProfile
		score   float64
		reason  string
	}

	candidates := make([]routeCandidate, 0)
	for _, abilityID := range req.RouteAbilities {
		ability, ok := r.lookupAbility(abilityID)
		if !ok || !ability.Enabled {
			continue
		}
		if ability.Task != "" && !strings.EqualFold(ability.Task, task) {
			continue
		}
		if ability.RequestedModel != "" && strings.TrimSpace(req.Model) != "" && !strings.EqualFold(ability.RequestedModel, req.Model) {
			continue
		}
		for _, channelID := range ability.ChannelIDs {
			channel, ok := r.lookupChannel(channelID)
			if !ok || !channel.Enabled {
				continue
			}
			profile := r.lookup(channel.Model)
			profile.Provider = channel.Provider
			baseScore := r.scoreCandidates([]ModelProfile{profile}, task)[0]
			priorityBoost := 0.0
			if ability.Priority > 0 {
				priorityBoost += 1.0 / float64(ability.Priority)
			}
			if channel.Priority > 0 {
				priorityBoost += 1.0 / float64(channel.Priority)
			}
			weightedScore := baseScore.TotalScore + priorityBoost + channel.Weight*0.01
			candidates = append(candidates, routeCandidate{
				ability: ability,
				channel: channel,
				profile: profile,
				score:   weightedScore,
				reason:  fmt.Sprintf("ability %s matched channel %s", ability.ID, channel.ID),
			})
		}
	}

	if len(candidates) == 0 {
		return Decision{}, false
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	scores := make([]CandidateScore, 0, len(candidates))
	for _, candidate := range candidates {
		scores = append(scores, CandidateScore{
			Model:      candidate.profile.ID,
			Provider:   candidate.profile.Provider,
			Channel:    candidate.channel.ID,
			Ability:    candidate.ability.ID,
			Task:       candidate.profile.Task,
			TotalScore: candidate.score,
			Reason:     candidate.reason,
		})
	}
	decision := Decision{
		Model:     candidates[0].profile.ID,
		Provider:  candidates[0].profile.Provider,
		Channel:   candidates[0].channel.ID,
		Ability:   candidates[0].ability.ID,
		Task:      task,
		RouteMode: "ability",
		Reason:    candidates[0].reason,
		Scores:    scores,
	}
	if len(candidates) > 1 {
		decision.FallbackModel = candidates[1].profile.ID
	}
	return decision, true
}

// classifyText extracts the text a task decision should be made from.
//
// Only user turns are considered, and normally only the last one: the task is
// what the user is asking for now. When the last turn is too short to classify
// on its own (a bare "改成 python 的" needs the turn before it), the previous
// user turn is prepended.
func classifyText(msgs []providers.ChatMessage) string {
	var users []string
	for _, m := range msgs {
		if strings.EqualFold(strings.TrimSpace(m.Role), "user") {
			users = append(users, strings.ToLower(m.Content))
		}
	}
	if len(users) == 0 {
		return ""
	}
	last := users[len(users)-1]
	if len(last) < 24 && len(users) > 1 {
		return users[len(users)-2] + " " + last
	}
	return last
}

// ClassifyTask maps a request to code / analysis / general based on the
// user's request text (see classifyText). Exported so the council usage
// path can record the same task the AUTO router computed.
func ClassifyTask(req providers.ChatCompletionRequest) string {
	return classifyTask(req)
}

func classifyTask(req providers.ChatCompletionRequest) string {
	if hint := strings.TrimSpace(strings.ToLower(req.TaskHint)); hint != "" {
		return hint
	}
	// Classify the user's actual request, not the whole conversation:
	// concatenating every message let a system prompt (or one old assistant
	// turn) mentioning "code" flip the task for the entire thread.
	text := classifyText(req.Messages)
	switch {
	case strings.Contains(text, "code"), strings.Contains(text, "golang"), strings.Contains(text, "python"), strings.Contains(text, "hello world"), strings.Contains(text, "软件"), strings.Contains(text, "开发"), strings.Contains(text, "代码"),
		strings.Contains(text, "bash"), strings.Contains(text, "shell"), strings.Contains(text, "shellcode"),
		strings.Contains(text, "javascript"), strings.Contains(text, "typescript"), strings.Contains(text, "java "),
		strings.Contains(text, "rust"), strings.Contains(text, "c++"), strings.Contains(text, "sql"),
		strings.Contains(text, "docker"), strings.Contains(text, "kubernetes"), strings.Contains(text, "nginx"),
		strings.Contains(text, "正则"), strings.Contains(text, "脚本"), strings.Contains(text, "函数"), strings.Contains(text, "接口"),
		strings.Contains(text, "函数"), strings.Contains(text, "编译"), strings.Contains(text, "调试"):
		return "code"
	case strings.Contains(text, "analyze"), strings.Contains(text, "分析"), strings.Contains(text, "report"), strings.Contains(text, "总结"),
		strings.Contains(text, "归纳"), strings.Contains(text, "对比"), strings.Contains(text, "评估"):
		return "analysis"
	default:
		return "general"
	}
}

func (r *Router) lookup(model string) ModelProfile {
	for _, item := range r.registry {
		if strings.EqualFold(item.ID, model) {
			return item
		}
	}
	return ModelProfile{ID: model, Provider: r.defaultProv, Task: "general", Description: "externally supplied model", Capability: 0.8, CostScore: 0.8, LatencyScore: 0.8, HealthScore: 0.8}
}

func filterCandidates(registry []ModelProfile, candidates []string) []ModelProfile {
	if len(candidates) == 0 {
		return nil
	}
	var out []ModelProfile
	for _, candidate := range candidates {
		for _, item := range registry {
			if strings.EqualFold(item.ID, candidate) {
				out = append(out, item)
			}
		}
	}
	return out
}

func (r *Router) lookupChannel(channelID string) (Channel, bool) {
	r.initializeControlPlane()
	key := strings.ToLower(strings.TrimSpace(channelID))
	if ch, ok := r.channels[key]; ok {
		return ch, true
	}
	for _, ch := range r.channels {
		if strings.ToLower(strings.TrimSpace(ch.ID)) == key {
			return ch, true
		}
	}
	return Channel{}, false
}

func (r *Router) lookupAbility(abilityID string) (Ability, bool) {
	r.initializeControlPlane()
	ability, ok := r.abilities[strings.ToLower(strings.TrimSpace(abilityID))]
	return ability, ok
}

func defaultChannelID(item ModelProfile) string {
	provider := strings.ToLower(strings.TrimSpace(item.Provider))
	model := strings.ToLower(strings.TrimSpace(item.ID))
	provider = strings.ReplaceAll(provider, " ", "-")
	model = strings.ReplaceAll(model, " ", "-")
	return provider + ":" + model
}

func normalizedRouteMode(mode string) string {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "manual" || mode == "hybrid" {
		return mode
	}
	return "auto"
}

// ModelScore is a model's learned identity card. Health and Latency come from
// live usage; Capability and CostScore are the data-derived capability tier and
// cost efficiency. A zero field means "unknown — fall back to the static
// ModelProfile value", so older persisted score maps keep working unchanged.
type ModelScore struct {
	Health     float64
	Latency    float64
	Capability float64 // 0 = unknown
	CostScore  float64 // 0 = unknown
}

func (r *Router) scoreCandidates(models []ModelProfile, targetTask string) []CandidateScore {
	scores := make([]CandidateScore, 0, len(models))
	for _, item := range models {
		// Skip circuit-open models: consecutive failures triggered the breaker.
		if r.circuitBreaker != nil && r.circuitBreaker.IsCircuitOpen(item.ID) {
			continue
		}
		taskBoost := 0.72
		reason := "general weighted routing"
		if item.Task == targetTask {
			taskBoost = 1.0
			// Only claim a capability match when the match is discriminating.
			// With every model declaring "general", a general request matches
			// all of them and the phrase reads as signal where there is none.
			if targetTask == "general" {
				reason = "general weighted routing"
			} else {
				reason = "task-based routing matched model capability"
			}
		}
		health := item.HealthScore
		latency := item.LatencyScore
		capability := item.Capability
		if r != nil {
			r.scoresMu.RLock()
			ls, ok := r.modelScores[strings.ToLower(strings.TrimSpace(item.ID))]
			r.scoresMu.RUnlock()
			if ok {
				if ls.Health > 0 {
					health = ls.Health
				}
				if ls.Latency > 0 {
					latency = ls.Latency
				}
				if ls.Capability > 0 {
					capability = ls.Capability
				}
			}
		}
		// Cost is intentionally excluded from AUTO routing (pool-wide policy,
		// 2026-10-28): free-tier pool, competition is on capability/latency/health only.
		// Weights renormalized to sum 1.0 after dropping costScore*0.20.
		total := capability*0.45*taskBoost + latency*0.30 + health*0.25
		// A learned health score below 0.5 means the model has been failing in
		// production. Without the penalty a single fully-healthy upstream can
		// outrank every other pool model permanently, which leaves AUTO with no
		// fallback the moment that upstream reports overload. Keep degraded
		// models eligible but never dominant.
		if health > 0 && health < 0.5 {
			total *= 0.3
		}
		scores = append(scores, CandidateScore{Model: item.ID, Provider: item.Provider, Task: item.Task, TotalScore: total, Reason: reason})
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i].TotalScore > scores[j].TotalScore })
	return scores
}

// EffectiveScores returns every routable registered model's live routing score,
// computed with exactly the formula scoreCandidates applies (including learned
// health/latency/capability/cost and the degraded-health penalty). This is the
// truthful answer to "what are AUTO's actual routing scores" — the /v1/models
// ModelProfile fields are only the static seed and must not be read as the rank.
func (r *Router) EffectiveScores() []CandidateScore {
	return r.scoreCandidates(r.registry, "general")
}

type HistoricalMetrics struct {
	Requests       int64
	Successes      int64
	TotalLatencyMs float64
	TotalCost      float64
}

// SetThompsonEnabled toggles Thompson Sampling exploration in AUTO routing.
func (r *Router) SetThompsonEnabled(on bool) {
	r.thompsonMu.Lock()
	defer r.thompsonMu.Unlock()
	r.thompsonEnabled = on
	if on && r.thompsonDist == nil {
		r.thompsonDist = make(map[string][2]float64)
	}
}

// thompsonSample returns the sampled score for (task, model), lazily
// initializing a uniform Beta(1,1) prior. Falls back to mean when disabled.
func (r *Router) thompsonSample(task, model string) float64 {
	r.thompsonMu.RLock()
	defer r.thompsonMu.RUnlock()
	if !r.thompsonEnabled {
		return 0.5
	}
	key := task + ":" + model
	ab, ok := r.thompsonDist[key]
	if !ok {
		ab = [2]float64{1, 1}
	}
	alpha, beta := ab[0], ab[1]
	// Normal approximation when sample count is large; true Beta draw otherwise.
	// Sparse posteriors must SAMPLE, not return the mean: the mean collapses every
	// cold model to the same 0.5, argmax then locks AUTO onto the incumbent and
	// new pool members never accumulate observations (exploration deadlock,
	// 2026-10-28). High variance at low counts is the exploration mechanism.
	if alpha+beta > 30 {
		mean := alpha / (alpha + beta)
		variance := (alpha * beta) / ((alpha + beta) * (alpha + beta) * (alpha + beta + 1))
		std := math.Sqrt(variance)
		v := mean + std*rand.NormFloat64()
		if v < 0 {
			v = 0
		} else if v > 1 {
			v = 1
		}
		return v
	}
	return sampleBeta(alpha, beta)
}

// sampleGamma draws from Gamma(shape) via Marsaglia-Tsang (shape >= 1 path,
// boost for shape < 1). Used by sampleBeta for Thompson posterior draws.
func sampleGamma(shape float64) float64 {
	if shape < 1 {
		return sampleGamma(shape+1) * math.Pow(rand.Float64(), 1.0/shape)
	}
	d := shape - 1.0/3.0
	c := 1.0 / math.Sqrt(9.0*d)
	for {
		var x, v float64
		for {
			x = rand.NormFloat64()
			v = 1.0 + c*x
			if v > 0 {
				break
			}
		}
		v = v * v * v
		u := rand.Float64()
		if u < 1-0.0331*x*x*x*x {
			return d * v
		}
		if math.Log(u) < 0.5*x*x+d*(1-v+math.Log(v)) {
			return d * v
		}
	}
}

// sampleBeta draws from Beta(a, b) via two gamma draws: X/(X+Y).
func sampleBeta(a, b float64) float64 {
	x := sampleGamma(a)
	y := sampleGamma(b)
	if x+y <= 0 {
		return 0.5
	}
	return x / (x + y)
}

// thompsonUpdate adjusts the Beta posterior with the EMA-derived reward.
func (r *Router) thompsonUpdate(task, model string, reward float64) {
	if !r.thompsonEnabled {
		return
	}
	r.thompsonMu.Lock()
	defer r.thompsonMu.Unlock()
	key := task + ":" + model
	ab, ok := r.thompsonDist[key]
	if !ok {
		ab = [2]float64{1, 1}
	}
	ab[0] += reward * 0.1
	ab[1] += (1 - reward) * 0.1
	r.thompsonDist[key] = ab
}

func (r *Router) RecordFeedback(task, model string, latencyMs float64, cost float64, success bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return
	}
	successScore := 0.0
	if success {
		successScore = 1.0
	}
	latencyObserved := 1.0 - math.Min(1.0, latencyMs/5000.0)

	// modelScores is written on every request (via writeBillingAsync) and by
	// the periodic SetModelScores loader. Without this lock Go aborts the whole
	// process with "fatal error: concurrent map writes".
	r.scoresMu.Lock()
	if r.modelScores == nil {
		r.modelScores = make(map[string]ModelScore)
	}
	prev, ok := r.modelScores[model]
	if !ok {
		prev = ModelScore{Health: 0.95, Latency: 0.92}
	}
	health := 0.7*prev.Health + 0.3*successScore
	latency := 0.7*prev.Latency + 0.3*latencyObserved
	if health < 0.05 {
		health = 0.05
	}
	if latency < 0.05 {
		latency = 0.05
	}
	r.modelScores[model] = ModelScore{
		Health:     health,
		Latency:    latency,
		Capability: prev.Capability,
		CostScore:  prev.CostScore,
	}
	r.scoresMu.Unlock()

	if r.persistScore != nil {
		r.persistScore(model, health, latency)
	}
	// Thompson posterior update: reward blends success and latency.
	reward := 0.6*successScore + 0.4*latencyObserved
	r.thompsonUpdate(task, model, reward)
}
func (r *Router) RegisterProductionModel(model, provider, task, description string) {
	model = strings.TrimSpace(model)
	provider = strings.TrimSpace(provider)
	if model == "" || provider == "" {
		return
	}
	for _, item := range r.registry {
		if strings.EqualFold(item.ID, model) {
			return
		}
	}
	if task == "" {
		task = "general"
	}
	r.registry = append(r.registry, ModelProfile{ID: model, Provider: provider, Task: task, Description: description, Capability: 0.8, CostScore: 0.8, LatencyScore: 0.8, HealthScore: 0.8})
}
func (r *Router) RegisterProductionChannelModel(channelID, model string) {
	channelID = strings.TrimSpace(channelID)
	model = strings.ToLower(strings.TrimSpace(model))
	if channelID == "" || model == "" {
		return
	}
	for _, ids := range r.modelChannels {
		for _, existing := range ids {
			if strings.EqualFold(existing, channelID) {
				return
			}
		}
	}
	if r.modelChannels == nil {
		r.modelChannels = make(map[string][]string)
	}
	r.modelChannels[model] = append(r.modelChannels[model], channelID)
}
func (r *Router) MarkDirectModel(model string) {
	if r.directModels == nil {
		r.directModels = make(map[string]bool)
	}
	r.directModels[strings.ToLower(strings.TrimSpace(model))] = true
}
func (r *Router) LoadHistoricalMetrics(metrics map[string]HistoricalMetrics) {
	if r.metrics == nil {
		r.metrics = make(map[string]HistoricalMetrics)
	}
	r.metrics = metrics
}
func (r *Router) SetProviderHealthChecker(check func(provider string) bool) {
	r.healthCheck = check
}

// SetModelAvailabilityCheck wires the live "does this model still have a usable
// channel" probe (cooldown/budget aware). nil disables filtering.
func (r *Router) SetModelAvailabilityCheck(check func(model string) bool) {
	r.modelAvailable = check
}
func (r *Router) SetAffinityStore(load func(family string) (string, bool), save func(family, model string)) {
	r.affinityStore = load
	r.affinitySave = save
}

// SetAffinityDelete registers the cross-instance pin removal used by
// ClearAffinity. Keeping it separate lets a caller wire only the Redis half.
func (r *Router) SetAffinityDelete(del func(family string)) {
	r.affinityDelete = del
}

// ClearAffinity drops a sticky pin in this process and in the shared store.
//
// The local map used to have no expiry at all: Redis dropped the pin after 24h
// but the process kept routing to it until restart, so a stale model could
// outlive the shared TTL indefinitely.
func (r *Router) ClearAffinity(family string) {
	family = strings.TrimSpace(family)
	if family == "" {
		return
	}
	r.affinityMu.Lock()
	delete(r.prefixAffinity, family)
	if r.affinityAt != nil {
		delete(r.affinityAt, family)
	}
	r.affinityMu.Unlock()
	if r.affinityDelete != nil {
		r.affinityDelete(family)
	}
}

func (r *Router) SetPrefixFamilyAffinity(on bool) {
	if r.prefixAffinity == nil {
		r.prefixAffinity = make(map[string]string)
	}
	if r.affinityAt == nil {
		r.affinityAt = make(map[string]time.Time)
	}
	if r.affinityTTL <= 0 {
		// Mirror the 24h TTL the Redis half applies, so both sides expire
		// together. Override with PREFIX_FAMILY_AFFINITY_TTL_HOURS.
		r.affinityTTL = 24 * time.Hour
		if v := strings.TrimSpace(os.Getenv("PREFIX_FAMILY_AFFINITY_TTL_HOURS")); v != "" {
			if h, err := strconv.ParseFloat(v, 64); err == nil && h > 0 {
				r.affinityTTL = time.Duration(h * float64(time.Hour))
			}
		}
	}
	r.prefixAffinityOn = on
}
func (r *Router) channelForModel(model string) (Channel, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return Channel{}, false
	}
	matches := make([]Channel, 0)
	for _, ch := range r.channels {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ch.ID)), "openai:") {
			continue
		}
		if strings.EqualFold(ch.Model, model) && ch.Enabled {
			matches = append(matches, ch)
		}
	}
	if len(matches) == 0 {
		return Channel{}, false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		iSynthetic := strings.HasPrefix(strings.ToLower(matches[i].ID), "openai:")
		jSynthetic := strings.HasPrefix(strings.ToLower(matches[j].ID), "openai:")
		if iSynthetic != jSynthetic {
			return !iSynthetic
		}
		if matches[i].Weight != matches[j].Weight {
			return matches[i].Weight > matches[j].Weight
		}
		if matches[i].Priority != matches[j].Priority {
			return matches[i].Priority > matches[j].Priority
		}
		return strings.ToLower(matches[i].ID) < strings.ToLower(matches[j].ID)
	})
	return matches[0], true
}
func (r *Router) prefixAffinityPin(family, provider string) string {
	if !r.prefixAffinityOn || family == "" {
		return ""
	}
	r.affinityMu.Lock()
	defer r.affinityMu.Unlock()
	if p, ok := r.prefixAffinity[family]; ok {
		at := r.affinityAt[family]
		if r.affinityTTL <= 0 || at.IsZero() || time.Since(at) <= r.affinityTTL {
			return p
		}
		// Expired entry: fall through and re-pin with a fresh timestamp.
	}
	if provider != "" {
		r.prefixAffinity[family] = provider
		if r.affinityAt == nil {
			r.affinityAt = make(map[string]time.Time)
		}
		r.affinityAt[family] = time.Now()
		if r.affinitySave != nil {
			r.affinitySave(family, provider)
		}
	}
	return provider
}

// SetModelScores loads persisted per-model health/latency scores (startup).
func (r *Router) SetModelScores(scores map[string]ModelScore) {
	r.scoresMu.Lock()
	defer r.scoresMu.Unlock()
	if r.modelScores == nil {
		r.modelScores = make(map[string]ModelScore)
	}
	for m, s := range scores {
		r.modelScores[strings.ToLower(strings.TrimSpace(m))] = s
	}
}

// SetPersistScore registers the callback used to persist learned scores.
func (r *Router) SetPersistScore(fn func(model string, health, latency float64)) {
	r.persistScore = fn
}
