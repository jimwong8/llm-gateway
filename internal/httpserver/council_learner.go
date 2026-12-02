// Council self-learning: dynamic candidate discovery + quality-profile driven
// selection. Implements the "Learning to Route" (kNN-free, prompt-agnostic) and
// "FlyRoute" (capability profiling from live traffic) ideas in a form that
// matches this gateway's data: usage_events carries success/latency/tokens but
// NOT prompt text, so routing cannot use embedding search over past prompts.
//
// Instead we learn over an observable task-type bucket derived from cheap
// prompt features (length, script, code markers), and a per-(model,bucket)
// quality profile accumulated from real council runs. New models that appear in
// channels join the candidate pool automatically; models that disappear leave
// automatically. The council therefore keeps its capability when the models
// underneath it are replaced.
package httpserver

import (
	"context"
	"database/sql"
	"log/slog"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// councilTaskBucket is a coarse, prompt-text-free task class.
type councilTaskBucket string

const (
	bucketGeneral councilTaskBucket = "general"
	bucketCode    councilTaskBucket = "code"
	bucketChinese councilTaskBucket = "chinese"
	bucketMath    councilTaskBucket = "math"
	bucketLong    councilTaskBucket = "long"
)

// councilDebugSelection turns on per-candidate selection diagnostics.
// Off by default: the log fires on every council request.
var councilDebugSelection = os.Getenv("COUNCIL_DEBUG_SELECTION") == "1"

// councilLearnerCandidateCount: how many learned candidates the council fans out to.
// councilCandidateProfile is the learned quality profile of one candidate model
// inside one task bucket.
type councilCandidateProfile struct {
	Model         string            `json:"model"`
	Bucket        councilTaskBucket `json:"bucket"`
	SuccessRate   float64           `json:"success_rate"`
	AvgLatency    float64           `json:"avg_latency_ms"`
	Observations  int               `json:"observations"`
	ContextWindow int               `json:"context_window"`
	Score         float64           `json:"score"`
	UpdatedAt     time.Time         `json:"updated_at"`
	// CouncilObservations counts evidence gathered BY the council itself
	// (i.e. this model actually ran as a council candidate in this bucket).
	// Global history says the model is generally reliable; only this says it
	// survives the council's parallel fan-out, where several upstreams compete
	// for the same per-account rate limit. A model can be fine alone and empty
	// in parallel, so council evidence must outrank global history.
	CouncilObservations int     `json:"council_observations"`
	CouncilSuccessRate  float64 `json:"council_success_rate"`
	CouncilAvgLatency   float64 `json:"council_avg_latency_ms"`
	HasCouncilEvidence  bool    `json:"has_council_evidence"`
	// CouncilContested counts verdicts where at least two candidates actually
	// answered. A model that "wins" only because the others returned blank
	// has proven nothing, so the win rate is computed over contested verdicts.
	CouncilContested int `json:"council_contested"`

	// councilDeltaMode marks a payload whose council counters are a DELTA
	// to be added to the stored row. When false the payload carries the
	// absolute value and overwrites it.
	councilDeltaMode bool

	EvidenceSet string `json:"evidence_set"`
}

// councilLearner maintains the council's learned candidate pool and profiles.
type councilLearner struct {
	mu       sync.RWMutex
	db       *sql.DB
	profiles map[string]map[councilTaskBucket]*councilCandidateProfile
	// explicit pins always win over learned selection.
	pinnedCandidates []string
	pinnedSynth      string
	// staticCandidates is the operator-approved candidate set. It does NOT
	// constrain selection (that is pinnedCandidates' job) — the prober uses it
	// to spend its budget on the models the council actually runs.
	staticCandidates []string
	// allowedModels is the hard universe for learned council selection. When
	// empty, tests or legacy callers remain unconstrained. When set, neither
	// candidate selection, synthesizer selection, nor probe targeting may use
	// a model outside it.
	allowedModels map[string]bool
	// isAvailable reports whether a model currently has a usable channel in the
	// live registry. Learned selection must never pick a model that was taken
	// offline — that is exactly the churn case the learner exists to survive.
	isAvailable     func(model string) bool
	lastRefresh     time.Time
	refreshInterval time.Duration
	enabled         bool
	// persistQueue serialises profile writes through one worker. Spawning a
	// goroutine per write opened an unbounded number of Postgres connections
	// (observed: "sorry, too many clients already (53300)" against a
	// max_connections of 100), which also silently dropped profile updates.
	persistQueue chan councilCandidateProfile
}

const (
	councilLearnerRefreshInterval = 5 * time.Minute
	// minObservations before a learned profile is trusted over the static default.
	councilMinObservations = 20
	// councilStrongEvidence: contested verdicts needed before the direct
	// measurement outweighs the global-success proxy.
	councilStrongEvidence = 10
	// councilStrongWeight: how much the direct measurement counts once that
	// threshold is met.
	councilStrongWeight = 0.85
	// minCouncilObservations before council-run evidence overrides global history.
	// Kept low: an empty response under parallel fan-out is decisive evidence
	// that the model cannot serve as a council candidate, and waiting for a
	// larger sample just means more failed council runs in the meantime.
	councilMinCouncilObservations = 3
	// councilExileMinObservations: never exile on a small sample. A floored
	// model is never selected again, so it can never earn new observations to
	// recover from — exile must require enough evidence to be sure.
	councilExileMinObservations = 20
	// councilExileRate: Wilson 95% lower bound below which a model is genuinely
	// unsuitable (clearly worse than a coin flip), not merely unlucky.
	councilExileRate = 0.30

	// learned profiles older than this are discarded (model may be gone).
	councilProfileTTL = 7 * 24 * time.Hour

	// councilCandidateMinDefault is the floor on the candidate count. Three is
	// the documented sweet spot: the second candidate gives the biggest jump
	// and a fourth can degrade.
	councilCandidateMinDefault = 3
	// councilMinProvidersDefault is how many distinct upstreams the
	// candidate set must span, so one provider's rate limit cannot take the
	// whole council down at once.
	councilMinProvidersDefault = 2
)

func newCouncilLearner(db *sql.DB, pinnedCandidates []string, pinnedSynth string, enabled bool, isAvailable func(model string) bool) *councilLearner {
	return &councilLearner{
		db:               db,
		profiles:         map[string]map[councilTaskBucket]*councilCandidateProfile{},
		pinnedCandidates: pinnedCandidates,
		pinnedSynth:      pinnedSynth,
		staticCandidates: pinnedCandidates,
		persistQueue:     make(chan councilCandidateProfile, 2048),
		isAvailable:      isAvailable,
		refreshInterval:  councilLearnerRefreshInterval,
		enabled:          enabled,
	}
}

// classifyCouncilBucket derives a task bucket from cheap prompt features.
// No model call, no embedding — just length, script and code markers.
func classifyCouncilBucket(prompt string) councilTaskBucket {
	trimmed := strings.TrimSpace(prompt)
	if len(trimmed) > 12000 {
		return bucketLong
	}
	lower := strings.ToLower(trimmed)
	codeMarkers := []string{"```", "def ", "function ", "class ", "import ", "#!/", "public ", "select ", "where ", "curl ", "git ", "docker ", "kubectl ", "nginx ", "sql"}
	for _, m := range codeMarkers {
		if strings.Contains(lower, m) {
			return bucketCode
		}
	}
	// Chinese detection: any CJK ideograph.
	hasCJK := false
	for _, r := range trimmed {
		if r >= 0x4E00 && r <= 0x9FFF {
			hasCJK = true
			break
		}
	}
	if hasCJK {
		return bucketChinese
	}
	mathMarkers := []string{"calculate", "compute", "solve", "equation", "sum of", "product of", "how many", "what is the probability", "derivative", "integral"}
	for _, m := range mathMarkers {
		if strings.Contains(lower, m) {
			return bucketMath
		}
	}
	return bucketGeneral
}

// refreshProfiles rebuilds the learned profiles from usage_events.
// Only successful-and-observed traffic counts; failures are folded in as a
// bounded penalty (VDF SEEMR's "failure loop" idea) so a model that starts
// failing drops out of selection without being erased.
func (l *councilLearner) refreshProfiles(ctx context.Context) {
	if !l.enabled || l.db == nil {
		return
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT model,
		       count(*) FILTER (WHERE success) AS ok,
		       count(*) AS total,
		       coalesce(avg(latency_ms), 0) AS avg_lat
		FROM usage_events
		WHERE created_at > now() - interval '14 days'
		  AND model IS NOT NULL AND model <> ''
		  AND route_channel IS NOT NULL
		GROUP BY model
	`)
	if err != nil {
		return
	}
	defer rows.Close()

	type agg struct {
		ok, total int
		avgLat    float64
	}
	byModel := map[string]*agg{}
	for rows.Next() {
		var m string
		var a agg
		if err := rows.Scan(&m, &a.ok, &a.total, &a.avgLat); err != nil {
			continue
		}
		byModel[m] = &a
	}
	rows.Close()
	if len(byModel) == 0 {
		return
	}

	// Context windows come from model_limits (probed), so selection can prefer
	// models that can carry the request.
	ctxWindow := map[string]int{}
	if rows2, err := l.db.QueryContext(ctx, `
		SELECT model, max(safe_context_window) FROM model_limits
		WHERE safe_context_window > 0 GROUP BY model
	`); err == nil {
		for rows2.Next() {
			var m string
			var w int
			if rows2.Scan(&m, &w) == nil {
				ctxWindow[m] = w
			}
		}
		rows2.Close()
	}

	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for m, a := range byModel {
		if a.total < 5 {
			continue
		}
		succ := float64(a.ok) / float64(a.total)
		// The global profile is the model-level prior. It lands in the general
		// bucket; the task-specific buckets are refined only by observe() from
		// real council runs, so bucket knowledge is never fabricated.
		if l.profiles[m] == nil {
			l.profiles[m] = map[councilTaskBucket]*councilCandidateProfile{}
		}
		p, ok := l.profiles[m][bucketGeneral]
		if !ok {
			p = &councilCandidateProfile{Model: m, Bucket: bucketGeneral}
			l.profiles[m][bucketGeneral] = p
		}
		// Global history updates the model-level view only. Bucket-level
		// observations and council evidence are owned by observe(); clobbering
		// them here would erase everything the learner just learned.
		p.SuccessRate = succ
		p.AvgLatency = a.avgLat
		p.ContextWindow = ctxWindow[m]
		if p.Observations < a.total {
			p.Observations = a.total
		}
		p.Score = councilScore(p)
		p.UpdatedAt = now
		// Persist only the model-level view. The council_* columns are owned by
		// observe() and applyFeedback() and are accumulated in SQL; writing an
		// absolute value here would double-count or wipe that evidence.
		l.persistProfileAsync(councilCandidateProfile{
			Model:         p.Model,
			Bucket:        p.Bucket,
			SuccessRate:   p.SuccessRate,
			AvgLatency:    p.AvgLatency,
			Observations:  p.Observations,
			ContextWindow: p.ContextWindow,
		})
	}
	// Drop profiles for models that vanished from traffic.
	for m, buckets := range l.profiles {
		if _, ok := byModel[m]; !ok {
			for _, p := range buckets {
				if now.Sub(p.UpdatedAt) > councilProfileTTL {
					delete(buckets, p.Bucket)
				}
			}
			if len(buckets) == 0 {
				delete(l.profiles, m)
			}
		}
	}
	l.lastRefresh = now
}

// wilsonLower returns the lower bound of the Wilson score interval at 95%
// confidence. Small samples with mediocre rates stay near 0.5 instead of
// being treated as certain failures.
func wilsonLower(succ float64, n int) float64 {
	if n <= 0 {
		return 0
	}
	if succ < 0 {
		succ = 0
	}
	if succ > 1 {
		succ = 1
	}
	z := 1.96
	fn := float64(n)
	denom := 1 + z*z/fn
	centre := succ + z*z/(2*fn)
	margin := z * math.Sqrt(succ*(1-succ)/fn+z*z/(4*fn*fn))
	lo := (centre - margin) / denom
	if lo < 0 {
		return 0
	}
	return lo
}

// Latency: 1s -> 1.0, 30s -> 0.0. Success: hard floor at 0.5.
//
// Observation-count confidence: a 20-sample 100% success rate is far weaker
// evidence than a 5000-sample 92% rate. Without this weighting a rarely-used
// model with a lucky streak wins the selection and then receives even less
// traffic — the classic cold-start trap. The reliability factor shrinks the
// success component toward the prior (0.5) when evidence is thin.
func councilScore(p *councilCandidateProfile) float64 {
	lat := 1.0 - (p.AvgLatency-1000)/29000.0
	if lat < 0 {
		lat = 0
	}
	if lat > 1 {
		lat = 1
	}
	// Exile only when the evidence is decisive. A raw rate below 0.5 used to
	// floor a model permanently on as few as five samples; since a floored
	// model is never selected again, its rate could never recover (the
	// cold-start death spiral). The Wilson lower bound makes small samples
	// earn the benefit of the doubt.
	if p.Observations >= councilExileMinObservations &&
		wilsonLower(p.SuccessRate, p.Observations) < councilExileRate {
		return 0.05
	}
	// Reliability: how much the observed success rate is trusted.
	// n=20 -> 0.091, n=100 -> 0.333, n=200+ -> 0.5, n=1000+ -> 0.833
	reliability := float64(p.Observations) / (float64(p.Observations) + 200.0)
	shrunkSucc := 0.5 + (p.SuccessRate-0.5)*reliability
	score := 0.35*lat + 0.65*shrunkSucc

	// Council evidence outranks global history. A model whose council-run
	// success rate is far below its global rate is being throttled by the
	// parallel fan-out and must not win the selection on its history alone.
	if p.HasCouncilEvidence && p.CouncilObservations >= councilMinCouncilObservations {
		cl := 1.0 - (p.CouncilAvgLatency-1000)/29000.0
		if cl < 0 {
			cl = 0
		}
		if cl > 1 {
			cl = 1
		}
		// Confidence is based on CONTESTED verdicts (real head-to-head), and the
		// denominator is deliberately generous: seven lucky wins must not
		// outweigh three hundred real ones.
		contested := p.CouncilContested
		if contested <= 0 {
			contested = p.CouncilObservations
		}
		crel := float64(contested) / (float64(contested) + 20.0)
		cshrunk := 0.5 + (p.CouncilSuccessRate-0.5)*crel
		councilScore := 0.35*cl + 0.65*cshrunk
		// Blend, weighted toward council evidence as it accumulates. Direct
		// quality measurement (real tasks, judged) is a STRONGER signal than
		// the global success rate, which only measures "the request did not
		// error" and is systematically unfair to models whose traffic barely
		// shows up in usage_events. Once a model has enough head-to-head
		// verdicts, the measurement should dominate the proxy.
		w := crel
		if contested >= councilStrongEvidence {
			w = councilStrongWeight
		}
		score = (1-w)*score + w*councilScore
		// A model that is globally fine but empty under parallel fan-out is
		// pinned near the floor until it proves itself in council. The 0.5
		// cutoff matches the global rule: below half success it is unsuitable.
		if p.CouncilObservations >= councilExileMinObservations &&
			wilsonLower(p.CouncilSuccessRate, p.CouncilObservations) < councilExileRate {
			return 0.05
		}
	}
	if score > 1 {
		score = 1
	}
	return score
}

// observe folds one real council run back into the learned profiles.
// A candidate that produced content updates its success rate (EMA); a candidate
// that failed is penalised. This is the online learning loop: the council
// measures its own members and reshapes future selection.
func (l *councilLearner) observe(model string, bucket councilTaskBucket, ok bool, latencyMs int64, contested int) {
	if model == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.profiles[model] == nil {
		l.profiles[model] = map[councilTaskBucket]*councilCandidateProfile{}
	}
	p, exists := l.profiles[model][bucket]
	if !exists {
		p = &councilCandidateProfile{Model: model, Bucket: bucket, SuccessRate: 0.5, AvgLatency: 3000}
		l.profiles[model][bucket] = p
	}
	// Keep the model-level general profile in sync so a model that only ever
	// appears in council runs still has a general-bucket entry.
	if bucket != bucketGeneral {
		g, gok := l.profiles[model][bucketGeneral]
		if !gok {
			g = &councilCandidateProfile{Model: model, Bucket: bucketGeneral, SuccessRate: 0.5, AvgLatency: 3000}
			l.profiles[model][bucketGeneral] = g
		}
		ga := 0.1
		if ok {
			g.SuccessRate = (1-ga)*g.SuccessRate + ga*1.0
		} else {
			g.SuccessRate = (1-ga)*g.SuccessRate + ga*0.0
		}
		if latencyMs > 0 {
			g.AvgLatency = 0.9*g.AvgLatency + 0.1*float64(latencyMs)
		}
		g.Observations++
		g.Score = councilScore(g)
		g.UpdatedAt = time.Now()
		// A DELTA, not the whole profile. The profile's council counters are
		// running totals; handing them to an accumulating upsert adds the
		// total to itself on every observation. That is what drove
		// council_observations to 2.05e9 and then to
		// "pq: integer out of range (22003)".
		sample := 0.0
		if ok {
			sample = 1.0
		}
		l.persistProfileAsync(councilCandidateProfile{
			Model:               g.Model,
			Bucket:              g.Bucket,
			SuccessRate:         g.SuccessRate,
			AvgLatency:          g.AvgLatency,
			Observations:        g.Observations,
			ContextWindow:       g.ContextWindow,
			CouncilObservations: 1,
			CouncilSuccessRate:  sample,
			CouncilContested:    0,
			CouncilAvgLatency:   float64(latencyMs),
			HasCouncilEvidence:  true,
			councilDeltaMode:    true,
		})
	}
	if contested > 0 {
		p.CouncilContested += contested
	}
	alpha := 0.2
	if ok {
		p.SuccessRate = (1-alpha)*p.SuccessRate + alpha*1.0
	} else {
		p.SuccessRate = (1-alpha)*p.SuccessRate + alpha*0.0
	}
	if latencyMs > 0 {
		p.AvgLatency = 0.8*p.AvgLatency + 0.2*float64(latencyMs)
	}
	p.Observations++
	p.UpdatedAt = time.Now()

	// Council-specific evidence: this model's behaviour under parallel fan-out.
	if !p.HasCouncilEvidence {
		p.HasCouncilEvidence = true
		p.CouncilSuccessRate = 0.5
		p.CouncilAvgLatency = 3000
	}
	ca := 0.3
	if ok {
		p.CouncilSuccessRate = (1-ca)*p.CouncilSuccessRate + ca*1.0
	} else {
		p.CouncilSuccessRate = (1-ca)*p.CouncilSuccessRate + ca*0.0
	}
	if latencyMs > 0 {
		p.CouncilAvgLatency = 0.7*p.CouncilAvgLatency + 0.3*float64(latencyMs)
	}
	p.CouncilObservations++

	p.Score = councilScore(p)
	// Persist a DELTA (one observation) so the SQL upsert can accumulate without
	// losing concurrent writes. The in-memory value stays a fast EMA for
	// selection; the table holds the exact count-weighted mean.
	l.persistProfileAsync(councilCandidateProfile{
		Model:               p.Model,
		Bucket:              p.Bucket,
		SuccessRate:         p.SuccessRate,
		AvgLatency:          p.AvgLatency,
		Observations:        p.Observations,
		ContextWindow:       p.ContextWindow,
		CouncilObservations: 1,
		CouncilSuccessRate: func() float64 {
			if ok {
				return 1.0
			}
			return 0.0
		}(),
		CouncilContested:   contested,
		CouncilAvgLatency:  float64(latencyMs),
		HasCouncilEvidence: true,
		councilDeltaMode:   true,
		Score:              p.Score,
	})
}

// modelAllowed reports whether a model may be used for learned council
// selection. An empty allow-list is the legacy/test path, where the caller has
// not installed a hard universe.
func (l *councilLearner) modelAllowed(model string) bool {
	if len(l.allowedModels) == 0 {
		return true
	}
	return l.allowedModels[strings.TrimSpace(model)]
}

// selectCandidates returns the candidate models to fan out for a bucket.
// Learned selection only takes over when enough observations exist AND the
// learned set differs from the pinned set. Explicit pins always win so an
// operator can override learning.
func (l *councilLearner) selectCandidates(bucket councilTaskBucket, fallback []string, n int) []string {
	if !l.enabled {
		return fallback
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if len(l.pinnedCandidates) > 0 {
		filtered := make([]string, 0, len(l.pinnedCandidates))
		for _, m := range l.pinnedCandidates {
			if l.modelAllowed(m) {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) > 0 {
			return filtered
		}
	}
	staticSet := map[string]bool{}
	for _, m := range fallback {
		staticSet[m] = true
	}
	type scored struct {
		model    string
		score    float64
		obs      int
		inStatic bool
	}
	var cands []scored
	for m, buckets := range l.profiles {
		if !l.modelAllowed(m) {
			continue
		}
		p, ok := buckets[bucket]
		// A bucket-level profile counts on its OWN council evidence even when its
		// global observation count is small: bucket profiles are only ever fed
		// by observe()/applyFeedback(), so they accumulate far fewer samples
		// than the model-level view. Gating them on the global threshold threw
		// away every real-task measurement.
		hasBucketEvidence := ok && p.CouncilObservations >= councilMinCouncilObservations
		if !ok || (!hasBucketEvidence && p.Observations < councilMinObservations) {
			// Thin bucket: fall back to the model-level general profile.
			p, ok = buckets[bucketGeneral]
			if !ok || p.Observations < councilMinObservations {
				continue
			}
		}
		// Recompute rather than trusting the persisted score: that column is a
		// snapshot from an older scoring revision, and a stale high score once
		// kept a 17.5%-quality model in the candidate set.
		cur := councilScore(p)
		if cur <= 0.05 {
			if councilDebugSelection {
				slog.Info("council candidate dropped", "bucket", string(bucket),
					"model", m, "reason", "score<=0.05", "score", cur,
					"success_rate", p.SuccessRate, "observations", p.Observations,
					"council_observations", p.CouncilObservations,
					"council_success_rate", p.CouncilSuccessRate,
					"council_contested", p.CouncilContested)
			}
			continue
		}
		// A model that lost its channel must not be selected: the whole point of
		// the learner is to survive model churn, not to route into a dead end.
		if l.isAvailable != nil && !l.isAvailable(m) {
			if councilDebugSelection {
				slog.Info("council candidate dropped", "bucket", string(bucket),
					"model", m, "reason", "no available channel", "score", cur)
			}
			continue
		}
		cands = append(cands, scored{model: m, score: cur, obs: p.Observations, inStatic: staticSet[m]})
	}
	if len(cands) == 0 {
		if len(l.allowedModels) == 0 {
			return fallback
		}
		allowedFallback := make([]string, 0, len(fallback))
		for _, m := range fallback {
			if l.modelAllowed(m) {
				allowedFallback = append(allowedFallback, m)
			}
		}
		return allowedFallback
	}
	// Prefer candidates that are both learned-good AND part of the operator's
	// static set: those are the ones already proven to work in this council.
	// Only when no static member survives do we accept a purely learned pick.
	hasStatic := false
	for _, c := range cands {
		if c.inStatic {
			hasStatic = true
			break
		}
	}
	if hasStatic {
		filtered := cands[:0]
		for _, c := range cands {
			if c.inStatic {
				filtered = append(filtered, c)
			}
		}
		cands = filtered
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].obs > cands[j].obs
	})
	if councilDebugSelection {
		for _, c := range cands {
			slog.Info("council candidate scored", "bucket", string(bucket),
				"model", c.model, "score", c.score, "obs", c.obs, "static", c.inStatic)
		}
	}
	// Diversity constraint: at most one model per family. MoA's value comes
	// from combining DIFFERENT capabilities; three spellings of the same
	// upstream (deepseek-v4.1-flash / deepseek-v4-1-flash / cb/deepseek-v4.1-flash)
	// are one capability seen three times, and their errors are correlated.
	out := make([]string, 0, n)
	seenFamily := map[string]bool{}
	for _, c := range cands {
		if len(out) >= n {
			break
		}
		fam := councilModelFamily(c.model)
		if seenFamily[fam] {
			continue
		}
		seenFamily[fam] = true
		out = append(out, c.model)
	}
	// Keep at least two candidates when the static set can still serve them.
	// A council of one is a council of zero: the fan-out adds nothing, and the
	// synthesizer would only be re-stating one answer. Weak-but-available
	// candidates are appended AFTER the strong ones, so they act as a
	// resilience backstop rather than as a quality drag.
	// The floor is three, not two. A council of two is barely a council, and
	// the MoA literature puts the gain at the third candidate (2nd model
	// biggest gain, 4+ can degrade). A candidate that scores badly is still
	// a seat: the synthesizer exists to pick the good material out of
	// different answers, so the structure is a constraint and the score
	// only orders the seats within it.
	minSeats := councilCandidateMin()
	if len(out) < minSeats && len(fallback) > 1 {
		for _, m := range fallback {
			if len(out) >= minSeats {
				break
			}
			if !l.modelAllowed(m) {
				continue
			}
			if seenFamily[councilModelFamily(m)] {
				continue
			}
			if l.isAvailable != nil && !l.isAvailable(m) {
				continue
			}
			seenFamily[councilModelFamily(m)] = true
			out = append(out, m)
		}
	}
	// The provider spread that used to live here APPENDED a seat when every
	// candidate shared a base_url, so the council ran four candidates
	// instead of the three it was configured for — a third more tokens and
	// latency for nothing. It was also judging "provider" by base_url,
	// which collapses SenseNova's nine independent API keys into one
	// upstream and therefore demanded a spread that the round-robin already
	// provides. The real single point is the SYNTHESIZER, and
	// COUNCIL_SYNTH_FALLBACK_MODELS covers it.
	if len(out) == 0 {
		if len(l.allowedModels) == 0 {
			return fallback
		}
		allowedFallback := make([]string, 0, len(fallback))
		for _, m := range fallback {
			if l.modelAllowed(m) {
				allowedFallback = append(allowedFallback, m)
			}
		}
		return allowedFallback
	}
	return out
}

// providerOf returns the upstream base URL a model is served from, so the
// selector can keep the candidate set from collapsing onto one provider.
func (l *councilLearner) providerOf(model string) string {
	if l.db == nil {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(model))
	var base string
	err := l.db.QueryRow(
		"SELECT base_url FROM channels WHERE status='active' AND models @> ARRAY[$1]::text[] LIMIT 1",
		key).Scan(&base)
	if err != nil {
		return ""
	}
	return base
}

// councilCandidateMin is the floor on the number of candidates.
func councilCandidateMin() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_CANDIDATE_MIN")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return councilCandidateMinDefault
}

// councilMinProviders is how many distinct upstreams the candidate set must
// span.
func councilMinProviders() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_MIN_PROVIDERS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 1 {
			return n
		}
	}
	return councilMinProvidersDefault
}

// councilModelFamily groups model spellings that are the same underlying
// capability, so the selector can keep the candidate set diverse.
func councilModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	// drop a provider prefix (cb/, nvidia/, openrouter/, ...)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	m = strings.TrimSuffix(m, ":free")
	m = strings.TrimSuffix(m, "-flash")
	m = strings.TrimSuffix(m, "-lite")
	// keep the leading vendor token: "deepseek-v4.1-flash" -> "deepseek",
	// "glm-5.2" -> "glm", "kimi-k3" -> "kimi", "qwen3.8-max" -> "qwen3.8"
	for i, r := range m {
		if r == '-' || r == '_' {
			return m[:i]
		}
	}
	return m
}

// synthModel picks the synthesizer for a bucket, preferring a learned profile
// with enough observations and a large context window (it must digest every
// candidate answer).
func (l *councilLearner) synthModel(bucket councilTaskBucket, fallback string) string {
	if !l.enabled {
		return fallback
	}
	if l.pinnedSynth != "" && l.modelAllowed(l.pinnedSynth) {
		return l.pinnedSynth
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	best := ""
	bestScore := 0.0
	for m, buckets := range l.profiles {
		if !l.modelAllowed(m) {
			continue
		}
		p, ok := buckets[bucket]
		hasBucketEvidence := ok && p.CouncilObservations >= councilMinCouncilObservations
		if !ok || (!hasBucketEvidence && p.Observations < councilMinObservations) {
			p, ok = buckets[bucketGeneral]
			if !ok || p.Observations < councilMinObservations {
				continue
			}
		}
		// Synthesizer must carry the combined candidate answers. An unknown
		// context window (0) is not a reason to skip — only a known-small one is.
		if p.ContextWindow > 0 && p.ContextWindow < 400000 {
			continue
		}
		if l.isAvailable != nil && !l.isAvailable(m) {
			continue
		}
		cur := councilScore(p)
		if cur > bestScore {
			bestScore = cur
			best = m
		}
	}
	if best == "" {
		if !l.modelAllowed(fallback) {
			return ""
		}
		return fallback
	}
	return best
}

// snapshot returns a copy of the learned profiles for the admin endpoint.
func (l *councilLearner) snapshot() map[string][]councilCandidateProfile {
	out := map[string][]councilCandidateProfile{}
	l.mu.RLock()
	defer l.mu.RUnlock()
	for m, buckets := range l.profiles {
		for _, p := range buckets {
			out[m] = append(out[m], *p)
		}
	}
	return out
}

// ensureSchema creates the persistent profile table. The learner must survive
// a Gateway restart: an in-memory-only learner would lose everything it
// learned on every deploy, which defeats the purpose.
func (l *councilLearner) ensureSchema(ctx context.Context) error {
	if l.db == nil {
		return nil
	}
	// The profile key is (model, bucket): one row per model per task bucket.
	// An earlier version keyed on model alone, which made the per-bucket upsert
	// impossible. Migrate that shape if it is still present.
	l.migrateProfileKey(ctx)
	_, err := l.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS council_profiles (
			model                text NOT NULL,
			bucket               text NOT NULL DEFAULT 'general',
			success_rate         double precision NOT NULL DEFAULT 0.5,
			avg_latency_ms       double precision NOT NULL DEFAULT 3000,
			observations         int NOT NULL DEFAULT 0,
			context_window       bigint NOT NULL DEFAULT 0,
			council_observations int NOT NULL DEFAULT 0,
			council_success_rate double precision NOT NULL DEFAULT 0.5,
			council_avg_latency  double precision NOT NULL DEFAULT 0,
			has_council_evidence boolean NOT NULL DEFAULT false,
			score                double precision NOT NULL DEFAULT 0,
			council_contested    int NOT NULL DEFAULT 0,
			evidence_set         text NOT NULL DEFAULT '',
			updated_at           timestamptz NOT NULL DEFAULT now(),
			PRIMARY KEY (model, bucket)
		)
	`)
	return err
}

// migrateProfileKey rebuilds a legacy council_profiles table that was keyed on
// model alone. Rows are carried over (bucketed to "general") so no learned
// evidence is lost.
func (l *councilLearner) migrateProfileKey(ctx context.Context) {
	var exists bool
	if err := l.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='council_profiles')`,
	).Scan(&exists); err != nil || !exists {
		return
	}
	// Is there a composite (model,bucket) primary key already?
	var composite bool
	if err := l.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_index i
			JOIN pg_attribute a1 ON a1.attrelid = i.indrelid AND a1.attnum = i.indkey[0]
			JOIN pg_attribute a2 ON a2.attrelid = i.indrelid AND a2.attnum = i.indkey[1]
			WHERE i.indrelid = 'council_profiles'::regclass AND i.indisprimary
			  AND a1.attname = 'model' AND a2.attname = 'bucket'
		)`).Scan(&composite); err != nil || composite {
		return
	}
	var rows int
	_ = l.db.QueryRowContext(ctx, `SELECT count(*) FROM council_profiles`).Scan(&rows)
	if rows > 0 {
		slog.Warn("council_profiles has legacy key with rows; migrating", "rows", rows)
	}
	_, _ = l.db.ExecContext(ctx, `
		ALTER TABLE council_profiles RENAME TO council_profiles_legacy_mig`)
	_, _ = l.db.ExecContext(ctx, `
		CREATE TABLE council_profiles (
			model                text NOT NULL,
			bucket               text NOT NULL DEFAULT 'general',
			success_rate         double precision NOT NULL DEFAULT 0.5,
			avg_latency_ms       double precision NOT NULL DEFAULT 3000,
			observations         int NOT NULL DEFAULT 0,
			context_window       bigint NOT NULL DEFAULT 0,
			council_observations int NOT NULL DEFAULT 0,
			council_success_rate double precision NOT NULL DEFAULT 0.5,
			council_avg_latency  double precision NOT NULL DEFAULT 0,
			has_council_evidence boolean NOT NULL DEFAULT false,
			score                double precision NOT NULL DEFAULT 0,
			updated_at           timestamptz NOT NULL DEFAULT now(),
			PRIMARY KEY (model, bucket)
		)`)
	// Add columns added after the table was first created.
	_, _ = l.db.ExecContext(ctx, `ALTER TABLE council_profiles ADD COLUMN IF NOT EXISTS council_contested int NOT NULL DEFAULT 0`)
	_, _ = l.db.ExecContext(ctx, `ALTER TABLE council_profiles ADD COLUMN IF NOT EXISTS evidence_set text NOT NULL DEFAULT ''`)
	_, _ = l.db.ExecContext(ctx, `
		INSERT INTO council_profiles
			(model, bucket, success_rate, avg_latency_ms, observations, context_window,
			 council_observations, council_success_rate, council_avg_latency,
			 has_council_evidence, score, updated_at, council_contested)
		SELECT model, 'general', success_rate, avg_latency_ms, observations, context_window,
		       council_observations, council_success_rate, council_avg_latency,
		       has_council_evidence, score, updated_at,
		       COALESCE(council_contested, 0)
		FROM council_profiles_legacy_mig
		ON CONFLICT (model, bucket) DO NOTHING`)
	_, _ = l.db.ExecContext(ctx, `DROP TABLE IF EXISTS council_profiles_legacy_mig`)
	slog.Info("migrated council_profiles to composite (model,bucket) key")
}

// loadProfiles restores learned profiles from the database.
func (l *councilLearner) loadProfiles(ctx context.Context) {
	if l.db == nil {
		return
	}
	// The column list MUST match the Scan destinations exactly. They drifted
	// apart once: the query selected 12 columns while the Scan asked for 13
	// (council_contested), so every row failed to scan and the learner came
	// up with zero profiles — silently, because the error was only logged
	// twice. It then ran in a permanently cold state, ignoring every win rate
	// it had accumulated, for as long as the process stayed up.
	rows, err := l.db.QueryContext(ctx, `
		SELECT model, bucket, success_rate, avg_latency_ms, observations,
		       context_window, council_observations, council_success_rate,
		       council_avg_latency, has_council_evidence, score, updated_at,
		       council_contested, evidence_set
		FROM council_profiles
	`)
	if err != nil {
		return
	}
	defer rows.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	loaded, skipped := 0, 0
	for rows.Next() {
		var p councilCandidateProfile
		var bucket string
		var hasEvid bool
		if err := rows.Scan(&p.Model, &bucket, &p.SuccessRate, &p.AvgLatency,
			&p.Observations, &p.ContextWindow, &p.CouncilObservations,
			&p.CouncilSuccessRate, &p.CouncilAvgLatency, &hasEvid, &p.Score, &p.UpdatedAt,
			&p.CouncilContested, &p.EvidenceSet); err != nil {
			skipped++
			if skipped <= 2 {
				slog.Warn("council profile scan failed", "err", err)
			}
			continue
		}
		p.Bucket = councilTaskBucket(bucket)
		p.HasCouncilEvidence = hasEvid
		if l.profiles[p.Model] == nil {
			l.profiles[p.Model] = map[councilTaskBucket]*councilCandidateProfile{}
		}
		cp := p
		// Recompute from the persisted evidence instead of trusting the stored
		// score. The column is a snapshot of whatever councilScore() said when
		// the row was last written, so changing the scoring rules leaves every
		// untouched row frozen under the OLD rules — a model exiled by the old
		// hard-0.5 cutoff stays exiled at 0.05 forever, and the fix never takes
		// effect for it. Measured 2026-11-22: deepseek-v4.1-flash still carried
		// score=0.050 written on 11-21, hours after the Wilson rewrite shipped.
		cp.Score = councilScore(&cp)
		l.profiles[p.Model][p.Bucket] = &cp
		loaded++
	}
	slog.Info("council learner loaded persisted profiles", "loaded", loaded, "skipped", skipped)
	if loaded == 0 && skipped > 0 {
		// Every row failed to scan: the learner is running blind with no
		// evidence at all. This must never look like a normal cold start.
		slog.Error("council learner loaded ZERO profiles despite rows in the table; "+
			"the learner will run without evidence", "skipped", skipped)
	} else if skipped > 0 {
		slog.Warn("council learner skipped some profiles", "loaded", loaded, "skipped", skipped)
	}
}

// persistProfile writes one profile row. Called from observe() so the learning
// survives restarts without blocking the request path.
//
// The council evidence columns are ACCUMULATED in SQL, not overwritten. An
// absolute-value upsert loses updates whenever two writers touch the same row
// concurrently (probe round and benchmark feedback can overlap): the later write
// silently reverts the earlier one's observation count, which can undo a
// demotion the learner already earned. The success rate is therefore a
// count-weighted running mean computed inside the upsert.
func (l *councilLearner) persistProfile(p *councilCandidateProfile) {
	if l.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := l.db.ExecContext(ctx, `
		INSERT INTO council_profiles
			(model, bucket, success_rate, avg_latency_ms, observations, context_window,
			 council_observations, council_success_rate, council_avg_latency,
			 has_council_evidence, score, updated_at, council_contested, evidence_set)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,now(),$12,$13)
		ON CONFLICT (model, bucket) DO UPDATE SET
			success_rate = EXCLUDED.success_rate,
			avg_latency_ms = EXCLUDED.avg_latency_ms,
			observations = GREATEST(council_profiles.observations, EXCLUDED.observations),
			context_window = GREATEST(council_profiles.context_window, EXCLUDED.context_window),
			council_observations = CASE WHEN $14
				THEN council_profiles.council_observations + EXCLUDED.council_observations
				ELSE EXCLUDED.council_observations END,
			council_contested = CASE WHEN $14
				THEN council_profiles.council_contested + EXCLUDED.council_contested
				ELSE EXCLUDED.council_contested END,
			council_success_rate = CASE WHEN $14
				THEN COALESCE((
					(council_profiles.council_success_rate * council_profiles.council_observations) +
					(EXCLUDED.council_success_rate * EXCLUDED.council_observations)
				) / NULLIF(council_profiles.council_observations + EXCLUDED.council_observations, 0),
					council_profiles.council_success_rate, EXCLUDED.council_success_rate)
				ELSE EXCLUDED.council_success_rate END,
			council_avg_latency = CASE WHEN $14
				THEN COALESCE((
					(council_profiles.council_avg_latency * council_profiles.council_observations) +
					(EXCLUDED.council_avg_latency * EXCLUDED.council_observations)
				) / NULLIF(council_profiles.council_observations + EXCLUDED.council_observations, 0),
					council_profiles.council_avg_latency, EXCLUDED.council_avg_latency)
				ELSE EXCLUDED.council_avg_latency END,
			has_council_evidence = council_profiles.has_council_evidence OR EXCLUDED.has_council_evidence,
			-- Only overwrite when the incoming value is meaningful. A write
			-- that carries no candidate-set signature (an observe() from a
			-- profile created before the signature existed) must not erase the
			-- signature a benchmark just recorded.
			evidence_set = CASE WHEN EXCLUDED.evidence_set <> ''
				THEN EXCLUDED.evidence_set
				ELSE council_profiles.evidence_set END,
			score = EXCLUDED.score,
			updated_at = now()
	`, p.Model, string(p.Bucket), p.SuccessRate, p.AvgLatency, p.Observations,
		p.ContextWindow, p.CouncilObservations, p.CouncilSuccessRate,
		p.CouncilAvgLatency, p.HasCouncilEvidence, p.Score, p.CouncilContested,
		p.EvidenceSet, p.councilDeltaMode); err != nil {
		slog.Warn("council profile persist failed", "model", p.Model, "bucket", string(p.Bucket), "err", err)
	}
}

// persistProfileAsync is the non-blocking variant used on the request path.
// It enqueues onto a bounded queue drained by a single writer, so write volume
// can never open an unbounded number of database connections.
func (l *councilLearner) persistProfileAsync(p councilCandidateProfile) {
	if l.persistQueue == nil {
		return
	}
	select {
	case l.persistQueue <- p:
	default:
		// Queue full: dropping beats blocking the request path. The in-memory
		// profile still carries the learning and will be persisted again.
	}
}

// startPersistWorker drains the persist queue with a single writer.
func (l *councilLearner) startPersistWorker(ctx context.Context) {
	if l.db == nil || l.persistQueue == nil {
		return
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-l.persistQueue:
				l.persistProfile(&p)
			}
		}
	}()
}

// councilFeedback is one externally measured capability result: how a model
// performed on real tasks of a given bucket, judged by a comparison judge.
type councilFeedback struct {
	EvidenceSet string `json:"candidate_set"`
	Model       string `json:"model"`
	Bucket      string `json:"bucket"`
	Wins        int    `json:"wins"`
	Total       int    `json:"total"`
	// Contested is how many of those tasks had at least two candidates
	// actually answering. Only contested verdicts prove anything.
	Contested    int     `json:"contested"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
}

// applyFeedback folds externally measured real-task results into the learned
// profile. This is how the Session Memory corpus feeds the council: a benchmark
// run over real user tasks produces (model, bucket, win-rate) and the learner
// treats it as first-class council evidence — stronger than a synthetic probe
// because it comes from the actual workload.
//
// Feedback is trusted over probe evidence because it is measured on real tasks
// with a comparison judge, but it does not erase probe history: the two
// signals are combined as counts, so a model must fail repeatedly to be
// demoted and a model with mixed evidence stays in the middle.
func (l *councilLearner) applyFeedback(items []councilFeedback) (int, error) {
	applied := 0
	for _, it := range items {
		model := strings.TrimSpace(it.Model)
		bucket := councilTaskBucket(strings.TrimSpace(it.Bucket))
		if model == "" || it.Total <= 0 {
			continue
		}
		if _, ok := councilProbeBank[bucket]; !ok {
			continue
		}
		rate := float64(it.Wins) / float64(it.Total)
		l.mu.Lock()
		if l.profiles[model] == nil {
			l.profiles[model] = map[councilTaskBucket]*councilCandidateProfile{}
		}
		p, exists := l.profiles[model][bucket]
		if !exists {
			p = &councilCandidateProfile{Model: model, Bucket: bucket,
				SuccessRate: 0.5, AvgLatency: 3000}
			l.profiles[model][bucket] = p
		}
		// Blend the measured win-rate into the council success rate as extra
		// observations rather than overwriting, so probe and benchmark evidence
		// accumulate together.
		alpha := float64(it.Total) / float64(p.CouncilObservations+it.Total+1)
		if alpha > 1 {
			alpha = 1
		}
		// A win rate is only comparable against the same opponents. When the
		// council's candidate set changes, the historical rate was measured
		// against a different field, so it must stop dominating immediately:
		// give the new field half the weight on the switch, then let the
		// normal observation-weighted blend resume.
		if es := strings.TrimSpace(it.EvidenceSet); es != "" {
			if p.EvidenceSet != "" && p.EvidenceSet != es {
				alpha = 0.5
			}
			p.EvidenceSet = es
		}
		p.CouncilSuccessRate = (1-alpha)*p.CouncilSuccessRate + alpha*rate
		p.CouncilObservations += it.Total
		p.CouncilContested += it.Contested
		p.HasCouncilEvidence = true
		if it.AvgLatencyMS > 0 {
			if p.CouncilAvgLatency <= 0 {
				p.CouncilAvgLatency = it.AvgLatencyMS
			} else {
				beta := float64(it.Total) / float64(p.CouncilObservations+1)
				p.CouncilAvgLatency = (1-beta)*p.CouncilAvgLatency + beta*it.AvgLatencyMS
			}
		}
		p.Score = councilScore(p)
		p.UpdatedAt = time.Now()
		l.mu.Unlock()
		// Persist a DELTA: the SQL upsert accumulates observations and recomputes
		// the count-weighted mean, so a concurrent probe write cannot revert
		// this measurement.
		l.persistProfileAsync(councilCandidateProfile{
			Model:               p.Model,
			Bucket:              p.Bucket,
			EvidenceSet:         p.EvidenceSet,
			councilDeltaMode:    true,
			SuccessRate:         p.SuccessRate,
			AvgLatency:          p.AvgLatency,
			Observations:        p.Observations,
			ContextWindow:       p.ContextWindow,
			CouncilObservations: it.Total,
			CouncilSuccessRate:  rate,
			CouncilAvgLatency:   it.AvgLatencyMS,
			HasCouncilEvidence:  true,
			Score:               p.Score,
			CouncilContested:    it.Contested,
		})
		applied++
	}
	return applied, nil
}

// start runs the periodic refresh loop.
func (l *councilLearner) start(ctx context.Context) {
	if !l.enabled || l.db == nil {
		return
	}
	// Restore what was learned before this process started.
	if err := l.ensureSchema(ctx); err != nil {
		slog.Warn("council learner schema setup failed", "err", err)
	} else {
		slog.Info("council learner schema ready")
	}
	l.loadProfiles(ctx)
	l.startPersistWorker(ctx)
	go func() {
		ticker := time.NewTicker(l.refreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				l.refreshProfiles(ctx)
			}
		}
	}()
}

// learnedCouncilModels exposes the models the learner currently believes in,
// so the gateway can auto-discover new candidates even when nothing is pinned.
func (l *councilLearner) learnedCouncilModels(minScore float64) []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []string
	for m, buckets := range l.profiles {
		if !l.modelAllowed(m) {
			continue
		}
		best := 0.0
		for _, p := range buckets {
			if p.Observations >= councilMinObservations && p.Score > best {
				best = p.Score
			}
		}
		if best >= minScore {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

var _ = math.Abs // keep math import for future numeric guards
