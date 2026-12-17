package protect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCameras(t *testing.T) {
	var gotKey string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-KEY")
		if r.URL.Path != "/proxy/protect/integration/v1/cameras" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode([]Camera{
			{ID: "c1", Name: "Driveway", MAC: "020000000001", State: "CONNECTED"},
		})
	}))
	defer srv.Close()

	c := Client{Host: srv.URL, APIKey: "test-key", HTTP: srv.Client()}
	cameras, err := c.Cameras(context.Background())
	if err != nil {
		t.Fatalf("Cameras: %v", err)
	}
	if gotKey != "test-key" {
		t.Fatalf("X-API-KEY = %q", gotKey)
	}
	if len(cameras) != 1 || cameras[0].Name != "Driveway" || cameras[0].MAC != "020000000001" {
		t.Fatalf("cameras = %+v", cameras)
	}
}

func TestCamerasRefuseRedirect(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/stolen", http.StatusFound)
	}))
	defer first.Close()

	c := Client{Host: first.URL, APIKey: "test-key", HTTP: first.Client()}
	if _, err := c.Cameras(context.Background()); err == nil {
		t.Fatal("redirect was followed")
	}
	if targetHits != 0 {
		t.Fatalf("redirect target received %d requests", targetHits)
	}
}

func TestCamerasRefuseLoopbackWithDefaultTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := Client{Host: srv.URL, APIKey: "test-key", Insecure: true}
	if _, err := c.Cameras(context.Background()); err == nil {
		t.Fatal("default transport accepted a loopback console address")
	}
}

func TestCameraEndpoint(t *testing.T) {
	cases := map[string]string{
		"192.0.2.10:7442":         "https://192.0.2.10/proxy/protect/integration/v1/cameras",
		"console.example":         "https://console.example/proxy/protect/integration/v1/cameras",
		"https://console.example": "https://console.example/proxy/protect/integration/v1/cameras",
		"https://192.0.2.10:443":  "https://192.0.2.10:443/proxy/protect/integration/v1/cameras",
	}
	for in, want := range cases {
		got, err := cameraEndpoint(in)
		if err != nil {
			t.Errorf("cameraEndpoint(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("cameraEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := cameraEndpoint(""); err == nil {
		t.Fatal("empty host should fail")
	}
}

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{
		"02:00:00:00:00:01": "020000000001", // leak-allow: documentation MAC
		"02-00-00-00-00-02": "020000000002", // leak-allow: documentation MAC
		"020000000003":      "020000000003",
	} {
		if got := NormalizeMAC(in); got != want {
			t.Errorf("NormalizeMAC(%q) = %q, want %q", in, got, want)
		}
	}
}
