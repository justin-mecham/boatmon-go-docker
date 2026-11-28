package main

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

const sessionCookieName = "boatmon_session"

// requireUIAuth protects dashboard and management API routes when API_TOKEN is configured.
// When API_TOKEN is empty (default), BoatMon runs open for local LAN / VPN deployments.
func (s *Server) requireUIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIToken == "" {
			next(w, r)
			return
		}

		// Allow one-time ?api_token=... bootstrap to set an HttpOnly cookie for browser sessions.
		if qTok := strings.TrimSpace(r.URL.Query().Get("api_token")); tokenMatches(qTok, s.cfg.APIToken) {
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookieName,
				Value:    s.cfg.APIToken,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
			})
			next(w, r)
			return
		}

		if s.hasValidAPIToken(r) {
			next(w, r)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized: valid API_TOKEN required")
			return
		}

		w.Header().Set("WWW-Authenticate", `Basic realm="BoatMon"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}
}

// requireIngestAuth validates INGEST_TOKEN (if configured) on boat sensor ingestion routes.
// Also accepts a valid management API_TOKEN session so interactive browser tools work seamlessly.
func (s *Server) requireIngestAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.IngestToken == "" {
			next(w, r)
			return
		}

		candidate := strings.TrimSpace(r.Header.Get("X-Ingest-Token"))
		if candidate == "" {
			if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
				candidate = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			}
		}
		if candidate == "" {
			candidate = strings.TrimSpace(r.URL.Query().Get("token"))
		}

		if tokenMatches(candidate, s.cfg.IngestToken) {
			next(w, r)
			return
		}

		if s.cfg.APIToken != "" && s.hasValidAPIToken(r) {
			next(w, r)
			return
		}

		writeJSONError(w, http.StatusUnauthorized, "invalid or missing ingest token")
	}
}

func (s *Server) hasValidAPIToken(r *http.Request) bool {
	if s.cfg.APIToken == "" {
		return false
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && tokenMatches(c.Value, s.cfg.APIToken) {
		return true
	}
	if tok := strings.TrimSpace(r.Header.Get("X-API-Token")); tokenMatches(tok, s.cfg.APIToken) {
		return true
	}
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		if tokenMatches(strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")), s.cfg.APIToken) {
			return true
		}
	}
	if _, pass, ok := r.BasicAuth(); ok && tokenMatches(pass, s.cfg.APIToken) {
		return true
	}
	return false
}

func tokenMatches(candidate, expected string) bool {
	if expected == "" || len(candidate) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}
