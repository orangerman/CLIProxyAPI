package usagehistory

import (
	"context"
	"errors"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	liveWindowSeconds = 60
	tpsHistoryDays    = 7
)

type TPSPoint struct {
	TPS     *float64 `json:"tps"`
	Samples int64    `json:"samples"`
}

type TPSDay struct {
	Date string `json:"date"`
	TPSPoint
}

func hasToolUsage(detail coreusage.Detail) bool {
	if detail.WebSearchRequests != nil && *detail.WebSearchRequests > 0 {
		return true
	}
	tools := detail.ToolUsageDetails
	if tools == nil {
		return false
	}
	for _, calls := range []*int64{
		tools.ToolCallsRequested, tools.ToolCallsExecuted, tools.NumServerSideToolsUsed,
		tools.WebSearchCalls, tools.WebFetchCalls, tools.XSearchCalls, tools.CodeExecutionCalls,
		tools.FileSearchCalls, tools.MCPCalls, tools.DocumentSearchCalls, tools.ImageGenerationCalls,
	} {
		if calls != nil && *calls > 0 {
			return true
		}
	}
	return false
}

type tpsTotal struct {
	tokens  int64
	seconds float64
	samples int64
}

func (t *tpsTotal) add(record journalRecord) {
	// The first token is already available at the start of the measured interval.
	t.tokens += record.Tokens.Output.TotalTokens - 1
	t.seconds += record.GenerationNS.Seconds()
	t.samples++
}

func (t tpsTotal) point() TPSPoint {
	if t.samples == 0 {
		return TPSPoint{}
	}
	rate := float64(t.tokens) / t.seconds
	return TPSPoint{TPS: &rate, Samples: t.samples}
}

func (t *tpsTotal) merge(other tpsTotal) {
	t.samples += other.samples
	t.tokens += other.tokens
	t.seconds += other.seconds
}

type tpsBucket struct {
	models map[string]tpsTotal
	second int64
	total  tpsTotal
}

// addLiveTPS runs under the append lock, after the sample has been persisted.
func (s *Store) addLiveTPS(completedAt time.Time, record journalRecord) {
	second := completedAt.Unix()
	if second <= 0 {
		return
	}
	bucket := &s.liveTPS[second%liveWindowSeconds]
	if bucket.second > second {
		return
	}
	if bucket.second != second {
		*bucket = tpsBucket{second: second, models: map[string]tpsTotal{}}
	}
	bucket.total.add(record)
	model := bucket.models[record.Model]
	model.add(record)
	bucket.models[record.Model] = model
}

// LiveTPS reports the current second and the preceding 59 seconds by completion time.
func LiveTPS(now time.Time) (TPSPoint, error) {
	store := current.Load()
	if store == nil {
		return TPSPoint{}, errors.New("usage history storage unavailable")
	}
	return store.queryLiveTPS(now)
}

func (s *Store) queryLiveTPS(now time.Time) (TPSPoint, error) {
	point, _, err := s.liveByModel(now)
	return point, err
}

func LiveByModel(now time.Time) (TPSPoint, map[string]TPSPoint, error) {
	store := current.Load()
	if store == nil {
		return TPSPoint{}, nil, errors.New("usage history storage unavailable")
	}
	return store.liveByModel(now)
}

func (s *Store) liveByModel(now time.Time) (TPSPoint, map[string]TPSPoint, error) {
	if s.writeFailed.Load() {
		return TPSPoint{}, nil, errors.New("usage history write failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var total tpsTotal
	models := map[string]tpsTotal{}
	end := now.Unix()
	for _, bucket := range s.liveTPS {
		if bucket.second <= end-liveWindowSeconds || bucket.second > end {
			continue
		}
		total.merge(bucket.total)
		for name, value := range bucket.models {
			model := models[name]
			model.merge(value)
			models[name] = model
		}
	}
	points := map[string]TPSPoint{}
	for name, m := range models {
		points[name] = m.point()
	}
	return total.point(), points, nil
}

// DailyTPS groups the journal by request start date, like the usage summary.
func DailyTPS(ctx context.Context, now time.Time) ([]TPSDay, error) {
	store := current.Load()
	if store == nil {
		return nil, errors.New("usage history storage unavailable")
	}
	return store.queryDailyTPS(ctx, now)
}

func (s *Store) queryDailyTPS(ctx context.Context, now time.Time) ([]TPSDay, error) {
	year, month, day := now.Date()
	location := now.Location()
	today := time.Date(year, month, day, 0, 0, 0, 0, location)
	from := today.AddDate(0, 0, 1-tpsHistoryDays)
	summary, err := s.Query(ctx, from, now, "")
	if err != nil {
		return nil, err
	}
	days := make([]TPSDay, tpsHistoryDays)
	for i := range days {
		days[i].Date = from.AddDate(0, 0, i).Format(time.DateOnly)
		if i < len(summary.Days) {
			days[i].TPSPoint = summary.Days[i].TPSPoint
		}
	}
	return days, nil
}
