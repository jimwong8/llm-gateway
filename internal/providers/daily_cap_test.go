package providers

import (
	"errors"
	"testing"
	"time"
)

func TestParseModelDailyCaps(t *testing.T) {
	got := parseModelDailyCaps(" a=800 , b/model:free=900,broken, c=0, d=-1, =5")
	want := map[string]int{"a": 800, "b/model:free": 900}
	if len(got) != len(want) {
		t.Fatalf("want %v, got %v", want, got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("want %v, got %v", want, got)
		}
	}
}

func TestModelDailyCapBlocksAtLimit(t *testing.T) {
	r := &Registry{modelCaps: map[string]int{"m1": 2}, dailyCounts: map[string]int{}}

	if r.modelDailyCapReached("m1") {
		t.Fatal("cap must not be reached before any use")
	}
	r.recordModelDailyUse("m1")
	if r.modelDailyCapReached("m1") {
		t.Fatal("cap reached after 1 of 2")
	}
	r.recordModelDailyUse("m1")
	if !r.modelDailyCapReached("m1") {
		t.Fatal("cap must be reached after 2 of 2")
	}
	if n := r.modelDailyUsed("m1"); n != 2 {
		t.Fatalf("want used=2, got %d", n)
	}
}

func TestModelDailyCapIgnoresUnconfiguredModels(t *testing.T) {
	r := &Registry{modelCaps: map[string]int{"m1": 1}, dailyCounts: map[string]int{}}
	r.recordModelDailyUse("other") // must not panic or count
	if r.modelDailyCapReached("other") {
		t.Fatal("unconfigured model must never be capped")
	}
	if len(r.dailyCounts) != 0 {
		t.Fatalf("unconfigured model was counted: %v", r.dailyCounts)
	}
}

func TestModelDailyCapIsPerLocalDay(t *testing.T) {
	day1 := time.Date(2026, 12, 3, 23, 59, 0, 0, time.Local)
	day2 := day1.Add(2 * time.Minute)
	if modelDailyKeyDaily("m1", day1) == modelDailyKeyDaily("m1", day2) {
		t.Fatal("counters must roll over at local midnight")
	}
	if ttl := modelDailyTTL(day1); ttl <= 0 || ttl > 30*time.Hour {
		t.Fatalf("unexpected ttl %v", ttl)
	}
}

func TestModelDailyCapErrorMatchesSentinel(t *testing.T) {
	r := &Registry{modelCaps: map[string]int{"m1": 1}, dailyCounts: map[string]int{}}
	r.recordModelDailyUse("m1")
	err := r.modelDailyCapError("m1")
	if !errors.Is(err, ErrModelDailyCap) {
		t.Fatalf("want ErrModelDailyCap, got %v", err)
	}
	if errors.Is(err, errors.New("something else")) {
		t.Fatal("cap error must not match unrelated errors")
	}
}

func TestModelDailyUsageReportsUsedAndReset(t *testing.T) {
	r := &Registry{modelCaps: map[string]int{"b": 5, "a": 10}, dailyCounts: map[string]int{}}
	r.recordModelDailyUse("a")
	r.recordModelDailyUse("a")

	usage := r.ModelDailyUsage()
	if len(usage) != 2 {
		t.Fatalf("want 2 entries, got %d", len(usage))
	}
	// Sorted by model so the endpoint output is stable.
	if usage[0].Model != "a" || usage[1].Model != "b" {
		t.Fatalf("not sorted: %+v", usage)
	}
	if usage[0].Used != 2 || usage[0].Cap != 10 {
		t.Fatalf("unexpected usage for a: %+v", usage[0])
	}
	if usage[1].Used != 0 || usage[1].Cap != 5 {
		t.Fatalf("unexpected usage for b: %+v", usage[1])
	}
	if usage[0].ResetAt <= time.Now().Unix() {
		t.Fatalf("reset_at must be in the future, got %d", usage[0].ResetAt)
	}
}

func TestModelDailyUsageEmptyWhenUnconfigured(t *testing.T) {
	r := &Registry{}
	if got := r.ModelDailyUsage(); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
	var nilRegistry *Registry
	if got := nilRegistry.ModelDailyUsage(); len(got) != 0 {
		t.Fatalf("nil registry must return empty, got %v", got)
	}
}
