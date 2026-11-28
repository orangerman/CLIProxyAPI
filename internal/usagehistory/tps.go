package usagehistory

import (
	"context"
	"errors"
	"time"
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

type tpsBucket struct {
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
		*bucket = tpsBucket{second: second}
	}
	bucket.total.add(record)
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
	if s.writeFailed.Load() {
		return TPSPoint{}, errors.New("usage history write failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var total tpsTotal
	end := now.Unix()
	for _, bucket := range s.liveTPS {
		if bucket.second <= end-liveWindowSeconds || bucket.second > end {
			continue
		}
		total.tokens += bucket.total.tokens
		total.seconds += bucket.total.seconds
		total.samples += bucket.total.samples
	}
	return total.point(), nil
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
	totals := make(map[string]tpsTotal, tpsHistoryDays)
	_, err := s.readRange(ctx, from, now, func(record journalRecord) {
		if record.GenerationNS <= 0 || record.Failed || record.Tokens.Output.TotalTokens <= 1 {
			return
		}
		date := record.Timestamp.In(location).Format(time.DateOnly)
		total := totals[date]
		total.add(record)
		totals[date] = total
	})
	if err != nil {
		return nil, err
	}
	days := make([]TPSDay, 0, tpsHistoryDays)
	for i := 0; i < tpsHistoryDays; i++ {
		date := from.AddDate(0, 0, i).Format(time.DateOnly)
		days = append(days, TPSDay{Date: date, TPSPoint: totals[date].point()})
	}
	return days, nil
}
