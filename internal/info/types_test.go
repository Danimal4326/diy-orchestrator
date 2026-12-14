package info

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func valid() DeviceInfo {
	return DeviceInfo{
		Schema: SchemaV1,
		Kind:   "diy-key",
		Instance: Instance{
			ID:     "key-1",
			Name:   "Key 1",
			Health: "ok",
		},
		Metrics: []Metric{
			{Key: "cpu.percent", Label: "CPU", Unit: "percent", Value: 12.0},
		},
		States: []State{
			{Key: "adopted", Label: "Adopted", Value: true, Severity: "ok"},
		},
		Entities: []Entity{
			{
				ID:     "queue-1",
				Kind:   "queue",
				Name:   "Queue",
				Health: "ok",
				Metrics: []Metric{
					{Key: "running", Label: "Running", Unit: "count", Value: 1.0},
				},
			},
		},
	}
}

func TestValidateOK(t *testing.T) {
	d := valid()
	d.HostUUID = "machine-1"
	if err := d.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name string
		edit func(*DeviceInfo)
	}{
		{"bad schema", func(d *DeviceInfo) { d.Schema = "diy.info/v2" }},
		{"empty kind", func(d *DeviceInfo) { d.Kind = "" }},
		{"host uuid whitespace", func(d *DeviceInfo) { d.HostUUID = " machine-1" }},
		{"host uuid control", func(d *DeviceInfo) { d.HostUUID = "machine\n1" }},
		{"host uuid long", func(d *DeviceInfo) { d.HostUUID = strings.Repeat("a", 129) }},
		{"empty instance id", func(d *DeviceInfo) { d.Instance.ID = "" }},
		{"bad health", func(d *DeviceInfo) { d.Instance.Health = "fine" }},
		{"bad unit", func(d *DeviceInfo) { d.Metrics[0].Unit = "cubits" }},
		{"bad severity", func(d *DeviceInfo) { d.States[0].Severity = "meh" }},
		{"bad entity health", func(d *DeviceInfo) { d.Entities[0].Health = "fine" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := valid()
			tt.edit(&d)
			if err := d.Validate(); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

func TestNumber(t *testing.T) {
	cases := []struct {
		in   any
		want float64
		ok   bool
	}{
		{12.5, 12.5, true},
		{float32(3), 3, true},
		{7, 7, true},
		{int64(9), 9, true},
		{"nope", 0, false},
		{true, 0, false},
	}
	for _, c := range cases {
		got, ok := Number(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("Number(%v) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestValidateBufferedSamples(t *testing.T) {
	d := valid()
	d.CollectedAt = time.Now().UTC()
	d.Samples = []Sample{{
		CollectedAt: d.CollectedAt.Add(-2 * time.Minute),
		Metrics:     map[string]float64{"cpu.percent": 10},
	}}
	if err := d.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejectsBadBufferedSamples(t *testing.T) {
	cases := map[string]func(*DeviceInfo){
		"empty metrics": func(d *DeviceInfo) {
			d.Samples[0].Metrics = nil
		},
		"future": func(d *DeviceInfo) {
			d.Samples[0].CollectedAt = d.CollectedAt.Add(10 * time.Minute)
		},
		"too old": func(d *DeviceInfo) {
			d.Samples[0].CollectedAt = d.CollectedAt.Add(-8 * 24 * time.Hour)
		},
		"too many": func(d *DeviceInfo) {
			d.Samples = make([]Sample, MaxReportSamples+1)
			for i := range d.Samples {
				d.Samples[i] = Sample{CollectedAt: d.CollectedAt.Add(-time.Duration(i+1) * time.Second),
					Metrics: map[string]float64{"cpu.percent": 1}}
			}
		},
		"empty key": func(d *DeviceInfo) {
			d.Samples[0].Metrics[""] = 1
		},
		"too many metrics": func(d *DeviceInfo) {
			for i := 0; i <= maxSampleMetrics; i++ {
				d.Samples[0].Metrics["m"+strconv.Itoa(i)] = 1
			}
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			d := valid()
			d.CollectedAt = time.Now().UTC()
			d.Samples = []Sample{{
				CollectedAt: d.CollectedAt.Add(-time.Minute),
				Metrics:     map[string]float64{"cpu.percent": 10},
			}}
			edit(&d)
			if err := d.Validate(); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}
