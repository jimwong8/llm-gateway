package providers

import (
	"context"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrModelDailyCap is returned when a model has already consumed its quota for
// today. AUTO treats it like any other candidate failure and moves on.
var ErrModelDailyCap = errors.New("model daily cap reached")

const modelDailyKeyPrefix = "llm-gateway:modelday:"

// Per-model daily request cap.
//
// Some upstreams meter per ACCOUNT per day rather than per minute: OpenRouter's
// free tier allows 1000 requests/day shared by every :free model on that
// account. The gateway could express per-channel rolling budgets and per-minute
// gates but not "stop using THIS model after N successes today", so one busy
// day ran the account to zero and every later request still paid a round trip
// on a guaranteed 429.
//
// Config: MODEL_DAILY_CAP="model=800,other/model:free=900" (names are matched
// case-insensitively). Only successful completions are counted, because that is
// what these upstreams meter; failures are the health/cooldown layer's job.
func parseModelDailyCaps(raw string) map[string]int {
	out := map[string]int{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx := strings.LastIndex(part, "=")
		if idx <= 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(part[:idx]))
		n, err := strconv.Atoi(strings.TrimSpace(part[idx+1:]))
		if err != nil || n <= 0 || name == "" {
			continue
		}
		out[name] = n
	}
	return out
}

func (r *Registry) modelDailyCap(model string) int {
	if r == nil || len(r.modelCaps) == 0 {
		return 0
	}
	return r.modelCaps[strings.ToLower(strings.TrimSpace(model))]
}

// modelDailyKeyDaily is the Redis key for one model on the local day of `now`.
func modelDailyKeyDaily(model string, now time.Time) string {
	return modelDailyKeyPrefix + strings.ToLower(strings.TrimSpace(model)) + ":" + now.Format("20060102")
}

// modelDailyTTL keeps a day's counter a little past local midnight so a request
// in flight at the boundary cannot write into yesterday's bucket.
func modelDailyTTL(now time.Time) time.Duration {
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(24 * time.Hour)
	return midnight.Sub(now) + 2*time.Hour
}

func (r *Registry) modelDailyUsed(model string) int {
	now := time.Now()
	if r.redis != nil {
		n, err := r.redis.Get(context.Background(), modelDailyKeyDaily(model, now)).Int()
		if err != nil {
			return 0
		}
		return n
	}
	r.dailyMu.Lock()
	defer r.dailyMu.Unlock()
	return r.dailyCounts[modelDailyKeyDaily(model, now)]
}

func (r *Registry) recordModelDailyUse(model string) {
	if r.modelDailyCap(model) <= 0 {
		return
	}
	now := time.Now()
	key := modelDailyKeyDaily(model, now)
	if r.redis != nil {
		ctx := context.Background()
		n, err := r.redis.Incr(ctx, key).Result()
		if err == nil && n == 1 {
			_ = r.redis.Expire(ctx, key, modelDailyTTL(now)).Err()
		}
		return
	}
	r.dailyMu.Lock()
	r.dailyCounts[key]++
	r.dailyMu.Unlock()
}

// modelDailyCapReached reports whether the model is out of quota for today.
func (r *Registry) modelDailyCapReached(model string) bool {
	capN := r.modelDailyCap(model)
	if capN <= 0 {
		return false
	}
	return r.modelDailyUsed(model) >= capN
}

func (r *Registry) modelDailyCapError(model string) error {
	return &modelDailyCapError{model: model, used: r.modelDailyUsed(model), capN: r.modelDailyCap(model)}
}

type modelDailyCapError struct {
	model string
	used  int
	capN  int
}

func (e *modelDailyCapError) Error() string {
	return "model daily cap reached: " + e.model + " (used " + strconv.Itoa(e.used) + " / cap " + strconv.Itoa(e.capN) + ")"
}

func (e *modelDailyCapError) Is(target error) bool { return target == ErrModelDailyCap }

// ModelDailyUsage is the read-only view of the per-model daily cap, used by the
// admin endpoint and by operators asking "how close is this free tier to its
// account-level day limit".
type ModelDailyUsage struct {
	Model   string `json:"model"`
	Used    int    `json:"used"`
	Cap     int    `json:"cap"`
	ResetAt int64  `json:"reset_at"` // unix seconds, next local midnight
}

// ModelDailyUsage lists every configured cap with its current consumption.
func (r *Registry) ModelDailyUsage() []ModelDailyUsage {
	if r == nil || len(r.modelCaps) == 0 {
		return []ModelDailyUsage{}
	}
	now := time.Now()
	nextMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Add(24 * time.Hour)
	out := make([]ModelDailyUsage, 0, len(r.modelCaps))
	for model, capN := range r.modelCaps {
		out = append(out, ModelDailyUsage{
			Model:   model,
			Used:    r.modelDailyUsed(model),
			Cap:     capN,
			ResetAt: nextMidnight.Unix(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// dailyCapEnv reads the cap configuration once per registry.
func dailyCapEnv() map[string]int {
	return parseModelDailyCaps(os.Getenv("MODEL_DAILY_CAP"))
}

// dailyCountsInit exists so the local fallback map is never nil.
func dailyCountsInit() map[string]int { return map[string]int{} }
