package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func TestRatioSeriesCarriesChangeOnlyTotal(t *testing.T) {
	times := make([]time.Time, 125)
	history := make([]map[string]float64, 125)
	for i := range history {
		times[i] = time.Unix(int64(i), 0).UTC()
		history[i] = map[string]float64{"mem.used_bytes": 4 << 30}
		if i == 0 {
			history[i]["mem.total_bytes"] = 8 << 30
		}
	}
	points := ratioSeries(history, times, "mem.percent", "mem.used_bytes", "mem.total_bytes", 8<<30)
	if len(points) != len(history) {
		t.Fatalf("RAM points = %d, want %d", len(points), len(history))
	}
	if points[0].Value != 50 {
		t.Fatalf("first RAM point = %v, want 50", points[0].Value)
	}
}

func TestDiskSeriesUsesDottedFallback(t *testing.T) {
	times := []time.Time{time.Unix(0, 0), time.Unix(1, 0)}
	history := []map[string]float64{
		{"disk.used.bytes": 100 << 30},
		{"disk.used.bytes": 100 << 30},
	}
	points := diskSeries(history, times, 0, 200<<30, 0)
	if len(points) != 2 {
		t.Fatalf("dotted disk points = %d, want 2", len(points))
	}
	if points[0].Value != 50 {
		t.Fatalf("dotted disk value = %v, want 50", points[0].Value)
	}
}

func TestRatioSeriesUsesTotalOnlySample(t *testing.T) {
	times := []time.Time{time.Unix(0, 0), time.Unix(1, 0)}
	history := []map[string]float64{
		{"mem.total_bytes": 8 << 30},
		{"mem.used_bytes": 2 << 30},
	}
	points := ratioSeries(history, times, "mem.percent", "mem.used_bytes", "mem.total_bytes", 0)
	if len(points) != 1 || points[0].Value != 25 {
		t.Fatalf("points = %+v, want one 25%% point", points)
	}
}

func TestUsageCurrentUsesHistoryTotal(t *testing.T) {
	project := store.ProjectView{
		History: []map[string]float64{
			{"mem.used_bytes": 4 << 30},
			{"mem.used_bytes": 4 << 30, "mem.total_bytes": 16 << 30, "disk.used_bytes": 100 << 30, "disk.total_bytes": 200 << 30},
		},
		HistoryTimes: []time.Time{time.Unix(0, 0), time.Unix(1, 0)},
		Report: &info.DeviceInfo{Metrics: []info.Metric{
			{Key: "mem.used_bytes", Unit: "bytes", Value: 4 << 30},
			{Key: "disk.used_bytes", Unit: "bytes", Value: 100 << 30},
		}},
	}
	got := map[string]string{}
	for _, view := range (&Server{}).buildUsage(project) {
		got[view.Label] = view.Current
	}
	if got["RAM"] != "25%" {
		t.Fatalf("RAM current = %q, want 25%%", got["RAM"])
	}
	if got["DISK"] != "50%" {
		t.Fatalf("DISK current = %q, want 50%%", got["DISK"])
	}
}

func TestUsageCurrentUsesBaseline(t *testing.T) {
	project := store.ProjectView{
		History:      []map[string]float64{{"mem.used_bytes": 4 << 30}},
		HistoryTimes: []time.Time{time.Unix(0, 0)},
		Baseline:     map[string]float64{"mem.total_bytes": 8 << 30},
		Report: &info.DeviceInfo{Metrics: []info.Metric{
			{Key: "mem.used_bytes", Unit: "bytes", Value: 4 << 30},
		}},
	}
	for _, view := range (&Server{}).buildUsage(project) {
		if view.Label == "RAM" {
			if view.Current != "50%" {
				t.Fatalf("RAM current = %q, want 50%%", view.Current)
			}
			return
		}
	}
	t.Fatal("RAM usage not found")
}

func TestHostUsageShowsMemoryDiskAndLoad(t *testing.T) {
	now := time.Now().UTC()
	cases := map[string]func() []info.Metric{
		"canonical keys": func() []info.Metric {
			return []info.Metric{
				{Key: "cpu.percent", Unit: "percent", Value: 12.0},
				{Key: "mem.used_bytes", Unit: "bytes", Value: 4 << 30},
				{Key: "mem.total_bytes", Unit: "bytes", Value: 8 << 30},
				{Key: "disk.used_bytes", Unit: "bytes", Value: 100 << 30},
				{Key: "disk.total_bytes", Unit: "bytes", Value: 200 << 30},
				{Key: "load.1", Unit: "count", Value: 0.2},
				{Key: "load.5", Unit: "count", Value: 0.25},
				{Key: "load.15", Unit: "count", Value: 0.22},
			}
		},
		"legacy dot keys": func() []info.Metric {
			return []info.Metric{
				{Key: "cpu.percent", Unit: "percent", Value: 12.0},
				{Key: "mem.used.bytes", Unit: "bytes", Value: 4 << 30},
				{Key: "mem.total.bytes", Unit: "bytes", Value: 8 << 30},
				{Key: "disk.used.bytes", Unit: "bytes", Value: 100 << 30},
				{Key: "disk.total.bytes", Unit: "bytes", Value: 200 << 30},
				{Key: "load.1", Unit: "count", Value: 0.2},
				{Key: "load.5", Unit: "count", Value: 0.25},
				{Key: "load.15", Unit: "count", Value: 0.22},
			}
		},
	}
	for name, metrics := range cases {
		t.Run(name, func(t *testing.T) {
			srv, st := testServer(t, 60, now)
			host, _, err := st.CreateProject("host-a", "diy-host", 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.RecordReport(host.ID, host.Keys[0].ID, info.DeviceInfo{
				Schema: info.SchemaV1, CollectedAt: now, Kind: "diy-host",
				Instance: info.Instance{ID: "host-a", Name: "host-a", Health: "ok"},
				Metrics:  metrics(),
			}, now); err != nil {
				t.Fatal(err)
			}

			page := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/hosts/"+host.ID, nil))
			body := page.Body.String()
			for _, want := range []string{">RAM<", ">DISK<", "0.20 / 0.25 / 0.22"} {
				if !strings.Contains(body, want) {
					t.Errorf("host page missing %q", want)
				}
			}
			if strings.Contains(body, "no history yet") {
				t.Error("host usage still reports missing history")
			}

			list := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/hosts", nil)).Body.String()
			for _, want := range []string{"Disk <b>", "Load <b>"} {
				if !strings.Contains(list, want) {
					t.Errorf("host list missing %q", want)
				}
			}
		})
	}
}
