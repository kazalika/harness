package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// StrictCSP enforces strict browser execution boundaries against Stored XSS (§8.2 ARCHITECTURE.md).
	StrictCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

	// SessionCookieName is the HttpOnly, SameSite=Strict session cookie for local Web UI clients.
	SessionCookieName = "harness_session"

	// maxBrowserSessions bounds in-memory browser session cookies to prevent unbounded growth (SEC-05).
	maxBrowserSessions = 128
)

func setHTMLSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", StrictCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
}

func (s *Server) constantTimeTokenMatch(candidate string) bool {
	c := strings.TrimSpace(candidate)
	if len(c) == 0 || len(c) != len(s.authToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c), []byte(s.authToken)) == 1
}

func (s *Server) createSession() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	sid := hex.EncodeToString(raw[:])
	now := time.Now().UTC()
	s.sessionsMu.Lock()
	for len(s.sessions) >= maxBrowserSessions {
		var oldestID string
		var oldestTime time.Time
		for k, created := range s.sessions {
			if oldestID == "" || created.Before(oldestTime) {
				oldestID = k
				oldestTime = created
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.sessions, oldestID)
	}
	s.sessions[sid] = now
	s.sessionsMu.Unlock()
	return sid, nil
}

func (s *Server) hasValidCookieSession(r *http.Request) bool {
	c, err := r.Cookie(SessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	s.sessionsMu.RLock()
	_, ok := s.sessions[strings.TrimSpace(c.Value)]
	s.sessionsMu.RUnlock()
	return ok
}

func (s *Server) handleAuthBootstrap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	var token string
	switch r.Method {
	case http.MethodGet:
		token = r.URL.Query().Get("token")
	case http.MethodPost:
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.Contains(ct, "application/json") {
			var body struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
			token = body.Token
		} else {
			_ = r.ParseForm()
			token = r.FormValue("token")
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !s.constantTimeTokenMatch(token) {
		if r.Method == http.MethodPost && strings.Contains(r.Header.Get("Accept"), "text/html") {
			setHTMLSecurityHeaders(w)
			s.renderLoginPromptPage(w, http.StatusUnauthorized, "Invalid authentication token. Check state/auth.token or run 'harness ui'.")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "invalid daemon authentication token")
		return
	}

	sid, err := s.createSession()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create browser session")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) rejectCrossOriginBrowserRequest(w http.ResponseWriter, r *http.Request) bool {
	// Cross-Port Cookie Leakage & CSRF defense on 127.0.0.1 (applies to ALL methods, including GET, SSE, and logout).
	// Browsers share cookies across ports on 127.0.0.1/localhost and classify another port (e.g. 127.0.0.1:3000)
	// as `Sec-Fetch-Site: same-site` (NOT `same-origin`).
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		allowDirectNav := (r.Method == http.MethodGet || r.Method == http.MethodHead) && sfs == "none"
		if sfs != "same-origin" && !allowDirectNav {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("forbidden: cross-port or cross-site request rejected (Sec-Fetch-Site=%s)", sfs))
			return true
		}
	}

	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !s.isAllowedOrigin(origin, r.Host) {
			writeJSONError(w, http.StatusForbidden, "forbidden: Origin does not match local Harness server port")
			return true
		}
	}
	return false
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if s.rejectCrossOriginBrowserRequest(w, r) {
		return
	}
	if c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {
		s.sessionsMu.Lock()
		delete(s.sessions, strings.TrimSpace(c.Value))
		s.sessionsMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

// withAPISecurity enforces local daemon authentication and blocks Cross-Port Cookie Leakage & CSRF on 127.0.0.1.
func (s *Server) withAPISecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")

		// 1. CLI / programmatic loopback authentication via Authorization: Bearer <daemon_auth_token>.
		if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
			if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
				bearer := strings.TrimSpace(authHeader[7:])
				if s.constantTimeTokenMatch(bearer) {
					next.ServeHTTP(w, r)
					return
				}
			}
			writeJSONError(w, http.StatusUnauthorized, "unauthorized: invalid Authorization Bearer token")
			return
		}

		// 2. Browser authentication via HttpOnly session cookie.
		if !s.hasValidCookieSession(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized: missing or expired session")
			return
		}

		// 3. Cross-Port Cookie Leakage & CSRF defense on 127.0.0.1.
		if s.rejectCrossOriginBrowserRequest(w, r) {
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedOrigin(origin, reqHost string) bool {
	port := s.Port()
	if port <= 0 && reqHost != "" {
		if _, pStr, err := net.SplitHostPort(reqHost); err == nil {
			if parsed, pErr := strconv.Atoi(pStr); pErr == nil && parsed > 0 {
				port = parsed
			}
		}
	}
	if port <= 0 {
		return false
	}
	allowed1 := fmt.Sprintf("http://127.0.0.1:%d", port)
	allowed2 := fmt.Sprintf("http://localhost:%d", port)
	allowed3 := fmt.Sprintf("http://[::1]:%d", port)
	allowed4 := fmt.Sprintf("http://%s:%d", s.host, port)
	if origin == allowed1 || origin == allowed2 || origin == allowed3 || origin == allowed4 {
		return true
	}
	// On WSL2, also permit direct access via the VM's own local interface IP (e.g. http://172.19.x.x:<port>).
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ip.To4() != nil {
				if origin == fmt.Sprintf("http://%s:%d", ip.String(), port) {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) renderLoginPromptPage(w http.ResponseWriter, statusCode int, errMsg string) {
	tokenFile := filepath.Join(s.eng.Store().StateDir(), "auth.token")
	escapedPath := html.EscapeString(tokenFile)
	errBlock := ""
	if strings.TrimSpace(errMsg) != "" {
		errBlock = fmt.Sprintf(`<div class="err">%s</div>`, html.EscapeString(errMsg))
	}

	page := fmt.Sprintf(`<!DOCTYPE html>
<html lang="ru">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Harness — Локальная авторизация</title>
  <link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
  <style>
    :root {
      --bg: #f4f0e6;
      --panel: #fbf9f3;
      --border: #8f897d;
      --text: #141413;
      --muted: #6b655a;
      --accent: #1d4ed8;
      --accent-hover: #1a44be;
      --grid: #1d4ed811;
      --on-accent: #fff;
      --danger-bg: rgba(239, 68, 68, 0.14);
      --danger-border: rgba(239, 68, 68, 0.4);
      --danger-text: #ac3424;
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 24px;
      background: linear-gradient(var(--grid) 1px,transparent 1px) 0 0/24px 24px,linear-gradient(90deg,var(--grid) 1px,transparent 1px) 0 0/24px 24px,var(--bg);
      color: var(--text);
      font-family: ui-monospace, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    }
    .card {
      width: 100%%;
      max-width: 480px;
      background: var(--panel);
      border: 1px solid var(--border);
      border-radius: 0;
      padding: 28px;
      box-shadow: 4px 4px #1414131f;
    }
    .badge {
      display: inline-block;
      font-size: 11px;
      font-weight: 600;
      letter-spacing: 0.08em;
      text-transform: uppercase;
      color: #141413;
      background: rgba(180, 180, 180, 0.14);
      border: 1px solid rgba(180, 180, 180, 0.3);
      padding: 4px 9px;
      border-radius: 0;
      margin-bottom: 14px;
    }
    h1 { display:flex; align-items:center; gap:10px; margin:0 0 10px; font-size:22px; font-weight:650; }
    h1 span { background:var(--accent); color:var(--on-accent); padding:5px; font:600 16px/1 ui-monospace, monospace; }
    p { margin: 0 0 16px; font-size: 14px; line-height: 1.55; color: var(--muted); }
    code {
      display: inline-block;
      max-width: 100%%;
      margin: 2px 0;
      line-height: 1.35;
      font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
      font-size: 12.5px;
      background: var(--bg);
      border: 1px solid var(--border);
      padding: 2px 6px;
      border-radius: 0;
      color: #141413;
      word-break: break-all;
    }
    .cmd-box {
      background: var(--bg);
      border: 1px solid var(--border);
      border-radius: 0;
      padding: 12px 14px;
      margin-bottom: 18px;
      font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
      font-size: 13px;
      color: #141413;
    }
    .err {
      background: var(--danger-bg);
      border: 1px solid var(--danger-border);
      color: var(--danger-text);
      padding: 10px 12px;
      border-radius: 0;
      font-size: 13px;
      margin-bottom: 16px;
    }
    label { display: block; font-size: 12.5px; font-weight: 600; color: var(--muted); margin-bottom: 6px; }
    input[type="password"] {
      width: 100%%;
      padding: 10px 12px;
      background: var(--bg);
      border: 1px solid var(--border);
      border-radius: 0;
      color: var(--text);
      font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
      font-size: 13px;
      margin-bottom: 14px;
    }
    input[type="password"]:focus { outline: 2px solid var(--accent); border-color: transparent; }
    button {
      width: 100%%;
      padding: 10px 16px;
      background: var(--accent);
      color: var(--on-accent);
      border: none;
      border-radius: 0;
      font-size: 14px;
      font-weight: 600;
      cursor: pointer;
    }
    button:hover { background: var(--accent-hover); }

    @media (prefers-color-scheme: dark) {
      :root { --bg:#1a1a18; --panel:#222220; --text:#e6e2d6; --muted:#a8a295; --accent:#8aa8f5; --accent-hover:#a6bdf8; --danger-text:#e8806a; --border:#6b675e; --grid:#8aa8f514; --on-accent:#131312; }
      code, .cmd-box, .badge { color:var(--text); }
    }
  </style>
</head>
<body>
  <div class="card">
    <span class="badge">Loopback Guard · 127.0.0.1</span>
    <h1><span aria-hidden="true">H/</span>Harness Web UI</h1>
    <p>Локальный демон требует сессионную cookie для защиты ваших CLI-инструментов от CSRF и межпортовых запросов в браузере.</p>
    <p>Выполните в терминале для автоматического входа в браузере:</p>
    <div class="cmd-box">$ harness ui</div>
    %s
    <form method="POST" action="/auth/bootstrap">
      <label for="token">Или вставьте токен демона из <code>%s</code> (~/.harness/state/auth.token):</label>
      <input id="token" name="token" type="password" placeholder="64-символьный hex-токен" autocomplete="off" required>
      <button type="submit">Войти в сессию</button>
    </form>
  </div>
</body>
</html>`, errBlock, escapedPath)

	w.WriteHeader(statusCode)
	_, _ = w.Write([]byte(page))
}
