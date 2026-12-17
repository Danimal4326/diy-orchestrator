// Command diy-host reports one Linux host to the orchestrator and polls the
// control channel for agent updates and integration deployments.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/hostagent"
	"github.com/hutchx86/diy-orchestrator/internal/info"
)

func main() {
	if len(os.Args) > 1 && !(len(os.Args) == 2 && os.Args[1] == "retry") {
		log.Fatal("diy-host takes no flags; use diy-host retry")
	}
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) == 2 {
		if err := hostagent.RequestRetry(cfg.StateDir); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("retry requested; the diy-host agent reports within a second (state %s)\n", cfg.StateDir)
		return
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg config) error {
	host := strings.TrimSpace(cfg.Hostname)
	if host == "" {
		var err error
		host, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("hostname: %w", err)
		}
	}
	if host == "" {
		return errors.New("hostname is empty; set DIY_HOST_HOSTNAME")
	}
	hostUUID, err := resolveHostUUID(cfg.HostUUID, host)
	if err != nil {
		return err
	}

	client, err := newHTTPClient(cfg.CAFile)
	if err != nil {
		return err
	}

	agent, err := hostagent.New(hostagent.Config{
		Endpoint:       cfg.Endpoint,
		ReportKey:      cfg.ReportKey,
		ControlKey:     cfg.ControlKey,
		Hostname:       host,
		HostUUID:       hostUUID,
		Version:        cfg.Version,
		Address:        detectAddress(cfg.Endpoint),
		Interval:       cfg.Interval,
		StateDir:       cfg.StateDir,
		ConfigFile:     cfg.ConfigPath,
		CAFile:         cfg.CAFile,
		HTTPClient:     client,
		AllowPlaintext: cfg.AllowPlaintext,
	})
	if err != nil {
		return err
	}

	control := "disabled"
	if strings.TrimSpace(cfg.ControlKey) != "" {
		control = "enabled"
	}
	log.Printf("diy-host: %s reporting to %s every %s, control %s", host, strings.TrimRight(cfg.Endpoint, "/"), cfg.Interval, control)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return agent.Run(ctx)
}

func parseInterval(value string) (time.Duration, error) {
	if d, err := time.ParseDuration(value); err == nil {
		if d <= 0 {
			return 0, fmt.Errorf("must be positive, got %q", value)
		}
		return d, nil
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("not a duration or seconds value: %q", value)
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("must be positive, got %q", value)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func machineID() string {
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		data, err := os.ReadFile(path)
		if err == nil {
			if value := strings.TrimSpace(string(data)); value != "" {
				return value
			}
		}
	}
	return ""
}

func resolveHostUUID(configured, hostname string) (string, error) {
	if configured = strings.TrimSpace(configured); configured != "" {
		if err := info.ValidHostUUID(configured); err != nil {
			return "", fmt.Errorf("DIY_HOST_UUID: %w", err)
		}
		return configured, nil
	}
	if id := machineID(); id != "" {
		if info.ValidHostUUID(id) == nil {
			return id, nil
		}
	}
	sum := sha256.Sum256([]byte(hostname))
	return hex.EncodeToString(sum[:16]), nil
}

func defaultStateDir() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "diy-host")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".diy-host"
	}
	return filepath.Join(home, ".local", "state", "diy-host")
}

func newHTTPClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("parse CA %s: no certificates found", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}, nil
}

// detectAddress returns the local address the host would use to reach the
// orchestrator. A UDP dial sends no packets; it only asks the routing table.
func detectAddress(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if host != "" && port != "" {
		conn, err := net.DialTimeout("udp", net.JoinHostPort(host, port), 2*time.Second)
		if err == nil {
			defer conn.Close()
			if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
				return addr.IP.String()
			}
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP.To4()
			if ip == nil || ip.IsLoopback() {
				continue
			}
			return ip.String()
		}
	}
	return ""
}
