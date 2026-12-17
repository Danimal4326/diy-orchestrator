// Package protect reads camera names from the UniFi Protect integration API.
// The API is read-only and authenticated with a console API key.
package protect

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Camera is the subset of the integration API camera object this service uses.
type Camera struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	MAC   string `json:"mac"`
	State string `json:"state"`
}

// Client fetches cameras from one console.
type Client struct {
	Host     string
	APIKey   string
	Insecure bool
	HTTP     *http.Client
}

// Cameras returns every camera the console knows.
func (c Client) Cameras(ctx context.Context) ([]Camera, error) {
	endpoint, err := cameraEndpoint(c.Host)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, fmt.Errorf("protect: API key is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("protect: request: %w", err)
	}
	req.Header.Set("X-API-KEY", c.APIKey)
	req.Header.Set("Accept", "application/json")

	client := c.HTTP
	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = safeDialContext
		client = &http.Client{Timeout: 10 * time.Second, Transport: transport}
	}
	if c.Insecure {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = safeDialContext
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // local consoles ship a self-signed cert
		client = &http.Client{Timeout: client.Timeout, Transport: transport}
	}
	// X-API-KEY must never be replayed to a redirect target.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("protect: fetch cameras: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("protect: cameras status %d", resp.StatusCode)
	}
	var cameras []Camera
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&cameras); err != nil {
		return nil, fmt.Errorf("protect: decode cameras: %w", err)
	}
	return cameras, nil
}

func blockedConsoleIP(ip net.IP) bool {
	return ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast()
}

// safeDialContext resolves the console hostname at connect time and refuses
// loopback/link-local targets, including a DNS answer changed after validation.
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if ip := net.ParseIP(host); ip != nil {
		if blockedConsoleIP(ip) {
			return nil, fmt.Errorf("protect: console address is not routable")
		}
		return dialer.DialContext(ctx, network, addr)
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("protect: resolve console host: %w", err)
	}
	var lastErr error
	for _, resolved := range addrs {
		if blockedConsoleIP(resolved.IP) {
			return nil, fmt.Errorf("protect: console address is not routable")
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("protect: console host has no addresses")
	}
	return nil, lastErr
}

// cameraEndpoint turns the console value from a report (for example
// "192.0.2.10:7442" or "console.example") into the integration API URL. Port 7442 is
// the camera WebSocket port; the API is HTTPS on 443.
func cameraEndpoint(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("protect: console host is empty")
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("protect: console host %q is not a URL", value)
		}
		value = u.Host
	}
	if host, port, err := net.SplitHostPort(value); err == nil && port == "7442" {
		value = host
	}
	value = strings.TrimSuffix(value, ":7442")
	if value == "" {
		return "", fmt.Errorf("protect: console host is empty")
	}
	return "https://" + value + "/proxy/protect/integration/v1/cameras", nil
}

// NormalizeMAC removes separators and upper-cases a camera MAC so an entity ID
// can be matched against the integration API.
func NormalizeMAC(mac string) string {
	r := strings.NewReplacer(":", "", "-", "", ".", "", " ", "")
	return strings.ToUpper(r.Replace(mac))
}
