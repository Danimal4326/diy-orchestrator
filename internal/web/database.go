package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 3 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (s *Server) handleDatabaseRetention(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.PostFormValue("retention_hours"))
	hours, err := strconv.Atoi(raw)
	if err != nil || hours < 1 || hours > 8760 {
		settingsError(w, r, "Retention must be a whole number of hours from 1 to 8760.")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	if err := s.cfg.Store.SetSampleRetention(time.Duration(hours) * time.Hour); err != nil {
		settingsError(w, r, err.Error())
		return
	}
	s.cfg.Store.Audit("sample_retention_changed", map[string]any{
		"hours": hours, "actor": requestActor(r),
	})
	settingsNotice(w, r, fmt.Sprintf("Sample retention set to %d hours.", hours))
}

func (s *Server) handleDatabaseVacuum(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.PostFormValue("confirm")) != "VACUUM" {
		settingsError(w, r, "Type VACUUM to confirm the database rewrite.")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Minute)
	defer cancel()
	if err := s.cfg.Store.Vacuum(ctx); err != nil {
		settingsError(w, r, err.Error())
		return
	}
	s.cfg.Store.Audit("database_vacuum", map[string]any{"actor": requestActor(r)})
	settingsNotice(w, r, "Database vacuum completed.")
}
