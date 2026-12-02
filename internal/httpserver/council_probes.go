// Council active self-training: uncertainty-driven probing.
//
// The learner learns from real traffic, which is slow and biased: most production
// requests land in the "general" bucket, so code/math/long bucket evidence stays
// empty. Active probing closes that gap by running a small, budgeted set of
// PROBE TASKS with known answers against under-profiled (model, bucket) pairs.
//
// Design notes:
//   - Probes call the provider registry directly, so they never touch the HTTP
//     handler and therefore never write usage_events. Production statistics and
//     cost accounting stay clean.
//   - Every probe has a known answer, so scoring is deterministic keyword
//     matching — no LLM-as-judge, no extra model call, no cost.
//   - Selection is uncertainty-driven (FlyRoute): the pairs with the least
//     evidence and the lowest prior score are probed first, so the budget buys
//     the most information.
//   - The probe budget per round is hard-capped. Probing is an accelerator for
//     learning, not a replacement for real traffic.
package httpserver

import (
	"context"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-gateway/gateway/internal/providers"
)

// councilProbe is one self-training task with a deterministic answer key.
type councilProbe struct {
	Prompt   string
	Expected []string // any of these appearing in the answer counts as a pass
}

// councilProbeBank holds the probe set per task bucket. Kept small and
// answer-checkable: every task must have an unambiguous expected keyword.
var councilProbeBank = map[councilTaskBucket][]councilProbe{
	bucketCode: {
		{Prompt: "Write a Python function that returns the sum of a list. Only output code.",
			Expected: []string{"def", "sum"}},
		{Prompt: "What does this print? print([i*i for i in range(4)])",
			Expected: []string{"[0, 1, 4, 9]"}},
		{Prompt: "Write an SQL query that selects the top 5 rows by id from table users.",
			Expected: []string{"select", "from", "limit"}},
		{Prompt: "Write a bash command that lists files in the current directory sorted by size.",
			Expected: []string{"ls"}},
		{Prompt: "Reverse the string 'hello' in Python. Output only code.",
			Expected: []string{"reverse", "[::-1]"}},
		{Prompt: "Fix this function so it returns the maximum value: def biggest(xs): return sorted(xs)[0]",
			Expected: []string{"max", "[-1]"}},
	},
	bucketMath: {
		{Prompt: "What is 137 * 89? Just the number.", Expected: []string{"12193"}},
		{Prompt: "A shirt costs 80 and is discounted 25%. Final price?", Expected: []string{"60"}},
		{Prompt: "What is the sum of the first 20 positive integers?", Expected: []string{"210"}},
		{Prompt: "If 3x + 7 = 22, what is x?", Expected: []string{"5"}},
		{Prompt: "What is 2^10?", Expected: []string{"1024"}},
		{Prompt: "A car travels 240 km in 3 hours. Average speed in km/h?", Expected: []string{"80"}},
	},
	bucketChinese: {
		{Prompt: "用中文解释什么是缓存，一句话。", Expected: []string{"缓存"}},
		{Prompt: "把'The database is down.'翻译成中文。", Expected: []string{"数据库"}},
		{Prompt: "用中文写一个关于秋天的四句诗。", Expected: []string{"秋"}},
		{Prompt: "用中文解释'负载均衡'的意思。", Expected: []string{"负载均衡"}},
		{Prompt: "用中文说明什么是向量数据库。", Expected: []string{"向量"}},
		{Prompt: "用一句话中文描述什么是微服务。", Expected: []string{"微服务"}},
	},
	bucketLong: {
		{Prompt: "以下是一段很长的说明，请总结成一句话：\n" + strings.Repeat(
			"该系统由多个独立服务组成，每个服务负责独立的业务能力，通过网络调用协作完成整体流程，服务之间松耦合，可以独立部署和扩缩容。", 40) +
			"\n请总结：", Expected: []string{"微服务", "独立", "松耦合", "扩缩容"}},
		{Prompt: "阅读以下重复的技术描述并概括要点：\n" + strings.Repeat(
			"Vector databases store embeddings and support similarity search over high dimensional vectors. They are widely used in retrieval augmented generation pipelines. Approximate nearest neighbour indexes such as HNSW trade a small amount of recall for large latency gains. ", 30) +
			"\n概括:", Expected: []string{"embedding", "similarity", "retrieval", "HNSW"}},
	},
	bucketGeneral: {
		{Prompt: "What is the capital of Japan? Just the city name.", Expected: []string{"Tokyo"}},
		{Prompt: "How many continents are there? Just the number.", Expected: []string{"7"}},
		{Prompt: "What gas do plants absorb during photosynthesis?", Expected: []string{"carbon dioxide", "CO2"}},
		{Prompt: "Who wrote the play 'Hamlet'? Just the name.", Expected: []string{"Shakespeare"}},
		{Prompt: "What is the chemical symbol for gold?", Expected: []string{"Au"}},
	},
}

// councilProbeTarget is one (model, bucket) pair queued for probing.
type councilProbeTarget struct {
	Model  string
	Bucket councilTaskBucket
	// Evidence is the current observation count for the pair.
	Evidence int
	// Prior is the model's current score, used to prioritise unknown-but-plausible
	// models over ones already known to be bad.
	Prior float64
}

// probeQueueSize bounds how many probe calls one round may issue.
const (
	councilProbePerRound    = 6
	councilProbeInterval    = 10 * time.Minute
	councilProbeMaxTokens   = 600
	councilProbeMinEvidence = 3
)

// councilProbeExcluded reports whether a model must not be used for synthetic
// probing. Scare-quota relays (the LongCat web pool) have a per-IP hourly cap;
// one probe 429 puts the gateway channel into a long cooldown and then council
// cannot use the model for real traffic. Let organic council traffic spend that
// quota instead of the prober.
func councilProbeExcluded(model string) bool {
	raw := strings.TrimSpace(os.Getenv("COUNCIL_PROBE_EXCLUDE_MODELS"))
	if raw == "" {
		return false
	}
	model = strings.TrimSpace(model)
	for _, part := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(part), model) {
			return true
		}
	}
	return false
}

// selectProbeTargets picks the under-profiled pairs that probing would teach us
// the most about. Priority: least evidence first, then highest prior score
// (a model that is generally good but untested in this bucket is worth probing;
// a model already known to be bad is not).
func (l *councilLearner) selectProbeTargets(limit int) []councilProbeTarget {
	l.mu.RLock()
	defer l.mu.RUnlock()

	var out []councilProbeTarget
	for m, buckets := range l.profiles {
		if councilProbeExcluded(m) {
			continue
		}
		if l.isAvailable != nil && !l.isAvailable(m) {
			continue
		}
		if !l.modelAllowed(m) {
			continue
		}
		for b := range councilProbeBank {
			p, ok := buckets[b]
			evidence := 0
			prior := 0.0
			if ok {
				evidence = p.Observations
				prior = p.Score
			}
			if evidence >= councilProbeMinEvidence {
				continue
			}
			out = append(out, councilProbeTarget{Model: m, Bucket: b, Evidence: evidence, Prior: prior})
		}
	}
	// Council members come first. Probing a model that is not in the council
	// teaches the learner something it cannot act on; probing the members
	// directly changes which candidates the council picks.
	staticSet := map[string]bool{}
	for _, m := range l.staticCandidates {
		staticSet[strings.TrimSpace(m)] = true
	}
	sort.Slice(out, func(i, j int) bool {
		if staticSet[out[i].Model] != staticSet[out[j].Model] {
			return staticSet[out[i].Model]
		}
		if out[i].Evidence != out[j].Evidence {
			return out[i].Evidence < out[j].Evidence
		}
		return out[i].Prior > out[j].Prior
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// scoreProbe judges a probe answer deterministically. Any expected keyword
// present in the content (or in reasoning_content when content is null) passes.
func scoreProbe(p councilProbe, content string) bool {
	low := strings.ToLower(content)
	if low == "" {
		return false
	}
	for _, exp := range p.Expected {
		if strings.Contains(low, strings.ToLower(exp)) {
			return true
		}
	}
	return false
}

// runProbeRound executes one probing round. It returns the number of probes run
// and the number that passed.
func (l *councilLearner) runProbeRound(ctx context.Context, registry probeRegistry) (int, int) {
	if !l.enabled || registry == nil {
		return 0, 0
	}
	targets := l.selectProbeTargets(councilProbePerRound)
	if len(targets) == 0 {
		return 0, 0
	}
	// Probes are issued CONCURRENTLY on purpose. The council fans out to its
	// candidates in parallel, and a model that works when called alone can still
	// return empty when several upstreams compete for the same per-account rate
	// limit. A serial probe would never see that failure and the learner would
	// keep picking a model that dies in the real council.
	type probeJob struct {
		target councilProbeTarget
		probe  councilProbe
	}
	jobs := make([]probeJob, 0, len(targets))
	for i, t := range targets {
		probes := councilProbeBank[t.Bucket]
		if len(probes) == 0 {
			continue
		}
		// Rotate through the probe set so repeated rounds cover different items
		// instead of hammering the same one.
		jobs = append(jobs, probeJob{target: t, probe: probes[i%len(probes)]})
	}

	type probeResult struct {
		job     probeJob
		ok      bool
		latency int64
	}
	results := make([]probeResult, len(jobs))
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			j := jobs[idx]
			req := providers.ChatCompletionRequest{
				Model:     j.target.Model,
				Messages:  []providers.ChatMessage{{Role: "user", Content: j.probe.Prompt}},
				MaxTokens: councilProbeMaxTokens,
			}
			start := time.Now()
			resp, _, err := registry.ChatCompletionOnModel(ctx, j.target.Model, req)
			latency := time.Since(start).Milliseconds()
			if err != nil {
				// A failed probe is still evidence: the model failed under the same
				// conditions the council would face.
				results[idx] = probeResult{job: j, ok: false, latency: latency}
				return
			}
			content := ""
			if len(resp.Choices) > 0 {
				content = resp.Choices[0].Message.Content
				if strings.TrimSpace(content) == "" {
					content = resp.Choices[0].Message.ReasoningContent
				}
			}
			results[idx] = probeResult{job: j, ok: scoreProbe(j.probe, content), latency: latency}
		}(i)
	}
	wg.Wait()

	ran, passed := 0, 0
	for _, res := range results {
		l.observe(res.job.target.Model, res.job.target.Bucket, res.ok, res.latency, 0)
		ran++
		if res.ok {
			passed++
		}
	}
	return ran, passed
}

// probeRegistry is the minimal registry surface the prober needs.
type probeRegistry interface {
	ChatCompletionOnModel(ctx context.Context, model string, req providers.ChatCompletionRequest) (providers.ChatCompletionResponse, string, error)
}

// RunProbeRoundManual runs one probe round on demand (admin endpoint). Returns
// the number of probes run and how many passed.
func (l *councilLearner) RunProbeRoundManual(ctx context.Context, registry probeRegistry) (int, int) {
	return l.runProbeRound(ctx, registry)
}

// startProbing runs the probe loop in the background.
func (l *councilLearner) startProbing(ctx context.Context, registry probeRegistry) {
	if !l.enabled || registry == nil {
		slog.Warn("council prober not started", "enabled", l.enabled, "registry_nil", registry == nil)
		return
	}
	slog.Info("council prober started", "interval", councilProbeInterval, "per_round", councilProbePerRound)
	go func() {
		ticker := time.NewTicker(councilProbeInterval)
		defer ticker.Stop()
		// Fire the first round shortly after start (the scheduler is what
		// needs warming, not the upstream), then settle into the interval.
		first := time.NewTimer(20 * time.Second)
		defer first.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-first.C:
			case <-ticker.C:
				probeCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				ran, passed := l.runProbeRound(probeCtx, registry)
				cancel()
				if ran > 0 {
					slog.Info("council self-training probe round",
						"ran", ran, "passed", passed,
						"pass_rate", strconv.FormatFloat(float64(passed)/float64(ran), 'f', 2, 64))
				}
			}
		}
	}()
}
