package service

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"srv/internal/format"
	"srv/internal/vmrunner"
)

const poolInterval = 30 * time.Second

// Only the sampler talks to the runner. Never use this cache for admission.
type poolMonitor struct {
	sync.Mutex
	measured  time.Time
	failed    bool
	resources map[string]poolResource
}

type poolStatus struct {
	Up        bool           `json:"up"`
	Resources []poolResource `json:"resources"`
}

type poolResource struct {
	Aliases  []string `json:"aliases"`
	Resource string   `json:"resource"`
	Age      *int64   `json:"age_seconds,omitempty"`
	Level    int      `json:"level"`
	Reason   string   `json:"reason,omitempty"`
	Used     *float64 `json:"used_percent,omitempty"`
	*poolBytes
	identity    string
	last, epoch time.Time
	pressure    [4]bool
	clearing    [4]time.Time // independent recovery window per threshold
}

type poolBytes struct {
	Size        int64 `json:"size_bytes,omitempty"`
	Free        int64 `json:"free_bytes"`
	Promised    int64 `json:"promised_bytes"`
	Reserve     int64 `json:"reserve_bytes,omitempty"`
	Allocatable int64 `json:"allocatable_bytes"`
}

// Keep pressure across outages, but never publish stale capacity or count
// missing measurements toward the recovery window.
func (p poolResource) unavailable(reason string) poolResource {
	return poolResource{Aliases: p.Aliases, Resource: p.Resource, Level: 5, Reason: reason,
		identity: p.identity, last: p.last, pressure: p.pressure}
}

func (m *poolMonitor) update(r vmrunner.PoolReport, err error, now time.Time) {
	m.Lock()
	defer m.Unlock()
	if err != nil || r.Measured.After(now) || now.Sub(r.Measured) >= 2*poolInterval {
		m.failed = true
		return
	}
	aliases := make(map[string][]string)
	for _, name := range slices.Sorted(maps.Keys(r.Aliases)) {
		target := r.Aliases[name]
		aliases[target] = append(aliases[target], name)
	}
	next := make(map[string]poolResource)
	for target, names := range aliases {
		vg, _, thin := strings.Cut(target, "/")
		g, o := r.Groups[vg], r.Pools[target]
		prefix := names[0] + "/"
		resources := []string{"vg"}
		var unsafe string
		if thin {
			resources = []string{"data", "metadata"}
			if t := o.Thin; o.Error != "" && t != nil && t.UUID != "" {
				unsafe = t.UnsafeReason()
			}
		} else if o.SnapshotUsedPercent != nil || o.Error != "" && m.resources[prefix+"snapshot"].Resource != "" {
			resources = append(resources, "snapshot")
		}
		for _, resource := range resources {
			key := prefix + resource
			old := m.resources[key]
			if o.Error != "" {
				p := old.unavailable("measurement unavailable")
				p.Aliases, p.Resource = names, resource
				if strings.HasPrefix(o.Error, vmrunner.PoolReviewRequired) {
					p.Level, p.Reason = 4, vmrunner.PoolReviewRequired
				}
				if unsafe != "" {
					p.Level, p.Reason = 4, unsafe
				}
				next[key] = p
				continue
			}
			p := poolResource{Aliases: names, Resource: resource, identity: g.UUID, last: r.Measured, epoch: r.Measured}
			left, unit := o.Budget.VGLeft, o.Unit
			switch resource {
			case "snapshot":
				p.Used = o.SnapshotUsedPercent
			case "vg":
				p.Used = new(100 * float64(g.TotalExtents-g.FreeExtents) / float64(g.TotalExtents))
				p.poolBytes = &poolBytes{Size: g.TotalExtents * g.Extent, Free: g.FreeExtents * g.Extent, Reserve: o.MinVG}
			case "data", "metadata":
				t := o.Thin
				p.identity += "/" + t.UUID + "/" + t.MetadataUUID
				space, reserve := t.Data, o.MinData
				left = o.Budget.DataLeft
				if resource == "metadata" {
					space, reserve, left, unit = t.Metadata, o.MinMetadata, o.Budget.MetadataLeft, 1
				}
				p.Used = &space.UsedPercent
				p.poolBytes = &poolBytes{Size: space.Bytes, Free: space.FreeBytes, Reserve: reserve}
			}
			sameSize := p.poolBytes == nil || old.poolBytes != nil && old.Size == p.Size && old.Reserve == p.Reserve
			if old.identity != p.identity {
				old = poolResource{}
			} else if m.failed || old.epoch.IsZero() || !sameSize || !p.last.After(old.last) || p.last.Sub(old.last) >= 2*poolInterval {
				old.clearing = [4]time.Time{}
			} else {
				p.epoch = old.epoch
			}
			p.assess(old, left, unit)
			next[key] = p
		}
	}
	m.resources, m.measured, m.failed = next, r.Measured, false
}

func (p *poolResource) assess(old poolResource, left, unit int64) {
	// Left already includes pending writers and the complete rewrite projection.
	used := *p.Used
	projected := used
	if p.poolBytes != nil {
		p.Promised = p.Free - left
		if left > p.Reserve {
			p.Allocatable = (left - p.Reserve) / unit * unit
		}
		if p.Promised > 0 {
			projected = max(projected, 100-100*float64(left)/float64(p.Size))
		}
	}
	// A drop from 91% to 84% can clear stop, but not critical. Start each
	// clock independently so a later drop to 67% gets its own five minutes.
	check := func(level int, triggered, recovered bool, reason string) {
		if !triggered && !old.pressure[level] {
			return
		}
		if !triggered && recovered {
			start := old.clearing[level]
			if start.IsZero() {
				start = p.last
			}
			if p.last.Sub(start) >= 5*time.Minute {
				return
			}
			p.clearing[level] = start
		}
		if !triggered {
			reason = "awaiting stable recovery"
		}
		p.Level, p.pressure[level], p.Reason = level, true, reason
	}
	check(1, used >= 70, used <= 67, "usage >= 70%")
	check(2, used >= 85, used <= 82, "usage >= 85%")
	short := p.poolBytes != nil && left < p.Reserve
	margin := p.poolBytes == nil || float64(left)-float64(p.Reserve) >= 0.03*float64(p.Size)
	reason := "usage >= 90%"
	if short {
		reason = "reserve shortfall"
	} else if used < 90 {
		reason = "projected usage >= 90%"
	}
	check(3, short || projected >= 90, margin && projected <= 87, reason)
}

func (m *poolMonitor) status(now time.Time) *poolStatus {
	m.Lock()
	defer m.Unlock()
	up := !m.failed && !m.measured.IsZero() && !m.measured.After(now) && now.Sub(m.measured) < 2*poolInterval
	s := &poolStatus{Up: up}
	for _, key := range slices.Sorted(maps.Keys(m.resources)) {
		p := m.resources[key]
		if !up {
			p = p.unavailable("report unavailable")
			if now.Sub(m.measured) >= 2*poolInterval {
				p.Reason = "stale report"
			}
		}
		if !p.last.IsZero() {
			p.Age = new(max(0, int64(now.Sub(p.last).Seconds())))
		}
		s.Resources = append(s.Resources, p)
	}
	return s
}

func (m *poolMonitor) collect(out metricFamilies, now time.Time) {
	s := m.status(now)
	out.add("pool_report_up", "", s.Up)
	out.add("pool_expected_resources", "", len(s.Resources))
	for _, p := range s.Resources {
		labels := fmt.Sprintf(`pool="%s",resource="%s"`, metricEscape.Replace(p.Aliases[0]), p.Resource)
		out.add("pool_level", labels, p.Level)
		if !p.last.IsZero() {
			out.add("pool_last_success_timestamp_seconds", labels, p.last.Unix())
		}
		out.add("pool_up", labels, p.Used != nil)
		if p.Used == nil {
			continue
		}
		out.add("pool_epoch_timestamp_seconds", labels, p.epoch.Unix())
		out.add("pool_used_percent", labels, *p.Used)
		if p.Resource == "snapshot" {
			continue
		}
		out.add("pool_size_bytes", labels, p.Size)
		out.add("pool_free_bytes", labels, p.Free)
		out.add("pool_promised_bytes", labels, p.Promised)
		out.add("pool_allocatable_bytes", labels, p.Allocatable)
		if p.Reserve > 0 {
			out.add("pool_reserve_bytes", labels, p.Reserve)
		}
	}
}

func (s *poolStatus) rows() [][2]string {
	var rows [][2]string
	if !s.Up {
		rows = append(rows, [2]string{"LVM", "Pool report unavailable"})
	}
	for _, p := range s.Resources {
		age := "never"
		if p.Age != nil {
			age = fmt.Sprintf("%ds ago", *p.Age)
		}
		rows = append(rows, [2]string{"LVM " + strings.ToUpper(p.Resource), strings.Join(p.Aliases, ", ")})
		state := [...]string{"ok", "warning", "critical", "stop (advisory)", "unsafe", "unknown"}[p.Level]
		rows = append(rows, [2]string{"", state + ", " + age})
		if p.Reason != "" {
			rows = append(rows, [2]string{"", p.Reason})
		}
		if p.Used == nil {
			continue
		}
		text := fmt.Sprintf("%.2f%% used", *p.Used)
		if p.Resource != "snapshot" {
			text += ", " + format.BinarySize(p.Allocatable) + " allocatable"
			if p.Reserve == 0 {
				rows = append(rows, [2]string{"", "Minimum reserve not configured"})
			}
		}
		rows = append(rows, [2]string{"", text})
	}
	return rows
}
