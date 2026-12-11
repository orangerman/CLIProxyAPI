package usagehistory

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestDashboardGroupingAndArchive(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "history"))
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	ip := "192.0.2.1"
	record := coreusage.Record{RequestedAt: start, Model: "alias", ResponseModel: "gpt-6.3-astra-2026-12-01", Provider: "codex", Stream: true, Latency: 3 * time.Second, GenerationDuration: 2 * time.Second,
		Detail: coreusage.Detail{TokenBreakdown: coreusage.NewSubsetTokenBreakdown(100, 30, 0, 41, 10, 141)}}
	appendOne := func() {
		t.Helper()
		if err := s.appendRecord(record, ip, "linux"); err != nil {
			t.Fatal(err)
		}
	}
	appendOne()
	configPath := filepath.Join(dir, "usage-dashboard.json")
	if err := os.WriteFile(configPath, []byte(`{"devices":{"192.0.2.1/linux":"WSL"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	query := func() Summary {
		t.Helper()
		result, err := s.Query(t.Context(), start, start.AddDate(0, 0, 2), ip)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	r := query()
	if len(r.Days) != 2 || r.Days[1].Requests != 0 || r.Devices[0].Device != "WSL" || r.Days[0].TTFTMillis != 1000 || *r.Models[0].TPS != 20 || math.Abs(r.Models[0].CacheSavings-.000228) > 1e-9 {
		t.Fatalf("incorrect aggregates %+v", r)
	}
	_, live, err := s.liveByModel(start.Add(5 * time.Second))
	if err != nil || live["alias"].Samples != 1 {
		t.Fatal("model live samples missing")
	}
	if len(s.cache) != 1 {
		t.Fatal("missing cached aggregates")
	}
	path := filepath.Join(s.dir, "2026-09-30.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("broken\n" + strings.Repeat("x", 100000) + "\npartial"); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	appendOne()
	if err = s.archiveBefore(start.AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path + ".gz"); err != nil {
		t.Fatal(err)
	}
	if r = query(); r.Skipped != 3 || r.Models[0].Requests != 2 {
		t.Fatalf("archive: %+v", r)
	}
	appendOne()
	if r = query(); r.Models[0].Requests != 3 {
		t.Fatal("late arrival lost or duplicated")
	}
	if err = os.WriteFile(configPath, []byte(`{"prices":{"gpt-6.3-astra":{"input":1,"output":2,"read":0.1,"write":1.25}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if next := query(); next.Models[0].EstimatedCostUSD >= r.Models[0].EstimatedCostUSD {
		t.Fatal("price cache was not invalidated")
	}
}

func TestStandardTableAndUnknownRates(t *testing.T) {
	table := "<table><tr><th>Model</th><th>Input</th><th>Output</th><th>Cached input</th><th>30m write</th><th>12h write</th></tr>"
	row := "<tr><td>gpt-6.3-astra</td><td>$8</td><td>$40</td><td>$0.40</td><td>$10</td><td>$20</td></tr>"
	table += row + strings.Replace(row, "6.3", "6.2", 1) + "</table>"
	rates, err := parseStandardRates(strings.NewReader(table))
	if err != nil || rates["gpt-6.3-astra"].Read != .4 {
		t.Fatal("standard pricing parse failed", err)
	}
	if _, err = parseStandardRates(strings.NewReader(strings.Replace(table, "Output", "Other", 1))); err == nil {
		t.Fatal("invalid pricing table accepted")
	}
	m := ModelUsage{}
	m.add(journalRecord{Model: "gpt-6.2-sol", PricingModel: "unknown", Tokens: coreusage.NewSubsetTokenBreakdown(10, 0, 0, 0, 0, 10)}, bundled)
	m.add(journalRecord{Model: "unknown", Tokens: coreusage.NewSubsetTokenBreakdown(0, 0, 0, 0, 0, 0)}, bundled)
	if m.EmptyRequests != 1 || m.UnpricedRequests != 1 || m.EstimatedCostUSD != 0 {
		t.Fatal("coverage incorrect")
	}
}
