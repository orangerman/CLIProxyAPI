package usagehistory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/html"
)

type unitPrice struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
	Read   float64 `json:"read"`
	Write  float64 `json:"write"`
}
type options struct {
	Devices    map[string]string    `json:"devices"`
	Aliases    map[string]string    `json:"aliases"`
	Prices     map[string]unitPrice `json:"prices"`
	AutoUpdate bool                 `json:"auto_update"`
}
type onlineRates struct {
	Date   string               `json:"date"`
	Prices map[string]unitPrice `json:"prices"`
}
type settings struct {
	options
	catalog       *catalog
	local, online []byte
}

func (s *Store) loadSettings() (*settings, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	local, err := os.ReadFile(filepath.Join(filepath.Dir(s.dir), "usage-dashboard.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	online, err := os.ReadFile(filepath.Join(s.dir, "openai-prices.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.settings != nil && bytes.Equal(local, s.settings.local) && bytes.Equal(online, s.settings.online) {
		return s.settings, nil
	}
	cfg := &settings{local: local, online: online}
	if len(local) > 0 {
		if err = json.Unmarshal(local, &cfg.options); err != nil {
			return nil, fmt.Errorf("usage-dashboard.json: %w", err)
		}
	}
	c := &catalog{rates: maps.Clone(prices), date: PricingDate, aliases: cfg.Aliases}
	var update onlineRates
	if len(online) > 0 && json.Unmarshal(online, &update) == nil && update.Date >= PricingDate {
		if _, dateErr := time.Parse(time.DateOnly, update.Date); dateErr == nil && validRates(update.Prices) {
			c.date = update.Date
			for name, r := range update.Prices {
				c.rates[name] = price{r.Input, r.Output, r.Read, r.Write, 272000, 2, 1.5, "openai"}
			}
		}
	}
	if !validRates(cfg.Prices) {
		return nil, errors.New("invalid usage-dashboard prices")
	}
	for name, r := range cfg.Prices {
		rate := c.rates[name]
		rate.input, rate.output, rate.read, rate.write = r.Input, r.Output, r.Read, r.Write
		c.rates[name] = rate
	}
	cfg.catalog = c
	s.settings = cfg
	return cfg, nil
}

func validRates(rates map[string]unitPrice) bool {
	for name, r := range rates {
		if name == "" || r.Input <= 0 || r.Output <= 0 || r.Read < 0 || r.Write < 0 || r.Read > r.Input || max(r.Input, r.Output, r.Write) > 100000 {
			return false
		}
	}
	return true
}

// Keep no raw user agent in the journal. A platform hint distinguishes clients behind a shared IP.
func clientPlatform(agent string) string {
	a := strings.ToLower(agent)
	switch {
	case strings.Contains(a, "wsl"):
		return "wsl"
	case strings.Contains(a, "windows"):
		return "windows"
	case strings.Contains(a, "linux"):
		return "linux"
	case strings.Contains(a, "darwin"), strings.Contains(a, "mac os"):
		return "mac"
	}
	return ""
}

func (cfg *settings) device(ip, platform string) string {
	if name := cfg.Devices[ip+"/"+platform]; platform != "" && name != "" {
		return name
	}
	if name := cfg.Devices[ip]; name != "" {
		return name
	}
	return ip
}

func (s *Store) maintain(cfg *settings, now time.Time) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if now.Sub(s.lastMaintenance) < 24*time.Hour {
		return
	}
	s.lastMaintenance = now
	go func() {
		if err := s.archiveBefore(now.UTC().AddDate(0, 0, -30)); err != nil {
			log.WithError(err).Warn("Usage archive deferred")
		}
		if cfg.AutoUpdate {
			if err := s.updatePrices(now); err != nil {
				log.WithError(err).Warn("Keeping previous usage prices")
			}
		}
	}()
}

// Only the first standard text table is accepted. Do not mix service tiers or guess changed columns.
func parseStandardRates(reader io.Reader) (map[string]unitPrice, error) {
	doc, err := html.Parse(reader)
	if err != nil {
		return nil, err
	}
	table := doc
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode && n.Data == "table" {
			table = n
			break
		}
	}
	rates := map[string]unitPrice{}
	header := false
	for row := range table.Descendants() {
		if row.Type != html.ElementNode || row.Data != "tr" {
			continue
		}
		var cells []string
		for cell := range row.ChildNodes() {
			if cell.Data != "td" && cell.Data != "th" {
				continue
			}
			var value strings.Builder
			for n := range cell.Descendants() {
				if n.Type == html.TextNode {
					value.WriteString(n.Data)
				}
			}
			cells = append(cells, strings.Join(strings.Fields(value.String()), " "))
		}
		if len(cells) != 6 {
			continue
		}
		if !header {
			header = strings.Join(cells, "|") == "Model|Input|Output|Cached input|30m write|12h write"
			continue
		}
		name := cells[0]
		if !strings.HasPrefix(name, "gpt-") {
			continue
		}
		var amounts [4]float64
		for i, v := range cells[1:5] {
			if !strings.HasPrefix(v, "$") {
				return nil, errors.New("unexpected pricing currency")
			}
			amounts[i], err = strconv.ParseFloat(v[1:], 64)
			if err != nil {
				return nil, err
			}
		}
		if _, dup := rates[name]; dup {
			return nil, errors.New("duplicate pricing tier")
		}
		rates[name] = unitPrice{amounts[0], amounts[1], amounts[2], amounts[3]}
	}
	if !header || len(rates) < 2 || !validRates(rates) {
		return nil, errors.New("unrecognized standard pricing table")
	}
	return rates, nil
}

func (s *Store) updatePrices(now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://developers.openai.com/api/docs/pricing", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pricing HTTP %d", resp.StatusCode)
	}
	rates, err := parseStandardRates(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return err
	}
	payload, err := json.Marshal(onlineRates{Date: now.Format(time.DateOnly), Prices: rates})
	if err != nil {
		return err
	}
	if err = os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.dir, "openai-prices.json"), func(w io.Writer) error { _, err := w.Write(payload); return err })
}
