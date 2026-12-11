package usagehistory

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

func failureCategory(status int) string {
	switch status {
	case 401, 403:
		return "auth"
	case 429:
		return "limit"
	case 408, 504:
		return "timeout"
	}
	if status >= 500 {
		return "upstream"
	}
	if status >= 400 {
		return "request"
	}
	return "other"
}

type group struct{ date, model, ip, platform string }
type groups map[group]*ModelUsage
type cachedDay struct {
	info    os.FileInfo
	zone    string
	catalog *catalog
	totals  groups
	skipped int64
}

func (m *ModelUsage) add(r journalRecord, c *catalog) {
	m.Requests++
	if r.Failed {
		m.Failed++
		reason := r.Failure
		if reason == "" {
			reason = "unknown"
		}
		if m.Failures == nil {
			m.Failures = make(map[string]int64)
		}
		m.Failures[reason]++
	} else {
		if r.TTFT > 0 {
			m.firstTokenNS += float64(r.TTFT)
			m.TTFTSamples++
		}
		if r.GenerationNS > 0 && r.Tokens.Output.TotalTokens > 1 {
			m.generation.add(r)
		}
	}
	tokens := r.Tokens
	m.InputTokens += tokens.Input.TotalTokens
	m.OutputTokens += tokens.Output.TotalTokens
	m.CacheReadTokens += tokens.Input.CacheReadTokens
	m.CacheWriteTokens += tokens.Input.CacheWriteTokens
	m.ReasoningTokens += tokens.Output.ReasoningTokens
	m.UnclassifiedTokens += tokens.UnclassifiedTokens
	m.TotalTokens += tokens.TotalTokens
	cost, saved, known := c.estimate(r)
	if known {
		m.EstimatedCostUSD += cost
		m.CacheSavings += saved
	} else if tokens.TotalTokens > 0 {
		m.UnpricedRequests++
	}
	if tokens.TotalTokens == 0 {
		m.EmptyRequests++
	}
}

func (m *ModelUsage) merge(other *ModelUsage) {
	m.Requests += other.Requests
	m.Failed += other.Failed
	m.InputTokens += other.InputTokens
	m.OutputTokens += other.OutputTokens
	m.CacheReadTokens += other.CacheReadTokens
	m.CacheWriteTokens += other.CacheWriteTokens
	m.ReasoningTokens += other.ReasoningTokens
	m.UnclassifiedTokens += other.UnclassifiedTokens
	m.TotalTokens += other.TotalTokens
	m.EstimatedCostUSD += other.EstimatedCostUSD
	m.CacheSavings += other.CacheSavings
	m.UnpricedRequests += other.UnpricedRequests
	m.EmptyRequests += other.EmptyRequests
	m.firstTokenNS += other.firstTokenNS
	m.TTFTSamples += other.TTFTSamples
	m.generation.merge(other.generation)
	if len(other.Failures) > 0 {
		if m.Failures == nil {
			m.Failures = make(map[string]int64)
		}
		for reason, n := range other.Failures {
			m.Failures[reason] += n
		}
	}
}

func (m *ModelUsage) finish() ModelUsage {
	out := *m
	out.TPSPoint = m.generation.point()
	if m.TTFTSamples > 0 {
		out.TTFTMillis = m.firstTokenNS / float64(time.Millisecond) / float64(m.TTFTSamples)
	}
	return out
}

func midnight(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

// One bounded cache entry per UTC file. Full local-day queries can share aggregates
// across IP filters and date ranges; partial days are filtered before aggregation.
func (s *Store) day(ctx context.Context, date string, from, to time.Time, c *catalog) (cachedDay, error) {
	file, info, err := s.openDay(date)
	if err != nil {
		return cachedDay{}, err
	}
	defer file.Close()
	loc := from.Location()
	start, _ := time.Parse(time.DateOnly, date)
	full := (midnight(from) || !from.After(start)) && (midnight(to.In(loc)) || !to.Before(start.AddDate(0, 0, 1)))
	zone := loc.String()
	if full && zone != "" {
		s.cacheMu.Lock()
		hit, ok := s.cache[date]
		s.cacheMu.Unlock()
		if ok && hit.catalog == c && hit.zone == zone && sameFile(hit.info, info) {
			return hit, nil
		}
	}
	result := cachedDay{info: info, zone: zone, catalog: c, totals: make(groups)}
	result.skipped, err = scanDay(ctx, file, info.Size(), func(r journalRecord) {
		if !full && (r.Timestamp.Before(from) || !r.Timestamp.Before(to)) {
			return
		}
		key := group{r.Timestamp.In(loc).Format(time.DateOnly), r.Model, NormalizeClientIP(r.ClientIP), r.Platform}
		if result.totals[key] == nil {
			result.totals[key] = &ModelUsage{}
		}
		result.totals[key].add(r, c)
	})
	if err == nil && full && zone != "" {
		s.cacheMu.Lock()
		if len(s.cache) >= 400 {
			delete(s.cache, oldestDate(s.cache))
		}
		s.cache[date] = result
		s.cacheMu.Unlock()
	}
	return result, err
}

func oldestDate(entries map[string]cachedDay) string {
	var oldest string
	for key := range entries {
		if oldest == "" || key < oldest {
			oldest = key
		}
	}
	return oldest
}

func (s *Store) Query(ctx context.Context, from, to time.Time, clientIP string) (Summary, error) {
	result := Summary{From: from, To: to, Models: []ModelUsage{}, Devices: []ModelUsage{}, Days: []ModelUsage{}, ClientIPs: []string{}, PricingDate: PricingDate}
	if clientIP != "" {
		clientIP = NormalizeClientIP(clientIP)
		if clientIP == "" {
			return result, errors.New("invalid client IP")
		}
	}
	if !from.Before(to) || to.Sub(from) > 366*24*time.Hour {
		return result, errors.New("invalid usage range")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if s.writeFailed.Load() {
		return result, errors.New("usage history write failed")
	}
	cfg, err := s.loadSettings()
	if err != nil {
		return result, err
	}
	result.PricingDate = cfg.catalog.date
	files, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if current.Load() == s {
		s.maintain(cfg, time.Now())
	}
	models := map[string]*ModelUsage{}
	devices := map[[2]string]*ModelUsage{}
	days := map[string]*ModelUsage{}
	ips := map[string]bool{}
	loc := from.Location()
	for d := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		date := d.Format(time.DateOnly)
		days[date] = &ModelUsage{Day: date}
	}
	var previous string
	for _, entry := range files {
		name := strings.TrimSuffix(entry.Name(), ".gz")
		if entry.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		date := strings.TrimSuffix(name, ".jsonl")
		if previous == date {
			continue
		}
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			continue
		}
		previous = date
		if result.HistoryStart == "" {
			result.HistoryStart = date
		}
		if !day.Before(to) || !day.AddDate(0, 0, 1).After(from) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		page, err := s.day(ctx, date, from, to, cfg.catalog)
		if err != nil {
			return result, err
		}
		result.Skipped += page.skipped
		for key, m := range page.totals {
			if days[key.date] == nil {
				continue
			}
			if key.ip != "" {
				ips[key.ip] = true
			}
			if clientIP != "" && key.ip != clientIP {
				continue
			}
			if models[key.model] == nil {
				models[key.model] = &ModelUsage{Model: key.model}
			}
			models[key.model].merge(m)
			days[key.date].merge(m)
			device := cfg.device(key.ip, key.platform)
			id := [2]string{key.ip, device}
			if devices[id] == nil {
				devices[id] = &ModelUsage{ClientIP: key.ip, Device: device}
			}
			devices[id].merge(m)
		}
	}
	for ip := range ips {
		result.ClientIPs = append(result.ClientIPs, ip)
	}
	sort.Strings(result.ClientIPs)
	for _, m := range models {
		result.Models = append(result.Models, m.finish())
	}
	for _, m := range devices {
		result.Devices = append(result.Devices, m.finish())
	}
	for _, m := range days {
		result.Days = append(result.Days, m.finish())
	}
	sort.Slice(result.Days, func(i, j int) bool { return result.Days[i].Day < result.Days[j].Day })
	sort.Slice(result.Models, func(i, j int) bool {
		a, b := result.Models[i], result.Models[j]
		if a.TotalTokens != b.TotalTokens {
			return a.TotalTokens > b.TotalTokens
		}
		return a.Model < b.Model
	})
	sort.Slice(result.Devices, func(i, j int) bool {
		a, b := result.Devices[i], result.Devices[j]
		if a.TotalTokens != b.TotalTokens {
			return a.TotalTokens > b.TotalTokens
		}
		if a.Device != b.Device {
			return a.Device < b.Device
		}
		return a.ClientIP < b.ClientIP
	})
	return result, nil
}
