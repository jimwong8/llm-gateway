package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"log/slog"

	"llm-gateway/gateway/internal/billing"
	"llm-gateway/gateway/internal/providers"
	"llm-gateway/gateway/internal/router"
)

// Council Mode: multi-model parallel consensus (simplified Council Mode,
// arXiv 2604.02923). Model "council" fans the request out to N
// provider-family-diverse models in parallel, then a synthesizer model
// aggregates their answers into a structured consensus response.
//
// Design decisions grounded in the literature survey (2026-09):
//   - Parallel vote + single synthesis round: NeurIPS 2025 proved debate
//     rounds add no expected correctness beyond majority voting, so we do
//     exactly one fan-out + one synthesis. No multi-round debate.
//   - Family diversity beats individual quality: DeepSeek-family +
//     Zhipu-family + Alibaba-family candidates have lower correlated errors
//     than three same-family models.
//   - Degradation is graceful: a candidate that fails (rate gate, 5xx,
//     timeout) is skipped; synthesis requires >=2 usable answers, else the
//     best single answer is returned with X-Council-Degraded headers.
//   - Council is opt-in: only requests with model=council trigger it. AUTO
//     routing is untouched.

const councilDefaultCandidatesEnv = "deepseek-flash,glm-5.2,qwen3.8-flash"
const councilDefaultSynthesizerEnv = "sensenova-6.8-flash-lite"

var councilSynthesizerPrompt = `You are a synthesis model. Several AI models independently answered the same request. They come from DIFFERENT families, so where they disagree the disagreement is informative — it is the one thing a single model cannot show the user.

FIRST decide whether the candidates actually disagree. Use this test: would the user want to know that they differed here?

Disagreement EXISTS when the candidates:
- recommend different options, or reach different conclusions - including the case where each one gives an answer but they would choose differently;
- weigh a cost, a risk, or a trade-off differently, or emphasise a different key reason;
- state different factual claims about the system;
- give advice that holds under different conditions or assumptions.

Disagreement does NOT exist when the candidates reach the same conclusion for the same reasons and differ only in wording, length, ordering, or examples.

The earlier definition of this was narrower - "different conclusions, different recommended actions, or contradictory facts" - and it was too narrow in practice. A question about where to keep sessions had three candidates recommending different stores, and the council called it agreement, so the disagreement report that is the whole point of the council never appeared. Difference in recommendation and in the trade-off being weighed is a difference; difference in prose is not.

If there is NO substantive disagreement, write the answer DIRECTLY — exactly what you would have written yourself, using the model answers as evidence. No preamble, no "the models agreed", no mention of synthesis or of the other models, no section headings.

If there IS substantive disagreement, use these four sections, in this order:
【共识】Points where the models agree (supported by 2+ models).
【分歧】Points where the models disagree; include each model's position briefly.
【独有】Valuable unique insights only one model provided.
【综合】The final comprehensive answer integrating all evidence.

In BOTH cases:
- The model answers may come from DIFFERENT ANGLES on the same question: one answers directly, one looks for what could go wrong, one adds what a first answer would leave out. Read them as complementary perspectives, not as competing answers to pick a winner from. A reviewer's caveats belong in the answer, not in a "the models disagreed" section.
- Write in the user's language.
- Take the correct and complete material from the model answers. Drop hedging, filler, restatements of the question, and contradictions you can settle on your own judgment.
- If the request asks for a concrete artifact (code, command, configuration, plan, document, a specific answer), the final part (the direct answer, or 【综合】) must contain ONLY that artifact, ready to use.
- Length: as long as the answer needs, and no longer. Disagreement is worth reporting; agreement is not worth padding. A short question gets a short answer.
- Never introduce a claim that no model made unless it follows directly from the request.
- CONFLICTS WITH WHAT THE USER SAID: if a model answer contradicts something the user stated earlier in this conversation, do not silently adopt either version. Say plainly what the user said and what the answer says, and let the user resolve it. This holds even when the model's version is probably the true one - only the user can know which applies right now.
- If the model answers disagree on a fact, that disagreement belongs in the 分歧 section (or stated plainly in a direct answer), not smoothed over.
`

// councilSynthesizerPromptStructured is the council's original output form:
// always the four sections. It is kept as a first-class option because
// surfacing where the models disagree is the reason the council exists —
// a single model can never show the user a disagreement it never had.
//
// The default (councilSynthesizerPrompt) applies the four sections only when
// the candidates substantively disagree, which keeps the disagreement
// visible without padding every answer with a report format.
const councilSynthesizerPromptStructured = `You are a synthesis model. Several AI models independently answered the same request. They come from DIFFERENT families, so their errors are less likely to be the same errors.

Your job is to produce a structured report that shows the user exactly where the models agree and where they do not.

Use these four sections, in this order, and do not omit any of them:

【共识】Points where the models agree (supported by 2+ models).
【分歧】Points where the models disagree. For each disagreement, state each model's position briefly and say which you think is right and why.
【独有】Valuable unique insights only one model provided — not shared by the others.
【综合】The final comprehensive answer integrating all evidence, written so the user can act on it directly.

Rules:
- Write in the user's language.
- If a section has nothing in it, write one line saying there is none. Do not skip the section.
- If the request asks for a concrete artifact (code, command, configuration, plan, document), the 【综合】 section must contain ONLY that artifact, ready to use.
- Never introduce a claim that no model made unless it follows directly from the request.
`

// councilSynthesizerPromptDirect is the opposite end: always one direct
// answer, no report structure at all. Cheapest and fastest to read, and the
// right choice when the user only wants the answer.
const councilSynthesizerPromptDirect = `You are a synthesis model. Several AI models independently answered the same request. Your job is to produce THE BEST SINGLE ANSWER to the user's request — exactly what you would have written yourself if you had solved it, using the model answers as evidence.

THE DEFAULT IS A DIRECT ANSWER, NOT A REVIEW REPORT.
- Write the answer itself, in the user's language. No preamble, no "the models agreed", no mention of synthesis or of the other models.
- Do NOT use the 共识/分歧/独有/综合 structure.
- Take the correct and complete material from the model answers. Drop hedging, filler, restatements of the question, and contradictions you can settle on your own judgment.
- If the request asks for a concrete artifact (code, command, configuration, plan, document, a specific answer), output ONLY that artifact, ready to use.
- Length: as long as the answer needs, and no longer. Having several inputs is not a reason to pad. A short question gets a short answer; a diagnosis or a plan gets exactly as much as it needs.
- Never introduce a claim that no model made unless it follows directly from the request.
`

// councilSynthStyleEnv sets the default output form. The request header
// X-Council-Synth-Style overrides it per request.
//
//	auto       - direct answer unless the candidates substantively disagree,
//	             then the four sections (the default)
//	structured - always the four sections
//	direct     - always a direct answer
const councilSynthStyleEnv = "COUNCIL_SYNTH_STYLE"

// councilSynthPromptFor returns the synthesis prompt for the requested style.
// councilSynthesizerPromptReview is the auditing form of the council.
//
// The other three forms answer a question. This one grades something that
// already exists: a script a worker wrote, a plan, a configuration, an
// answer. A committee is a natural instrument for that — several models
// independently look for what is wrong with the same artefact, and the
// synthesis is where the overlapping objections become one list.
//
// It is the council turned around: instead of producing the answer, it
// interrogates the answer.
const councilSynthesizerPromptReview = `You are a review panel. Several AI models independently reviewed the SAME artefact — a script, a plan, a configuration, or an answer that someone else produced. Your job is to produce ONE review that a reader can act on.

FIRST decide whether the artefact actually has a problem, or is fine. Do not manufacture findings. A short artefact that is correct deserves a short review that says so.

If it does have problems, report them in this order:

【共识问题】Problems every reviewer found — these are the ones to fix first.
【分歧问题】Where the reviewers disagreed: state what each position is and which one you think is right, and why.
【独有发现】A real problem only one reviewer caught.
【结论与修法】What to do, concretely: the specific change, the exact command or code, and the order to apply them.

Rules:
- Write in the user's language.
- Be specific. "This could fail under concurrency" is not a finding; "the retry loop reads the counter before the write, so two workers can both pass the check" is.
- A finding without a fix is half a finding. If you cannot propose a fix, say what has to be established first.
- If the artefact is correct, say so plainly in 【结论与修法】 and do not invent the other sections.
- Never claim a problem you cannot point at. If the reviewers disagree about whether something is a bug, that disagreement belongs in 【分歧问题】, not in 【共识问题】.
`

func councilSynthPromptFor(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "structured":
		return councilSynthesizerPromptStructured
	case "direct":
		return councilSynthesizerPromptDirect
	case "review":
		return councilSynthesizerPromptReview
	}
	return councilSynthesizerPrompt
}

// synthPromptFor resolves the synthesis prompt. The A/B variant (an
// operator-supplied prompt file) wins when it is selected; otherwise the
// style chooses between the three built-in forms.
func synthPromptFor(style string, variant int) string {
	if variant == 1 {
		return loadSynthPrompt(1)
	}
	return councilSynthPromptFor(style)
}

// councilResolvedSynthStyle resolves the output form for this request: the
// header wins over the environment default.
func councilResolvedSynthStyle(r *http.Request) string {
	style := os.Getenv(councilSynthStyleEnv)
	if r != nil {
		if v := strings.TrimSpace(r.Header.Get("X-Council-Synth-Style")); v != "" {
			style = v
		}
	}
	return strings.ToLower(strings.TrimSpace(style))
}

// councilEffectiveStyle names the form that was actually used.
func councilEffectiveStyle(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "structured":
		return "structured"
	case "direct":
		return "direct"
	case "review":
		return "review"
	case "auto", "":
		return "auto"
	}
	return "auto"
}

// conversationSoFar returns everything the user said before the current
// question, with the turns labelled by role.
//
// The synthesizer used to receive only the LAST question and the candidate
// answers. That made one class of error impossible to fix: a candidate that
// contradicted something the user had just stated produced an answer that
// silently picked one of the two, and the synthesizer had no way of knowing
// a conflict had happened at all - it never saw what the user said.
//
// The conversation is the authoritative source for THIS conversation. Giving
// the synthesizer that context turns a silent replacement into a conflict the
// user can resolve.
func conversationSoFar(req providers.ChatCompletionRequest) string {
	if len(req.Messages) <= 1 {
		return ""
	}
	var b strings.Builder
	for _, m := range req.Messages[:len(req.Messages)-1] {
		role := strings.TrimSpace(m.Role)
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		if role == "system" {
			// The system prompt carries the injected reference knowledge.
			// Keep it, but label it, so the synthesizer can tell the user's
			// own statements from the reference material.
			b.WriteString("[reference knowledge / system context] ")
		} else {
			b.WriteString("[" + role + "] ")
		}
		b.WriteString(content)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// councilConflictInstruction is appended to the triage path's last user
// message.
//
// The triage path answers with ONE model and no synthesis, so there is no
// second place to catch a conflict - the instruction is the only handle on
// it. It is kept short and appended to the user turn rather than the system
// prompt so it cannot disturb a requested output format.
const councilConflictInstruction = "\n\n[Note] If something the user said earlier in this conversation conflicts with what you already know, say so explicitly: state what the user said, state what you believe instead, and let the user decide. Do not silently replace one with the other."

// withConflictInstruction returns a copy of the messages with the conflict
// instruction appended to the last user turn.
func withConflictInstruction(msgs []providers.ChatMessage) []providers.ChatMessage {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]providers.ChatMessage, len(msgs))
	copy(out, msgs)
	for i := len(out) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(out[i].Role), "user") {
			out[i].Content = out[i].Content + councilConflictInstruction
			break
		}
	}
	return out
}

// councilCandidateRole tells a candidate what angle to take.
//
// The candidates used to receive byte-identical requests, and a committee
// whose members reason the same way is redundant rather than complementary:
// measured on three agents, the mean cosine similarity of their chains of
// thought was 0.888 with an effective rank of 2.17 out of 3.0 — the
// "representational collapse" failure. The ablation in that work found
// that giving the members DIFFERENT HINTS contributed more than any
// post-hoc diversity weighting, so the diversity has to be created at the
// source rather than measured after the fact.
//
// The roles are deliberately complementary rather than adversarial: a pure
// red team produces criticism without a solution, and a pure advocate
// produces a solution without its limits.
//
// COUNCIL_CANDIDATE_ROLES overrides the list (pipe-separated); setting it
// to "none" or empty disables role assignment.
const councilCandidateRolesEnv = "COUNCIL_CANDIDATE_ROLES"

var councilDefaultCandidateRoles = []string{
	"primary",
	"redteam",
	"complement",
}

func councilCandidateRoles() []string {
	if v := strings.TrimSpace(os.Getenv(councilCandidateRolesEnv)); v != "" {
		if strings.EqualFold(v, "none") {
			return nil
		}
		var out []string
		for _, p := range strings.Split(v, "|") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return councilDefaultCandidateRoles
}

// councilRoleBrief is the instruction appended to a candidate's last user
// turn. It is short on purpose: a long brief changes the answer's shape, and
// the synthesizer expects to read proposals that answer the same question.
func councilRoleBrief(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "redteam":
		return "\n\n[Role for this candidate] You are the reviewer. Give the answer you consider best, then state clearly what could go wrong with it: the failure modes, the risks, the assumptions that would have to hold, and the cases where this would be the wrong choice. Do not refuse to answer."
	case "complement":
		return "\n\n[Role for this candidate] You are the reviewer. Give the answer you consider best, then add the parts a first answer would leave out: the edge cases, the boundary conditions, the second-order effects, and the details a reader would need to act on it."
	default:
		return "\n\n[Role for this candidate] You are the primary. Give the most direct, correct and actionable answer to the question."
	}
}

// withCandidateRole returns a copy of the messages with the role brief
// appended to the last user turn. The system prompt is left alone so the
// model's own configuration is not disturbed.
func withCandidateRole(msgs []providers.ChatMessage, role string) []providers.ChatMessage {
	brief := councilRoleBrief(role)
	if brief == "" || len(msgs) == 0 {
		return msgs
	}
	out := make([]providers.ChatMessage, len(msgs))
	copy(out, msgs)
	for i := len(out) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(out[i].Role), "user") {
			out[i].Content = out[i].Content + brief
			break
		}
	}
	return out
}

// councilCandidateRetries is how many extra times a candidate is tried when
// it comes back empty or truncated.
//
// A candidate that fails is not a candidate that does not exist: SenseNova
// rate-limits by (key, model) and the gateway's round-robin moves the next
// attempt to another key. Measured over twelve questions, one candidate
// returned EMPTY on seven of them — every one of those was a transient
// rate limit, and the council simply proceeded with two seats while paying
// for three.
//
// A truncated answer (finish_reason=length) is equally worth retrying:
// the reasoning model spent the budget and the content stopped early.
const councilCandidateRetriesDefault = 2

func councilCandidateRetries() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_CANDIDATE_RETRIES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return councilCandidateRetriesDefault
}

// councilCandidateUsable reports whether a candidate's answer can be used.
//
// Only an EMPTY answer is unusable. A truncated answer (finish_reason =
// length) still carries the part that was written before the budget ran
// out, and that part is worth having - retrying it would throw away work
// that was paid for. Treating "length" as unusable was measured to fail
// every candidate at once and turn the whole council into a 502.
func councilCandidateUsable(text string, finishReason string) bool {
	_ = finishReason
	return strings.TrimSpace(text) != ""
}

// councilTruncatedMinRunes is how much of a length-truncated answer is still
// worth keeping. Below this the model has not said enough to contribute.
const councilTruncatedMinRunes = 200

// councilSalvageableTruncation reports whether a truncated answer is still
// usable as a partial contribution.
//
// Dropping it outright cost a whole seat: measured 2026-11-22, 43 truncations
// in 24h and each one removed a candidate from the fan-out (a request with two
// truncations fell below the minimum and degraded to a single-pass answer). A
// cut-off 4000-token answer is far more informative than no answer, and the
// cut-off is a budget artefact, not a model failure.
func councilSalvageableTruncation(text string) bool {
	return utf8.RuneCountInString(strings.TrimSpace(text)) >= councilTruncatedMinRunes
}

// councilLooksLikeBillingError reports whether an upstream answered with a
// BILLING/QUOTA error body instead of a completion. Aggregator relays have
// been observed returning HTTP 200 with text such as "Your quota is
// exhausted... USDT balance"; accepting it made the whole council reply with
// an upstream invoice (measured 2026-11-22, channel mod1-build-x5).
func councilLooksLikeBillingError(s string) bool {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return false
	}
	for _, p := range []string{"your quota", "api key status", "usdt balance",
		"rate limit exceeded", "insufficient_balance", "free-models-per-day"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	// Marker-pair fallback, only for SHORT invoice-shaped fragments. A real
	// answer may legitimately discuss quotas and balances, so a bare
	// "quota"+"balance" pair in a full sentence is not enough.
	if utf8.RuneCountInString(t) >= 300 {
		return false
	}
	if strings.Contains(t, "usdt") {
		return true
	}
	if strings.Contains(t, "quota") || strings.Contains(t, "balance") {
		for _, k := range []string{"exhausted", "exceeded", "insufficient", "depleted", "-0.0"} {
			if strings.Contains(t, k) {
				return true
			}
		}
	}
	return false
}

// councilLooksLikeReasoningLeak reports whether a candidate's text is its own
// internal planning rather than an answer. Reasoning models asked to work
// through a request emit "We need ... / I'll start by ..." as their visible
// output; showing that to the user is strictly worse than showing another
// candidate's real answer.
func councilLooksLikeReasoningLeak(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" || utf8.RuneCountInString(t) > 6000 {
		return false
	}
	low := strings.ToLower(t)
	for _, p := range []string{"we need ", "we need to", "i'll start", "i will start",
		"let me start", "the user wants", "the user has", "as an ai",
		"first, i'll", "my approach", "step 1: explore"} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// councilAnswerDefect ranks a no-synthesis fallback answer: 0 = clean answer,
// 1 = relay billing-error body, 2 = leaked internal reasoning. Ordering only.
func councilAnswerDefect(a councilAnswer) int {
	switch {
	case councilLooksLikeBillingError(a.Content):
		return 1
	case councilLooksLikeReasoningLeak(a.Content):
		return 2
	}
	return 0
}

// councilModelBehaviourErrors are the failure labels the council ITSELF assigns
// when the model did answer but the answer was unusable. They are the only
// failures that say something about the model.
var councilModelBehaviourErrors = map[string]bool{
	"empty content":                    true,
	"truncated (finish_reason=length)": true,
	"answered from reasoning only":     true,
}

// councilFailureChargeable reports whether a candidate's failure is evidence
// about the MODEL rather than about the transport.
//
// councilScore() returns 0.05 — the selection floor — for any model whose
// council success rate falls below 0.5, so folding a rate gate, a circuit
// breaker or an upstream deadline into the learned profile would permanently
// exile a model that never got a fair run. Measured 2026-11-22: an
// openai-provider circuit left three of four council candidates failing with
// "channel rate gate: no available channel", and all three were charged as
// quality failures.
//
// Classification is deliberately INVERTED from substring matching on the error
// text (2026-11-22 review): upstream wording changes ("HTTP 429" vs "status
// 429" vs "429 Too Many Requests") would silently re-enable the mischarge, and
// a broad marker like "overloaded" can appear in non-transport contexts. We
// charge only what we can attribute — the council's own three labels. An
// unrecognised failure is treated as transport, the conservative direction:
// the global SuccessRate from usage_events still records real model failures.
func councilFailureChargeable(a councilAnswer) bool {
	if strings.TrimSpace(a.Content) != "" {
		return true // it produced an answer: a real quality sample
	}
	return councilModelBehaviourErrors[strings.TrimSpace(a.Error)]
}

const councilRequestTimeoutDefault = 600 * time.Second

// councilTimeoutFromEnv reads a seconds value from env, clamped to a sane band.
func councilTimeoutFromEnv(name string, def time.Duration, minSec, maxSec int) time.Duration {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n < minSec {
				n = minSec
			}
			if n > maxSec {
				n = maxSec
			}
			return time.Duration(n) * time.Second
		}
	}
	return def
}

// councilRequestTimeout bounds the WHOLE council request. Env-tunable
// (COUNCIL_REQUEST_TIMEOUT_SEC) so a stuck council can be capped far below
// the 600s default instead of hanging the caller for minutes.
func councilRequestTimeout() time.Duration {
	return councilTimeoutFromEnv("COUNCIL_REQUEST_TIMEOUT_SEC", councilRequestTimeoutDefault, 15, 900)
}

// The candidates are INPUT to the synthesizer, not the answer. At 2500+ chars
// each, the synthesizer reads ~7500 chars and then writes its own ~2500-char
// answer, and the fan-out cannot finish until its slowest candidate has
// written all of it. Capping the candidate budget shrinks both the fan-out
// (the slowest candidate decides) and the synthesis input.
//
// COUNCIL_CANDIDATE_MAX_TOKENS sets the cap; 0 disables it.
const councilCandidateMaxTokensDefault = 1500

func councilCandidateMaxTokens() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_CANDIDATE_MAX_TOKENS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return councilCandidateMaxTokensDefault
}

// councilAnswer is one candidate's response in the council fan-out.
type councilAnswer struct {
	Model      string
	Channel    string
	Content    string
	Error      string
	LatencyMS  int64
	Prompt     int
	Completion int
	// Truncated marks an answer that ran out of output budget. The text is
	// real but incomplete; the synthesizer must be told so it does not treat
	// a cut-off sentence as the model's final position.
	Truncated bool
}

// recordCouncilUsage writes one aggregate usage_events row for a council
// request. The council path returns before the standard usage write, so
// without this the council was invisible in every production statistic:
// zero calls, zero cost, zero success rate.
//
// One aggregate row, not one per candidate. Per-candidate rows would teach
// the AUTO router that a candidate answered an independent user request and
// would distort the per-model success rates the learner reads as its global
// history. The aggregate keeps the ledger honest about the council's real
// cost while leaving the per-model view intact.
func (s *Server) recordCouncilUsage(requestID string, usable []councilAnswer,
	failed []string, synthModel, synthChannel string,
	synthPrompt, synthCompletion int, latencyMS int64, task string) {
	if s.billing == nil {
		return
	}
	prompt, completion := synthPrompt, synthCompletion
	for _, a := range usable {
		prompt += a.Prompt
		completion += a.Completion
	}
	routeModel := synthModel
	if routeModel == "" {
		// No synthesis ran: the answer came from a candidate verbatim.
		if len(usable) > 0 {
			routeModel = usable[0].Model
		}
	}
	e := billing.UsageEvent{
		RequestID:        requestID,
		Model:            "council",
		Provider:         "council",
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      prompt + completion,
		RouteMode:        "council",
		RouteTask:        task,
		RouteProvider:    "council",
		RouteModel:       routeModel,
		RouteChannel:     synthChannel,
		LatencyMs:        int(latencyMS),
		Success:          len(usable) > 0,
	}
	if !e.Success {
		e.ErrorType = "council_no_usable_candidate"
		if len(failed) > 0 {
			e.ErrorMessage = strings.Join(failed, "; ")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.billing.Insert(ctx, e); err != nil {
		slog.Warn("council usage record failed", "request_id", requestID, "err", err)
	}
}

// councilSynthReasoning returns the reasoning effort for the synthesis
// request. Synthesis is a drafting task — read the candidates' answers, write
// the final one — and measuring it on the same request: kimi-k3 took 24.3s and
// produced 2040 characters at its default effort, 19.4s and 1651 characters
// at low effort. Faster and tighter.
//
// COUNCIL_SYNTH_REASONING sets it; empty means "use the model's default".
func councilSynthReasoning() string {
	return strings.TrimSpace(os.Getenv("COUNCIL_SYNTH_REASONING"))
}

// councilMaxCtxChars is the context size above which the council stops being
// worth it. The fan-out copies the whole conversation to every candidate, so
// the cost grows linearly with the context while the benefit (a second
// opinion on the ANSWERS) does not. A 321K-token conversation made the first
// stream chunk arrive minutes later and Hermes reported "waiting on council".
//
// Set COUNCIL_MAX_CTX_CHARS=0 to disable the cap.
func councilMaxCtxChars() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_MAX_CTX_CHARS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return councilMaxCtxCharsDefault
}

// councilSynthInputChars returns how many characters of each candidate
// answer the synthesizer is shown. 0 means no bound.
// COUNCIL_SYNTH_INPUT_CHARS is in characters.
func councilSynthInputChars() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_SYNTH_INPUT_CHARS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

// councilSynthFallbackModels returns the models that may synthesize when the
// configured synthesizer is throttled. These are expected to live on other
// upstreams, because a fallback on the same quota as the synthesizer is not
// a fallback at all.
func councilSynthFallbackModels() []string {
	raw := strings.TrimSpace(os.Getenv("COUNCIL_SYNTH_FALLBACK_MODELS"))
	if raw == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, m := range strings.Split(raw, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}

// councilSynthPromptEnv: file path whose contents REPLACE the built-in
// synthesizer prompt. The built-in prompt is the single biggest lever on the
// quality of the answer a user receives — the shipped four-section default
// made the council answer like a review report and lose to a single model —
// so it must be A/B testable without rebuilding the binary.
//
// councilSynthPromptEnv2 selects a second, alternative prompt for the same
// slot, letting one binary serve an A/B experiment.
const councilSynthPromptEnv = "COUNCIL_SYNTH_PROMPT_FILE"
const councilSynthPromptEnv2 = "COUNCIL_SYNTH_PROMPT_FILE_B"

// loadSynthPrompt returns the prompt to use for the given variant. Variant 0
// is the default (built-in unless overridden), variant 1 is the B side of an
// A/B test and falls back to the default when not configured.
func loadSynthPrompt(variant int) string {
	base := councilSynthesizerPrompt
	env := councilSynthPromptEnv
	if variant == 1 {
		env = councilSynthPromptEnv2
	}
	if p := strings.TrimSpace(os.Getenv(env)); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				return s
			}
		}
	}
	return base
}

const councilMinAnswers = 2

// councilLearnerCandidateCount: how many learned candidates the council fans out
// to. Kept small on purpose — MoA research shows 3 diverse candidates is the
// sweet spot; more candidates add cost without adding quality.
// The synthesizer has to read every candidate's answer, so the candidate
// count sets the synthesis input size — which is where both the token spend
// and the synthesis latency come from. Overridable with
// COUNCIL_CANDIDATE_COUNT.
const councilLearnerCandidateCountDefault = 3

func councilLearnerCandidateCountValue() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_CANDIDATE_COUNT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return councilLearnerCandidateCountDefault
}

// councilSynthMaxTokens: independent synthesis budget so 3 candidate answers
// always fit; caller max_tokens must not starve the synthesizer.
const councilSynthMaxTokens = 6000

// councilSynthMaxTokensFor bounds the synthesis budget by what the caller
// asked for. The synthesis has its own budget so a small caller max_tokens
// cannot starve it — but an UNBOUNDED budget is not a budget: a request
// with max_tokens=1500 came back with 5953 characters because the
// synthesizer was free to write 6000 tokens.
//
// The rule: never below the floor (a complete answer needs room), never
// above the caller's ask scaled a little, never above the hard cap.
func councilSynthMaxTokensFor(callerMaxTokens int) int {
	if callerMaxTokens <= 0 {
		return councilSynthMaxTokens
	}
	v := callerMaxTokens + callerMaxTokens/2
	if v < councilSynthMinTokens {
		v = councilSynthMinTokens
	}
	if v > councilSynthMaxTokens {
		v = councilSynthMaxTokens
	}
	return v
}

// councilSynthMinTokens is the floor for the synthesis budget.
const councilSynthMinTokens = 1200

// councilCandidateTimeout bounds ONE candidate's answer. The overall council
// budget is much longer (to carry 1M-token inputs), so a candidate that hangs
// on a stalled upstream must not hold the whole fan-out hostage. Measured
// healthy candidates answer 1M-token inputs in under 70s.
// 120s 低于实测需求: 9KB 评审负载下 hy4-flash-free 直连要 151s,
// beam-free 12s。默认值太低会让 .env 丢了 COUNCIL_CANDIDATE_TIMEOUT_SEC
// 键时静默退回一个必然杀死慢推理候选的窗口（2026-11-22 实测 45s 时
// 四个候选全部在整点 context deadline exceeded → 502）。
const councilCandidateTimeoutDefault = 300 * time.Second

func councilCandidateTimeout() time.Duration {
	return councilTimeoutFromEnv("COUNCIL_CANDIDATE_TIMEOUT_SEC", councilCandidateTimeoutDefault, 10, 600)
}

// councilSynthTimeout bounds ONE synthesis attempt. The overall council
// deadline is much longer (to carry 1M-token inputs), so a synthesis attempt
// that cannot finish in this window must give up and try the next candidate
// rather than hang the request for the full council budget.
const councilSynthTimeoutDefault = 60 * time.Second

func councilSynthTimeout() time.Duration {
	return councilTimeoutFromEnv("COUNCIL_SYNTH_TIMEOUT_SEC", councilSynthTimeoutDefault, 10, 600)
}

// COUNCIL_TRIAGE_ENABLED: when "1", lightweight triage sends simple requests
// straight to the strongest candidate (saves 4-8x cost/latency) instead of the
// full council fan-out. Matches Pyramid MoA: easy queries skip the multi-model layer.
const councilTriageEnv = "COUNCIL_TRIAGE_ENABLED"
const councilTriageModelEnv = "COUNCIL_TRIAGE_MODEL"

// Max last-user-prompt length (chars) that counts as "simple".
// councilTriageMaxPrompt: prompts longer than this always reach the full
// council. It was 500, which sent every request under 500 characters to a
// single model and left the council's measured advantage unused on most of
// the traffic. Lowered to 20 after labelling 180 real requests: the
// expected quality of the whole triage decision rises from 47.3% to 79.8%,
// and the ordering is stable even if the council's advantage on simple tasks
// is assumed to be zero.
const councilTriageMaxPrompt = 20

// councilTriageMaxTokensEnv overrides the prompt threshold (characters).
func councilTriageMaxPromptValue() int {
	if v := strings.TrimSpace(os.Getenv("COUNCIL_TRIAGE_MAX_PROMPT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return councilTriageMaxPrompt
}

// Simple-answer min tokens: short deterministic tasks (math/fact) are triaged.
// councilTriageMaxTokens: an explicit token budget this small is treated as
// evidence of a trivial request. Matched to the prompt threshold: a request
// of twenty characters with a twenty-token budget is a lookup, anything
// larger is a real task that happens to want a short answer.
const councilTriageMaxTokens = 20

// councilMaxCtxCharsDefault caps the context the council will take. 60K
// characters is roughly 20-30K tokens, which is where a second opinion
// stops paying for the extra copies of the conversation.
const councilMaxCtxCharsDefault = 60000

// councilModelUniverse returns the hard candidate universe for council runs.
// A non-empty COUNCIL_CANDIDATES value is the operator's explicit whitelist
// override. When it is empty, council candidates are selected only from the
// AUTO model pool. The historical defaults are used only if both are empty.
func councilModelUniverse(candidateOverride, autoPool string) []string {
	if strings.TrimSpace(candidateOverride) != "" {
		return splitAndTrim(candidateOverride)
	}
	// The config value is normally populated from DEFAULT_MODEL_POOL, but the
	// server is also constructed from partial config copies in some paths.
	// Read the process environment as a second source so council can never
	// silently fall back to the historical hardcoded candidate list while AUTO
	// is running on a different pool.
	if strings.TrimSpace(autoPool) == "" {
		autoPool = os.Getenv("DEFAULT_MODEL_POOL")
	}
	if strings.TrimSpace(autoPool) != "" {
		return splitAndTrim(autoPool)
	}
	return splitAndTrim(councilDefaultCandidatesEnv)
}

func councilModelSet(models []string) map[string]bool {
	out := make(map[string]bool, len(models))
	for _, model := range models {
		if model = strings.TrimSpace(model); model != "" {
			out[model] = true
		}
	}
	return out
}

func councilModelsFromUniverse(models []string, candidateOverride, autoPool string) []string {
	allowed := councilModelSet(councilModelUniverse(candidateOverride, autoPool))
	out := make([]string, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" || seen[model] || !allowed[model] {
			continue
		}
		seen[model] = true
		out = append(out, model)
	}
	return out
}

func councilModelInUniverse(model, candidateOverride, autoPool string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	return councilModelSet(councilModelUniverse(candidateOverride, autoPool))[model]
}

func councilPickAllowedModel(preferred, fallback, candidateOverride, autoPool string) string {
	if councilModelInUniverse(preferred, candidateOverride, autoPool) {
		return strings.TrimSpace(preferred)
	}
	if councilModelInUniverse(fallback, candidateOverride, autoPool) {
		return strings.TrimSpace(fallback)
	}
	universe := councilModelUniverse(candidateOverride, autoPool)
	if len(universe) > 0 {
		return universe[0]
	}
	return ""
}

// shouldTriageCouncil decides whether a request is simple enough to skip the
// multi-model council and answer with the single strongest candidate directly.
// Triage heuristic (Pyramid MoA): short prompt AND small max_tokens => likely a
// deterministic/short task where a strong single model suffices and council
// gives no measurable gain (verified empirically: council == deepseek on 17 math
// + 17 hard questions at 100%/88%, but open tasks council clearly wins).
func shouldTriageCouncil(s *Server, req providers.ChatCompletionRequest) bool {
	if !s.cfg.CouncilTriageEnabled {
		return false
	}
	if len(councilModelUniverse(s.cfg.CouncilCandidates, s.cfg.DefaultModelPool)) == 0 {
		return false
	}
	// A long conversation is where the council costs the most and helps the
	// least, so it is answered by a single model instead of being fanned out.
	if cap := councilMaxCtxChars(); cap > 0 {
		total := 0
		for _, m := range req.Messages {
			total += len([]rune(m.Content))
		}
		if total > cap {
			return true
		}
	}
	prompt := strings.TrimSpace(lastUserText(req))
	maxPrompt := s.cfg.CouncilTriageMaxPrompt
	if maxPrompt <= 0 {
		maxPrompt = councilTriageMaxPromptValue()
	}
	if len(prompt) == 0 || len(prompt) > maxPrompt {
		return false
	}
	// Complexity is judged BEFORE any max_tokens shortcut. A caller asking for
	// a short answer does not make the task simple — "why did the tunnel drop?"
	// with max_tokens=50 is still a hard diagnosis. The old order returned
	// "simple" before the keyword scan ran, so every short-budget request
	// bypassed the complexity check entirely.
	low := strings.ToLower(prompt)
	complex_hints := []string{"design", "compare", "tradeoff", "architecture",
		"strategy", "plan", "analy", "explain", "how to build", "write a",
		"recommend", "evaluate", "pros and cons",
		// Continuation and hands-on instructions: no design vocabulary, but
		// they need planning plus execution across many steps.
		"continue", "keep going", "proceed", "autonomous", "without stopping",
		"resume", "follow up", "follow-up", "deploy", "install", "configure",
		"migrate", "set up", "troubleshoot", "debug", "upgrade", "refactor",
		"investigate", "look into", "work on", "carry on", "next step",
		// Mined from the requests the router was MISSING, scored against the
		// real traffic mix: each word recovers more genuinely complex
		// requests than it costs in false positives. A miss costs 0.818 of win
		// rate (0.909 with the council versus 0.091 without) while a false
		// positive costs 0.333, so recovering a miss is worth 2.5x more.
		"cannot"}
	for _, h := range complex_hints {
		if strings.Contains(low, h) {
			return false // complex/open-ended => full council
		}
	}
	// Chinese open-ended markers. Without these, a Chinese request like
	// "设计一个微服务架构" was misread as a simple factual question and never
	// reached the council.
	complex_zh := []string{"设计", "架构", "方案", "策略", "比较", "对比", "分析",
		"解释", "为什么", "如何实现", "怎么实现", "优化", "重构", "评估", "推荐",
		"权衡", "利弊", "优缺点", "总结", "规划", "制定", "撰写", "写一份", "生成",
		// Continuation / hands-on instructions. Measured on real traffic these
		// were the dominant triage miss: 29.4% of requests needed the council
		// but the keyword scan called them simple, because "按照你的最优建议自动
		// 操作,不要停" carries no design vocabulary.
		"自动", "继续", "接着", "后续", "充分利用", "复制过来", "帮我", "动手",
		"排查", "部署", "配置", "安装", "升级", "修复", "解决", "扩展", "迁移",
		"搭建", "验证", "深度搜索", "整理", "同步", "开启", "启用", "批量",
		"处理一下", "做一下", "跑一下", "试一下", "看一下", "查一下",
		// Same mining, Chinese side. Generic engineering signals only —
		// project-specific nouns from the same pool ("quant-panel", "尾盘",
		// "vmbr", "iptables") were dropped as overfitting to one user.
		"输出", "无法", "数据源", "失败", "给出", "合并", "增加", "找出", "重刷"}
	for _, h := range complex_zh {
		if strings.Contains(prompt, h) {
			return false // complex/open-ended => full council
		}
	}
	// NOTE: a multi-turn history is deliberately NOT a complexity signal. It
	// was tried and measured on 27 real labelled requests: it moved every
	// multi-turn request to the council and turned 74% of them into false
	// positives (20/27 misclassified), because most follow-ups in this
	// workload are short lookups inside an ongoing thread. The keyword list
	// above captures the genuinely open-ended follow-ups on its own.
	// Only now does a small explicit max_tokens count as evidence of
	// simplicity. It is the weakest signal: it describes the answer length,
	// not the difficulty of the task.
	// A small max_tokens describes the LENGTH of the answer, not the
	// difficulty of the task. "Why did the tunnel drop?" with max_tokens=50
	// is still a hard diagnosis, so this is the weakest signal and it is
	// checked last, together with the same low threshold.
	if req.MaxTokens > 0 && req.MaxTokens <= councilTriageMaxTokens {
		return true
	}
	// Short prompt with no complex hint => likely a direct question (math/fact).
	return true
}

func (s *Server) chatCompletionsCouncilTriage(w http.ResponseWriter, r *http.Request, req providers.ChatCompletionRequest, requestID string) {
	// Triage model = configured strong candidate if it is inside the effective
	// council universe; otherwise use the first allowed model.
	universe := councilModelUniverse(s.cfg.CouncilCandidates, s.cfg.DefaultModelPool)
	triageModel := strings.TrimSpace(s.cfg.CouncilTriageModel)
	if !councilModelInUniverse(triageModel, s.cfg.CouncilCandidates, s.cfg.DefaultModelPool) {
		triageModel = ""
	}
	if triageModel == "" && len(universe) > 0 {
		triageModel = universe[0]
	}
	if triageModel == "" {
		// fallback to normal council
		s.chatCompletionsCouncil(w, r, req, requestID)
		return
	}
	sub := req
	sub.Model = triageModel
	sub.Messages = withConflictInstruction(req.Messages)
	ctx, cancel := context.WithTimeout(r.Context(), councilRequestTimeout())
	defer cancel()
	t0 := time.Now()
	// The triage path has no second candidate, so an empty or truncated
	// answer is the whole answer. Retry it the same way.
	var resp providers.ChatCompletionResponse
	var err error
	retries := councilCandidateRetries()
	for attempt := 0; ; attempt++ {
		resp, _, err = s.providers.ChatCompletionOnModel(ctx, triageModel, sub)
		if err == nil && len(resp.Choices) > 0 {
			finish := resp.Choices[0].FinishReason
			// Judge usability on the CONTENT alone. Falling back to the
			// reasoning inside this loop made the text never empty, so the
			// retry never fired and the thinking was handed to the user as
			// the answer. The reasoning fallback is the LAST resort, applied
			// after the retries are spent (below).
			text := resp.Choices[0].Message.Content
			if councilCandidateUsable(text, finish) {
				break
			}
		}
		if attempt >= retries {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
	}
	elapsed := time.Since(t0).Milliseconds()
	triageUsage := providers.CompletionUsage{}
	if err == nil {
		triageUsage = resp.Usage
	}
	// Emit triage markers so behavior is observable.
	w.Header().Set("X-Council-Mode", "triage")
	w.Header().Set("X-Council-Triage-Model", triageModel)
	w.Header().Set("X-Council-Latency-Ms", fmt.Sprintf("%d", elapsed))
	if err != nil {
		// upstream error: degrade to full council as safety net
		w.Header().Set("X-Council-Triage-Fallback", "1")
		s.chatCompletionsCouncil(w, r, req, requestID)
		return
	}
	finalContent := ""
	if len(resp.Choices) > 0 {
		// Last resort: the model thought but produced no answer.
		finalContent = resp.Choices[0].Message.Content
		// Reasoning models may return content=null with reasoning_content instead.
		if strings.TrimSpace(finalContent) == "" {
			finalContent = resp.Choices[0].Message.ReasoningContent
		}
	}
	if strings.TrimSpace(finalContent) == "" {
		w.Header().Set("X-Council-Triage-Fallback", "empty")
		s.chatCompletionsCouncil(w, r, req, requestID)
		return
	}
	// OpenAI-style response
	var out providers.ChatCompletionResponse
	out.ID = requestID
	out.Object = "chat.completion"
	out.Created = time.Now().Unix()
	out.Model = "council"
	type triageChoice = struct {
		Index   int `json:"index"`
		Message struct {
			Role             string                   `json:"role"`
			Content          string                   `json:"content"`
			Reasoning        string                   `json:"reasoning,omitempty"`
			ReasoningContent string                   `json:"reasoning_content,omitempty"`
			ToolCallID       string                   `json:"tool_call_id,omitempty"`
			ToolCalls        []providers.ChatToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	}
	var ch triageChoice
	ch.Index = 0
	ch.Message.Role = "assistant"
	ch.Message.Content = finalContent
	ch.FinishReason = "stop"
	out.Choices = append(out.Choices, ch)
	// The triage path answers with a single model, so its usage is that
	// model's usage. Clients that meter tokens were seeing zeros.
	out.Usage = providers.CompletionUsage{
		PromptTokens:     triageUsage.PromptTokens,
		CompletionTokens: triageUsage.CompletionTokens,
		TotalTokens:      triageUsage.PromptTokens + triageUsage.CompletionTokens,
	}
	// Self-learning: a triage run is still real evidence about the model.
	if s.councilLearner != nil {
		s.councilLearner.observe(triageModel, classifyCouncilBucket(lastUserText(req)),
			strings.TrimSpace(finalContent) != "", time.Since(t0).Milliseconds(), 0)
	}
	if req.Stream {
		writeSSECouncil(w, out)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) chatCompletionsCouncil(w http.ResponseWriter, r *http.Request, req providers.ChatCompletionRequest, requestID string) {
	started := time.Now()

	// ---- Phase 0: resolve candidates from the effective universe ----
	// A non-empty COUNCIL_CANDIDATES is an explicit operator whitelist.
	// Otherwise the candidate universe is exactly the AUTO model pool.
	candidates := councilModelUniverse(s.cfg.CouncilCandidates, s.cfg.DefaultModelPool)
	slog.Info("council candidate universe",
		"override", s.cfg.CouncilCandidates,
		"config_pool", s.cfg.DefaultModelPool,
		"env_pool", os.Getenv("DEFAULT_MODEL_POOL"),
		"candidates", candidates,
	)
	synth := councilPickAllowedModel(
		s.cfg.CouncilSynthesizer,
		councilDefaultSynthesizerEnv,
		s.cfg.CouncilCandidates,
		s.cfg.DefaultModelPool,
	)

	// Self-learning: when the learner has enough evidence, the candidate set is
	// chosen from learned per-task-bucket quality profiles instead of the static
	// list, so replacing the underlying models does not degrade the council.
	// The static list stays as the cold-start fallback.
	taskBucket := classifyCouncilBucket(lastUserText(req))
	if s.councilLearner != nil {
		learned := s.councilLearner.selectCandidates(taskBucket, candidates, councilLearnerCandidateCountValue())
		if len(learned) > 0 {
			candidates = learned
		}
		learnedSynth := s.councilLearner.synthModel(taskBucket, synth)
		if learnedSynth != "" {
			synth = learnedSynth
		}
	}

	// ---- Phase 1: parallel fan-out ----
	// Each candidate gets a different angle, so the committee contributes
	// complementary evidence instead of three copies of one reasoning path.
	roles := councilCandidateRoles()
	answers := make([]councilAnswer, len(candidates))
	fanoutStart := time.Now()
	var wg sync.WaitGroup
	for i, m := range candidates {
		wg.Add(1)
		go func(i int, model string) {
			defer wg.Done()
			t0 := time.Now()
			sub := req
			sub.Model = model
			sub.Stream = false
			if i < len(roles) {
				sub.Messages = withCandidateRole(req.Messages, roles[i])
			}
			if cap := councilCandidateMaxTokens(); cap > 0 {
				if sub.MaxTokens <= 0 || sub.MaxTokens > cap {
					sub.MaxTokens = cap
				}
			}
			ctx, cancel := context.WithTimeout(r.Context(), councilCandidateTimeout())
			defer cancel()
			// Retry an empty or truncated answer instead of dropping the
			// seat. The provider round-robins to another key on the next
			// attempt, so a transient rate limit is usually gone by then.
			retries := councilCandidateRetries()
			for attempt := 0; ; attempt++ {
				resp, channel, err := s.providers.ChatCompletionOnModel(ctx, model, sub)
				answers[i] = councilAnswer{
					Model:     model,
					Channel:   channel,
					LatencyMS: time.Since(t0).Milliseconds(),
				}
				if err != nil {
					answers[i].Error = err.Error()
					if attempt < retries {
						time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
						continue
					}
					return
				}
				answers[i].Prompt = resp.Usage.PromptTokens
				answers[i].Completion = resp.Usage.CompletionTokens
				finishReason := ""
				if len(resp.Choices) > 0 {
					finishReason = resp.Choices[0].FinishReason
					answers[i].Content = resp.Choices[0].Message.Content
				}
				// Judged on the content alone: the reasoning fallback would
				// make the text never empty, so the retry would never fire.
				if councilCandidateUsable(answers[i].Content, finishReason) {
					break
				}
				answers[i].Error = "empty content"
				if finishReason == "length" {
					answers[i].Error = "truncated (finish_reason=length)"
				}
				// Last resort: the model thought but produced no answer.
				// Only now is the reasoning better than nothing — and it is
				// marked as what it is.
				if strings.TrimSpace(answers[i].Content) == "" &&
					strings.TrimSpace(resp.Choices[0].Message.ReasoningContent) != "" {
					answers[i].Content = resp.Choices[0].Message.ReasoningContent
					answers[i].Error = "answered from reasoning only"
				}
				if attempt < retries {
					// The provider round-robins to another key on the next
					// attempt, so a transient rate limit usually clears.
					slog.Info("council candidate retried", "model", model,
						"attempt", attempt+1, "of", retries, "reason", answers[i].Error,
						"channel", answers[i].Channel)
					time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
					continue
				}
				// A truncated answer is a budget artefact, not a model failure:
				// keep the partial text and tell the synthesizer it is partial.
				if finishReason == "length" && councilSalvageableTruncation(answers[i].Content) {
					answers[i].Error = ""
					answers[i].Truncated = true
					slog.Info("council candidate salvaged from truncation", "model", model,
						"runes", utf8.RuneCountInString(strings.TrimSpace(answers[i].Content)),
						"attempts", attempt+1)
					return
				}
				slog.Warn("council candidate dropped", "model", model,
					"reason", answers[i].Error, "attempts", attempt+1)
				return
			}
			// Self-learning: fold this candidate's real outcome back into the
			// learned profile so the next selection reflects what actually works.
			// Transport failures are skipped: they say nothing about the model
			// and councilScore() would otherwise floor it at 0.05 for good.
			if s.councilLearner != nil && councilFailureChargeable(answers[i]) {
				s.councilLearner.observe(model, taskBucket, strings.TrimSpace(answers[i].Content) != "", time.Since(t0).Milliseconds(), 0)
			}
		}(i, m)
	}
	wg.Wait()
	fanoutMs := time.Since(fanoutStart).Milliseconds()

	// ---- Phase 2: collect usable answers ----
	var usable []councilAnswer
	var failed []string
	for _, a := range answers {
		if a.Error == "" && strings.TrimSpace(a.Content) != "" {
			usable = append(usable, a)
		} else {
			failed = append(failed, fmt.Sprintf("%s(%s)", a.Model, a.Error))
		}
	}

	degraded := false
	if len(usable) == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{
			"message":       "council: all candidate models failed",
			"type":          "upstream_error",
			"failed_models": failed,
			"request_id":    requestID,
		}})
		return
	}
	if len(usable) < councilMinAnswers {
		// Degraded: single best answer pass-through. Rank defects FIRST: a
		// relay billing body or a candidate's leaked reasoning must never be
		// shown while a real answer exists, even if the junk is faster.
		degraded = true
		sort.SliceStable(usable, func(a, b int) bool {
			da, db := councilAnswerDefect(usable[a]), councilAnswerDefect(usable[b])
			if da != db {
				return da < db
			}
			return usable[a].LatencyMS < usable[b].LatencyMS
		})
	}

	// Build the final answer content.
	var finalContent string
	var synthChannel string
	// synthModelUsed names the model that actually performed the synthesis.
	// It is deliberately NOT the same variable as the surviving candidate's
	// model: reporting a candidate as the synthesizer makes it look like the
	// council answered itself.
	var synthModelUsed string
	// Declared here, not inside the synthesis branch: the usage record is
	// written after the branch, and it must see the synthesizer's tokens
	// even when no synthesis ran.
	var synthPromptTokens, synthCompletionTokens int
	if degraded {
		finalContent = usable[0].Content
		synthChannel = usable[0].Channel
	} else {
		// ---- Phase 3: consensus synthesis ----
		// The synthesizer prompt is A/B testable: X-Council-Synth-Variant: 1
		// selects the B side, so one binary can serve a controlled experiment.
		synthVariant := 0
		if v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Council-Synth-Variant"))); v == "1" || v == "b" {
			synthVariant = 1
		}
		// The output form is a first-class choice, not an A/B variant: the
		// four-section disagreement report is the council's original shape
		// and must be selectable per request without an env change and a
		// restart.
		synthStyle := councilResolvedSynthStyle(r)
		var sb strings.Builder
		labels := []string{"A", "B", "C", "D", "E"}
		// The synthesis phase is about half of the council's latency, and it
		// is bounded by how much it has to read: the candidates write ~1300
		// tokens each, so the synthesizer starts from ~2600 tokens of other
		// people's prose. Bounding that input is the direct lever on the
		// synthesis time — at the risk of cutting the part the synthesizer
		// needed, which is why it is configurable and measured.
		inputChars := councilSynthInputChars()
		for i, a := range usable {
			lbl := fmt.Sprintf("Model-%s", labels[i%len(labels)])
			content := a.Content
			if inputChars > 0 {
				if r := []rune(content); len(r) > inputChars {
					content = string(r[:inputChars]) + "\n...[truncated]"
				}
			}
			partial := ""
			if a.Truncated {
				partial = " [PARTIAL: this answer was cut off by its output limit; do not treat its ending as a position]"
			}
			sb.WriteString(fmt.Sprintf("--- %s (%s)%s ---\n%s\n\n", lbl, a.Model, partial, content))
		}
		synthReq := providers.ChatCompletionRequest{
			Model: synth,
			// The synthesis is a drafting task, not a research task.
			ReasoningEffort: councilSynthReasoning(),
			Messages: []providers.ChatMessage{{
				Role: "user",
				Content: synthPromptFor(synthStyle, synthVariant) +
					"Question:\n" + lastUserText(req) +
					"\n\nConversation so far (the user's own statements are authoritative for THIS conversation; reference knowledge is a separate source that may disagree):\n" + conversationSoFar(req) +
					"\n\nModel answers:\n\n" + sb.String() +
					"\nSynthesize the final answer now:",
			}},
			// Synthesizer gets an independent budget large enough to digest all
			// candidate answers — a small caller max_tokens (e.g. 200) must not
			// starve the synthesis of tokens.
			MaxTokens: councilSynthMaxTokensFor(req.MaxTokens),
		}
		// Synthesis: try the configured synthesizer first, then fall back to the
		// best candidate. A rate-limited synthesizer must not stall the request
		// for the whole council budget — a candidate can always do the merge.
		// At most two synthesis attempts: the configured synthesizer and ONE
		// fallback candidate. Chaining every candidate multiplies the worst
		// case by the candidate count and can exceed the client timeout.
		// The synthesis chain must contain a model that does NOT share the
		// synthesizer's upstream quota. Every candidate in this deployment
		// came from the same account, so a rate-limited synthesizer had no
		// escape: the fallback was another candidate on the same quota, and
		// the whole council degraded to returning one answer verbatim.
		//
		// COUNCIL_SYNTH_FALLBACK_MODELS lists models on other upstreams, to
		// be tried after the configured synthesizer and before the
		// candidates. They are used ONLY for synthesis; they never appear in
		// the fan-out, so their availability, not their quality, is what
		// matters here.
		synthChain := []string{synth}
		for _, m := range councilModelsFromUniverse(
			councilSynthFallbackModels(),
			s.cfg.CouncilCandidates,
			s.cfg.DefaultModelPool,
		) {
			if m != synth {
				synthChain = append(synthChain, m)
			}
		}
		for _, c := range usable {
			if c.Model != synth {
				synthChain = append(synthChain, c.Model)
				break
			}
		}
		var resp providers.ChatCompletionResponse
		var channel string
		var err error
		synthContent := ""
		for _, cand := range synthChain {
			sctx, scancel := context.WithTimeout(r.Context(), councilSynthTimeout())
			// The request must carry the model being tried. It was built once
			// with the original synthesizer and never updated, so every
			// fallback attempt asked the upstream for the ORIGINAL model —
			// which 404s as soon as the fallback differs from it. The chain
			// therefore never reached a working fallback, and the council
			// degraded instead of trying the models on the other upstreams.
			synthReq.Model = cand
			resp, channel, err = s.providers.ChatCompletionOnModel(sctx, cand, synthReq)
			scancel()
			if err == nil {
				synthPromptTokens += resp.Usage.PromptTokens
				synthCompletionTokens += resp.Usage.CompletionTokens
			}
			if err == nil && len(resp.Choices) > 0 {
				synthContent = resp.Choices[0].Message.Content
				// Reasoning synthesizer may return content=null with
				// reasoning_content instead — use it as fallback.
				if strings.TrimSpace(synthContent) == "" {
					synthContent = resp.Choices[0].Message.ReasoningContent
				}
				// A relay may answer HTTP 200 with a billing-error body.
				// Accepting it once returned an upstream invoice as the
				// council's final answer; treat it as a failed attempt so the
				// chain moves on to the next synthesizer.
				if councilLooksLikeBillingError(synthContent) {
					slog.Warn("council synthesizer rejected billing-error body",
						"model", cand, "channel", channel)
					synthContent = ""
				}
			}
			if err == nil && strings.TrimSpace(synthContent) != "" {
				synth = cand
				break
			}
			synthContent = ""
		}
		if err == nil && strings.TrimSpace(synthContent) != "" {
			finalContent = synthContent
			synthChannel = channel
			synthModelUsed = synth
		} else {
			// Synthesis failed: fall back to the best usable answer. Defects
			// outrank length — raw reasoning or a billing body is worse than a
			// shorter real answer.
			sort.SliceStable(usable, func(a, b int) bool {
				da, db := councilAnswerDefect(usable[a]), councilAnswerDefect(usable[b])
				if da != db {
					return da < db
				}
				return len(usable[a].Content) > len(usable[b].Content)
			})
			finalContent = usable[0].Content
			synthChannel = usable[0].Channel
			degraded = true
			if err != nil {
				failed = append(failed, fmt.Sprintf("synthesizer(%s)", err.Error()))
			} else {
				failed = append(failed, "synthesizer(empty)")
			}
		}
	}

	elapsed := time.Since(started).Milliseconds()
	synthMs := elapsed - fanoutMs
	if synthMs < 0 {
		synthMs = 0
	}

	// Record the council's own usage. The council path returns before the
	// standard usage_events write, so without this the entire council was
	// invisible: zero calls, zero cost, zero success rate in every
	// production statistic.
	s.recordCouncilUsage(requestID, usable, failed, synthModelUsed, synthChannel,
		synthPromptTokens, synthCompletionTokens, elapsed, router.ClassifyTask(req))

	// ---- Emit headers for observability ----
	// The two phases are timed separately: the p90 is otherwise unattributable,
	// and the two have completely different fixes (a slow candidate is a quota
	// problem, a slow synthesis is an input-size problem).
	w.Header().Set("X-Council-Fanout-Ms", fmt.Sprintf("%d", fanoutMs))
	w.Header().Set("X-Council-Synth-Ms", fmt.Sprintf("%d", synthMs))
	var modelsUsed []string
	for _, a := range usable {
		modelsUsed = append(modelsUsed, a.Model)
	}
	w.Header().Set("X-Council-Models", strings.Join(modelsUsed, ","))
	// X-Route-Model on the council path: the council is reached both by
	// model=council and by AUTO on a complex request, and a caller
	// should be able to tell which model actually answered in either
	// case. The synthesizer is the model that wrote the answer, so it
	// is the one to report.
	if synthModelUsed != "" {
		w.Header().Set("X-Route-Model", synthModelUsed)
	}
	if synthModelUsed != "" {
		w.Header().Set("X-Council-Synth-Model", synthModelUsed)
		w.Header().Set("X-Council-Synth-Style", councilEffectiveStyle(councilResolvedSynthStyle(r)))
		w.Header().Set("X-Council-Synth-Channel", synthChannel)
	} else {
		// No synthesis ran (degraded to a single candidate, or the
		// synthesizer itself failed): say so explicitly instead of naming a
		// candidate as the synthesizer.
		w.Header().Set("X-Council-Synth-Model", "none")
		w.Header().Set("X-Council-Synth-Channel", "none")
	}
	if degraded {
		w.Header().Set("X-Council-Degraded", "1")
	}
	if len(failed) > 0 {
		w.Header().Set("X-Council-Failed", strings.Join(failed, "; "))
	}
	w.Header().Set("X-Council-Latency-Ms", fmt.Sprintf("%d", elapsed))

	// ---- Build OpenAI-style response ----
	var resp providers.ChatCompletionResponse
	resp.ID = requestID
	resp.Object = "chat.completion"
	resp.Created = time.Now().Unix()
	resp.Model = "council"
	// Report the real token spend: every candidate call plus the synthesis.
	// Leaving Usage at zero made the council look free to every client that
	// meters tokens, and hid the fan-out cost from the measurements used to
	// tune it.
	councilUsagePrompt, councilUsageCompletion := 0, 0
	for _, a := range usable {
		councilUsagePrompt += a.Prompt
		councilUsageCompletion += a.Completion
	}
	councilUsagePrompt += synthPromptTokens
	councilUsageCompletion += synthCompletionTokens
	resp.Usage = providers.CompletionUsage{
		PromptTokens:     councilUsagePrompt,
		CompletionTokens: councilUsageCompletion,
		TotalTokens:      councilUsagePrompt + councilUsageCompletion,
	}
	type councilChoice = struct {
		Index   int `json:"index"`
		Message struct {
			Role             string                   `json:"role"`
			Content          string                   `json:"content"`
			Reasoning        string                   `json:"reasoning,omitempty"`
			ReasoningContent string                   `json:"reasoning_content,omitempty"`
			ToolCallID       string                   `json:"tool_call_id,omitempty"`
			ToolCalls        []providers.ChatToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	}
	var choice councilChoice
	choice.Index = 0
	choice.Message.Role = "assistant"
	choice.Message.Content = finalContent
	choice.FinishReason = "stop"
	resp.Choices = append(resp.Choices, choice)

	if req.Stream {
		writeSSECouncil(w, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeSSECouncil emits an OpenAI-style SSE stream for the council response.
func writeSSECouncil(w http.ResponseWriter, resp providers.ChatCompletionResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	content := ""
	if len(resp.Choices) > 0 {
		content = resp.Choices[0].Message.Content
	}
	const chunkSize = 256
	runes := []rune(content)
	for i := 0; i < len(runes); i += chunkSize {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		ev := map[string]any{
			"id":      resp.ID,
			"object":  "chat.completion.chunk",
			"created": resp.Created,
			"model":   "council",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]string{"content": string(runes[i:end])},
			}},
		}
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(ev))
		flusher.Flush()
	}
	done := map[string]any{
		"id":      resp.ID,
		"object":  "chat.completion.chunk",
		"created": resp.Created,
		"model":   "council",
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]string{},
			"finish_reason": "stop",
		}},
		// The usage must travel with the stream. Without it a streaming
		// client sees zero tokens for the whole council, while the
		// non-streaming path reports them correctly — which is why the
		// council looked free in Hermes and cost 3x in the gateway's own
		// accounting. The single-model stream puts the usage on its last
		// chunk; do the same here.
		"usage": resp.Usage,
	}
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(done))
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// lastUserText extracts the last user message content from the request.
func lastUserText(req providers.ChatCompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" && strings.TrimSpace(req.Messages[i].Content) != "" {
			return req.Messages[i].Content
		}
	}
	return ""
}
