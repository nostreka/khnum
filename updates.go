package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

type updateCheck struct {
	Name       string     `json:"name"`
	ObservedAt *time.Time `json:"observedAt"`
	Gap        string     `json:"gap"`
}

type updateItem struct {
	Component string `json:"component"`
	Installed string `json:"installed"`
	Candidate string `json:"candidate"`
}

type hostScan struct {
	Host           string        `json:"host"`
	Checks         []updateCheck `json:"checks"`
	Updates        []updateItem  `json:"updates"`
	RebootRequired *bool         `json:"rebootRequired"`
}

type updateReport struct {
	StaleAfterHours int        `json:"staleAfterHours"`
	ChecksPaused    *bool      `json:"checksPaused"`
	Hosts           []hostScan `json:"hosts"`
}

type UpdateView struct {
	hostScan
	Unknown   bool       `json:"unknown"`
	Paused    bool       `json:"paused"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// A failed poll invalidates the last snapshot immediately. No history or actions.
type updateCache struct {
	mu       sync.RWMutex
	report   updateReport
	received time.Time
}

func (c *updateCache) poll(ctx context.Context, feed *FeedSpec) {
	ticker := time.NewTicker(feed.intervalDur)
	defer ticker.Stop()
	for {
		data, _ := feed.fetch(ctx)
		c.record(data, time.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *updateCache) record(data []byte, now time.Time) {
	var report updateReport
	if json.Unmarshal(data, &report) != nil || report.ChecksPaused == nil || report.StaleAfterHours <= 0 || report.StaleAfterHours > int((1<<63-1)/time.Hour) {
		report = updateReport{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.report, c.received = report, now
}

func (c *updateCache) apply(cfg *PanelConfig, resources []ResourceView, now time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i, r := range resources {
		host := cfg.resources[r.ID].UpdateHost
		if host == "" {
			continue
		}
		v := &UpdateView{Unknown: true}
		resources[i].Updates = v
		if c.report.ChecksPaused == nil || now.Before(c.received) || now.Sub(c.received) >= cfg.Updates.unknownAfter() {
			continue
		}
		for _, scan := range c.report.Hosts {
			if scan.Host != host {
				continue
			}
			if v.Host != "" {
				*v = UpdateView{Unknown: true}
				break
			}
			*v = c.report.view(scan, now)
		}
	}
}

func (report updateReport) view(scan hostScan, now time.Time) UpdateView {
	v := UpdateView{hostScan: scan, Paused: *report.ChecksPaused}
	v.Unknown = v.Paused || len(scan.Checks) == 0 || scan.Updates == nil
	v.Checks = append([]updateCheck(nil), scan.Checks...)
	for j, ch := range v.Checks {
		at := ch.ObservedAt
		if ch.Name == "" || at == nil || at.After(now) {
			if ch.Gap == "" {
				v.Checks[j].Gap = "missing"
			}
		} else {
			if ch.Gap == "" && now.Sub(*at) >= time.Duration(report.StaleAfterHours)*time.Hour {
				v.Checks[j].Gap = "stale"
			}
			if v.CheckedAt == nil || at.After(*v.CheckedAt) {
				v.CheckedAt = at
			}
		}
		if v.Checks[j].Gap != "" {
			v.Unknown = true
		}
	}
	if v.Unknown && v.RebootRequired != nil && !*v.RebootRequired {
		v.RebootRequired = nil
	}
	return v
}
