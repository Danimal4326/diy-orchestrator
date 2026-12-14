package web

import (
	"fmt"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

type usageView struct {
	Label     string
	Class     string
	Current   string
	Available bool
	Line      string
	Area      string
	Gaps      []sparkGap
	GapLabel  string
}

func (s *Server) buildUsage(project store.ProjectView) []usageView {
	latest := latestMetrics(project)
	for _, key := range []string{"mem.total_bytes", "mem.total.bytes", "disk.total_bytes", "disk.total.bytes", "storage.total_bytes"} {
		if _, ok := latest[key]; ok {
			continue
		}
		for i := len(project.History) - 1; i >= 0; i-- {
			if value, ok := project.History[i][key]; ok {
				latest[key] = value
				break
			}
		}
	}
	for key, value := range project.Baseline {
		if _, ok := latest[key]; !ok {
			latest[key] = value
		}
	}
	cpu := keySeries(project.History, project.HistoryTimes, "cpu.percent")
	ramTotal := project.Baseline["mem.total_bytes"]
	if ramTotal == 0 {
		ramTotal = latest["mem.total_bytes"]
	}
	ramLegacyTotal := project.Baseline["mem.total.bytes"]
	if ramLegacyTotal == 0 {
		ramLegacyTotal = latest["mem.total.bytes"]
	}
	ram := ratioSeries(project.History, project.HistoryTimes, "mem.percent", "mem.used_bytes", "mem.total_bytes", ramTotal)
	if len(ram) == 0 {
		ram = ratioSeries(project.History, project.HistoryTimes, "mem.percent", "mem.used.bytes", "mem.total.bytes", ramLegacyTotal)
	}
	diskTotal := project.Baseline["disk.total_bytes"]
	if diskTotal == 0 {
		diskTotal = latest["disk.total_bytes"]
	}
	diskLegacyTotal := project.Baseline["disk.total.bytes"]
	if diskLegacyTotal == 0 {
		diskLegacyTotal = latest["disk.total.bytes"]
	}
	storageTotal := project.Baseline["storage.total_bytes"]
	if storageTotal == 0 {
		storageTotal = latest["storage.total_bytes"]
	}
	disk := diskSeries(project.History, project.HistoryTimes, diskTotal, diskLegacyTotal, storageTotal)

	return []usageView{
		makeUsage("CPU", "cpu", cpu, func() (float64, bool) {
			v, ok := latest["cpu.percent"]
			return v, ok
		}),
		makeUsage("RAM", "ram", ram, func() (float64, bool) {
			if v, ok := percentOf(latest, "mem.percent", "mem.used_bytes", "mem.total_bytes"); ok {
				return v, true
			}
			return percentOf(latest, "mem.percent", "mem.used.bytes", "mem.total.bytes")
		}),
		makeUsage("DISK", "disk", disk, func() (float64, bool) {
			if v, ok := percentOf(latest, "disk.percent", "disk.used_bytes", "disk.total_bytes"); ok {
				return v, true
			}
			if v, ok := percentOf(latest, "disk.percent", "disk.used.bytes", "disk.total.bytes"); ok {
				return v, true
			}
			return percentOf(latest, "storage.percent", "storage.used_bytes", "storage.total_bytes")
		}),
	}
}

func makeUsage(label, class string, points []seriesPoint, current func() (float64, bool)) usageView {
	v := usageView{Label: label, Class: class, Available: len(points) > 0}
	if value, ok := current(); ok {
		v.Current = fmt.Sprintf("%.0f%%", value)
	} else {
		v.Current = "n/a"
	}
	v.Line, v.Area, v.Gaps, v.GapLabel = spark(points)
	return v
}

func latestMetrics(project store.ProjectView) map[string]float64 {
	out := make(map[string]float64)
	if project.Report == nil {
		return out
	}
	for _, metric := range project.Report.Metrics {
		if v, ok := info.Number(metric.Value); ok {
			out[metric.Key] = v
		}
	}
	return out
}

func keySeries(history []map[string]float64, times []time.Time, key string) []seriesPoint {
	out := make([]seriesPoint, 0, len(history))
	for i, sample := range history {
		v, ok := sample[key]
		if !ok {
			continue
		}
		var at time.Time
		if i < len(times) {
			at = times[i]
		}
		out = append(out, seriesPoint{At: at, Value: v})
	}
	return out
}

func ratioSeries(history []map[string]float64, times []time.Time, direct, used, total string, fallbackTotal float64) []seriesPoint {
	out := make([]seriesPoint, 0, len(history))
	lastTotal, haveTotal := fallbackTotal, fallbackTotal > 0
	for i, sample := range history {
		if t, okT := sample[total]; okT && t > 0 {
			lastTotal, haveTotal = t, true
		}
		var value float64
		if v, ok := sample[direct]; ok {
			value = v
		} else if u, okU := sample[used]; okU {
			if !haveTotal {
				continue
			}
			value = u / lastTotal * 100
		} else {
			continue
		}
		var at time.Time
		if i < len(times) {
			at = times[i]
		}
		out = append(out, seriesPoint{At: at, Value: value})
	}
	return out
}

func diskSeries(history []map[string]float64, times []time.Time, fallbackDisk, fallbackLegacy, fallbackStorage float64) []seriesPoint {
	if out := ratioSeries(history, times, "disk.percent", "disk.used_bytes", "disk.total_bytes", fallbackDisk); len(out) > 0 {
		return out
	}
	if out := ratioSeries(history, times, "disk.percent", "disk.used.bytes", "disk.total.bytes", fallbackLegacy); len(out) > 0 {
		return out
	}
	return ratioSeries(history, times, "storage.percent", "storage.used_bytes", "storage.total_bytes", fallbackStorage)
}

func percentOf(m map[string]float64, direct, used, total string) (float64, bool) {
	if v, ok := m[direct]; ok {
		return v, true
	}
	u, okU := m[used]
	t, okT := m[total]
	if okU && okT && t > 0 {
		return u / t * 100, true
	}
	return 0, false
}
