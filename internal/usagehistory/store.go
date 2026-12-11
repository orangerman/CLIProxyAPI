// Package usagehistory keeps a non-consuming, credential-free usage journal for the dashboard.
package usagehistory

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Store writes one sanitized JSON line per execution, partitioned by UTC date.
// Completed records survive restarts; queue consumers never remove these records.
type Store struct {
	dir             string
	mu              sync.Mutex
	writeFailed     atomic.Bool
	liveTPS         [liveWindowSeconds]tpsBucket
	cacheMu         sync.Mutex
	cache           map[string]cachedDay
	settingsMu      sync.Mutex
	settings        *settings
	lastMaintenance time.Time
}

var current atomic.Pointer[Store]

// Configure selects storage beside the server config, independently of the usage queue.
func Configure(dir string)  { current.Store(New(dir)) }
func New(dir string) *Store { return &Store{dir: dir, cache: make(map[string]cachedDay)} }

// Record is called by the existing asynchronous usage sink, with the same statistics toggle.
func Record(record coreusage.Record, clientIP string) error {
	return RecordClient(record, clientIP, "")
}

func RecordClient(record coreusage.Record, clientIP, userAgent string) error {
	store := current.Load()
	if store == nil {
		return nil
	}
	err := store.appendRecord(record, clientIP, clientPlatform(userAgent))
	store.writeFailed.Store(err != nil)
	return err
}

type journalRecord struct {
	Platform     string                   `json:"platform,omitempty"`
	Failure      string                   `json:"failure,omitempty"`
	TTFT         time.Duration            `json:"ttft_ns,omitempty"`
	LongWrites   int64                    `json:"long_writes,omitempty"`
	Timestamp    time.Time                `json:"timestamp"`
	Model        string                   `json:"model"`
	PricingModel string                   `json:"pricing_model,omitempty"`
	ServiceTier  string                   `json:"service_tier,omitempty"`
	Failed       bool                     `json:"failed"`
	Tokens       coreusage.TokenBreakdown `json:"tokens"`
	ClientIP     string                   `json:"client_ip,omitempty"`
	GenerationNS time.Duration            `json:"generation_ns,omitempty"`
}

// NormalizeClientIP uses one representation for IPv4, IPv6 and mapped IPv4 addresses.
func NormalizeClientIP(value string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

func (s *Store) Append(record coreusage.Record, clientIP string) error {
	return s.appendRecord(record, clientIP, "")
}

func (s *Store) appendRecord(record coreusage.Record, clientIP, platform string) error {
	if s == nil || s.dir == "" {
		return errors.New("usage history storage unavailable")
	}
	timestamp := record.RequestedAt
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	model := strings.TrimSpace(record.Model)
	if model == "" {
		model = "unknown"
	}
	tier := record.ResponseServiceTier
	if tier == "" {
		tier = record.EffectiveServiceTier
	}
	if tier == "" {
		tier = record.ServiceTier
	}
	entry := journalRecord{Timestamp: timestamp.UTC(), Model: model,
		PricingModel: strings.TrimSpace(record.ResponseModel), ServiceTier: tier,
		Failed: record.Failed, Tokens: detail.TokenBreakdown, ClientIP: NormalizeClientIP(clientIP)}
	entry.Platform = platform
	if detail.CacheCreation12hTokens != nil {
		entry.LongWrites = max(0, min(*detail.CacheCreation12hTokens, entry.Tokens.Input.CacheWriteTokens))
	}
	if record.Failed {
		entry.Failure = failureCategory(record.Fail.StatusCode)
	}
	if record.Stream && !record.Failed && coreusage.GenerateEnabled(record.Generate) && record.GenerationDuration > 0 {
		if record.Latency > record.GenerationDuration {
			entry.TTFT = record.Latency - record.GenerationDuration
		}
		// Tool arguments can arrive in one buffered burst. The provider reports
		// output tokens for the entire turn, so mixed turns have no separate text TPS.
		if entry.Tokens.Output.TotalTokens > 1 && !record.StreamedToolCall && !hasToolUsage(detail) {
			entry.GenerationNS = record.GenerationDuration
		}
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, timestamp.UTC().Format(time.DateOnly)+".jsonl")
	if err = s.restoreArchivedDay(path); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	// Keep the next execution separate if a previous write ended mid-record.
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if end > 0 {
		var last [1]byte
		if _, err = file.ReadAt(last[:], end-1); err != nil {
			return errors.Join(err, file.Close())
		}
		if last[0] != '\n' {
			payload = append([]byte{'\n'}, payload...)
		}
	}
	_, errWrite := file.Write(payload)
	errClose := file.Close()
	if err = errors.Join(errWrite, errClose); err != nil {
		return err
	}
	if entry.GenerationNS > 0 {
		s.addLiveTPS(timestamp.Add(record.Latency), entry)
	}
	return nil
}

// ModelUsage reports disjoint token categories; reasoning is already included in output.
type ModelUsage struct {
	EmptyRequests int64   `json:"empty_requests"`
	Day           string  `json:"date,omitempty"`
	ClientIP      string  `json:"client_ip,omitempty"`
	Device        string  `json:"device,omitempty"`
	TTFTMillis    float64 `json:"ttft_ms"`
	TTFTSamples   int64   `json:"ttft_samples"`
	TPSPoint
	CacheSavings       float64          `json:"cache_savings_usd"`
	Failures           map[string]int64 `json:"failures,omitempty"`
	generation         tpsTotal
	firstTokenNS       float64
	Model              string  `json:"model"`
	Requests           int64   `json:"requests"`
	Failed             int64   `json:"failed"`
	InputTokens        int64   `json:"input_tokens"`
	OutputTokens       int64   `json:"output_tokens"`
	CacheReadTokens    int64   `json:"cache_read_tokens"`
	CacheWriteTokens   int64   `json:"cache_write_tokens"`
	ReasoningTokens    int64   `json:"reasoning_tokens"`
	UnclassifiedTokens int64   `json:"unclassified_tokens"`
	TotalTokens        int64   `json:"total_tokens"`
	EstimatedCostUSD   float64 `json:"estimated_cost_usd"`
	UnpricedRequests   int64   `json:"unpriced_requests"`
}

type Summary struct {
	Days         []ModelUsage `json:"days"`
	Devices      []ModelUsage `json:"devices"`
	Skipped      int64        `json:"skipped_records"`
	From         time.Time    `json:"from"`
	To           time.Time    `json:"to"`
	Models       []ModelUsage `json:"models"`
	PricingDate  string       `json:"pricing_date"`
	HistoryStart string       `json:"history_start,omitempty"`
	ClientIPs    []string     `json:"client_ips"`
}

// Query uses an inclusive start and exclusive end, and never pops the usage queue.
func Query(ctx context.Context, from, to time.Time, clientIP string) (Summary, error) {
	store := current.Load()
	if store == nil {
		return Summary{}, errors.New("usage history storage unavailable")
	}
	return store.Query(ctx, from, to, clientIP)
}
