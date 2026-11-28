package usagehistory

import (
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestTPSUsesQualifiedSamplesAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	zone := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 11, 28, 0, 1, 0, 0, zone)
	appendSample := func(at time.Time, tokens int64, duration time.Duration, adjust func(*coreusage.Record)) {
		t.Helper()
		record := coreusage.Record{
			RequestedAt: at, Latency: 20 * time.Second, Model: "test", Stream: true,
			GenerationDuration: duration,
			Detail:             coreusage.Detail{TokenBreakdown: coreusage.NewSubsetTokenBreakdown(0, 0, 0, tokens, 0, tokens)},
		}
		if adjust != nil {
			adjust(&record)
		}
		if err := store.Append(record, ""); err != nil {
			t.Fatal(err)
		}
	}
	appendSample(now.Add(-40*time.Second), 61, time.Second, nil)
	appendSample(now.Add(-20*time.Second), 61, 3*time.Second, nil)
	appendSample(now.Add(-70*time.Second), 21, 2*time.Second, nil) // Began yesterday, finished within the live window.
	appendSample(now.Add(-80*time.Second), 81, time.Second, nil)   // Exactly at the live cutoff.
	appendSample(now.Add(-20*time.Second), 101, time.Second, func(record *coreusage.Record) { record.Failed = true })
	appendSample(now.Add(-20*time.Second), 101, time.Second, func(record *coreusage.Record) { record.Stream = false })
	appendSample(now.Add(-20*time.Second), 101, time.Second, func(record *coreusage.Record) { record.Generate = coreusage.GenerateFlag(false) })
	appendSample(now.Add(-20*time.Second), 101, 0, nil) // Old journal format without timing.
	appendSample(now.Add(-20*time.Second), 1, time.Second, nil)

	assertTPS := func(point TPSPoint, rate float64, samples int64) {
		t.Helper()
		if point.TPS == nil || *point.TPS != rate || point.Samples != samples {
			t.Fatalf("TPS = %+v, want %v TPS over %d samples", point, rate, samples)
		}
	}
	live, err := store.queryLiveTPS(now)
	if err != nil {
		t.Fatal(err)
	}
	assertTPS(live, 140.0/6.0, 3)
	live, err = store.queryLiveTPS(now.Add(time.Minute))
	if err != nil || live.TPS != nil || live.Samples != 0 {
		t.Fatalf("expired live TPS = %+v, err = %v", live, err)
	}

	days, err := New(dir).queryDailyTPS(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 7 || days[0].Date != "2026-11-22" || days[6].Date != "2026-11-28" {
		t.Fatalf("unexpected local dates: %+v", days)
	}
	if days[4].TPS != nil || days[4].Samples != 0 {
		t.Fatalf("missing day was not left empty: %+v", days[4])
	}
	assertTPS(days[5].TPSPoint, 100.0/3.0, 2)
	assertTPS(days[6].TPSPoint, 30, 2)
}
