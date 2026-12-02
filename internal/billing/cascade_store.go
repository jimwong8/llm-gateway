package billing

import (
	"context"
	"fmt"
)

// Cascade Mode persistence: the cascade_events table stores every judge
// verdict + final-answer routing decision as supervisor signal for the
// distillation pipeline (tier 3). request_id correlates with usage_events.

// CascadeEvent is one cascade routing decision.
type CascadeEvent struct {
	RequestID       string
	Route           string // accept | escalated | degraded_draft
	SmallModel      string
	SmallChannel    string
	SmallLatencyMs  int64
	JudgeModel      string
	JudgeChannel    string
	JudgeScore      int
	JudgeReason     string
	JudgeLatencyMs  int64
	BigModel        string
	FinalModel      string
	FinalChannel    string
	Threshold       int
	TotalLatencyMs  int64
	FailedStages    string
	PromptText      string
	SmallDraft      string
	FinalAnswer     string
}

// EnsureCascadeTable creates cascade_events if missing (idempotent).
func (s *Store) EnsureCascadeTable(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS cascade_events (
	id BIGSERIAL PRIMARY KEY,
	prompt_text TEXT NOT NULL DEFAULT '',
	small_draft TEXT NOT NULL DEFAULT '',
	final_answer TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL,
	route TEXT NOT NULL DEFAULT '',
	small_model TEXT NOT NULL DEFAULT '',
	small_channel TEXT NOT NULL DEFAULT '',
	small_latency_ms INT NOT NULL DEFAULT 0,
	judge_model TEXT NOT NULL DEFAULT '',
	judge_channel TEXT NOT NULL DEFAULT '',
	judge_score INT NOT NULL DEFAULT 0,
	judge_reason TEXT NOT NULL DEFAULT '',
	judge_latency_ms INT NOT NULL DEFAULT 0,
	big_model TEXT NOT NULL DEFAULT '',
	final_model TEXT NOT NULL DEFAULT '',
	final_channel TEXT NOT NULL DEFAULT '',
	threshold INT NOT NULL DEFAULT 7,
	total_latency_ms INT NOT NULL DEFAULT 0,
	failed_stages TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`)
	if err != nil {
		return fmt.Errorf("ensure cascade_events: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_cascade_events_route_created ON cascade_events (route, created_at DESC)`)
	if err != nil {
		return fmt.Errorf("ensure cascade_events index: %w", err)
	}
	return nil
}

// InsertCascadeEvent records one cascade decision.
func (s *Store) InsertCascadeEvent(ctx context.Context, e CascadeEvent) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO cascade_events (
	request_id, route, small_model, small_channel, small_latency_ms,
	judge_model, judge_channel, judge_score, judge_reason, judge_latency_ms,
	big_model, final_model, final_channel, threshold, total_latency_ms,
	failed_stages, prompt_text, small_draft, final_answer
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
`, e.RequestID, e.Route, e.SmallModel, e.SmallChannel, e.SmallLatencyMs,
		e.JudgeModel, e.JudgeChannel, e.JudgeScore, e.JudgeReason, e.JudgeLatencyMs,
		e.BigModel, e.FinalModel, e.FinalChannel, e.Threshold, e.TotalLatencyMs,
		e.FailedStages, e.PromptText, e.SmallDraft, e.FinalAnswer)
	return err
}
