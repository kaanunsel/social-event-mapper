package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookieName = "sem_portal_session"
	sessionTTL        = 24 * time.Hour
	portalUsername    = "operator"
)

//go:embed login.html
var loginHTML string
var loginTemplate = template.Must(template.New("login").Parse(loginHTML))

type loginPageData struct {
	Username string
	Next     string
	Error    string
}

func (s *Server) registerAuth(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("POST /logout", s.handleLogout)
}

func (s *Server) sessionKey() []byte {
	sum := sha256.Sum256([]byte("sem-portal-session-v1:" + s.password))
	return sum[:]
}

func (s *Server) issueSessionToken(now time.Time) string {
	exp := strconv.FormatInt(now.Add(sessionTTL).Unix(), 10)
	mac := hmac.New(sha256.New, s.sessionKey())
	mac.Write([]byte(portalUsername + ":" + exp))
	return exp + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) validSessionToken(token string, now time.Time) bool {
	expStr, sigHex, ok := strings.Cut(token, ".")
	if !ok || expStr == "" || sigHex == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	gotSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.sessionKey())
	mac.Write([]byte(portalUsername + ":" + expStr))
	return hmac.Equal(gotSig, mac.Sum(nil))
}

func (s *Server) validCredentials(user, pass string) bool {
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(portalUsername)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(s.password)) == 1
	return userOK && passOK
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if c, err := r.Cookie(sessionCookieName); err == nil && s.validSessionToken(c.Value, time.Now()) {
		return true
	}
	if user, pass, ok := r.BasicAuth(); ok && s.validCredentials(user, pass) {
		return true
	}
	return false
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func safeNextPath(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") {
		return "/"
	}
	if raw == "/login" || strings.HasPrefix(raw, "/login?") {
		return "/"
	}
	return raw
}

func sameOriginOK(r *http.Request) bool {
	originHeader := r.Header.Get("Origin")
	if originHeader == "" {
		return true
	}
	origin, err := url.Parse(originHeader)
	return err == nil && origin.Host == r.Host
}

func wantsLoginRedirect(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/grafana/api/") {
		return false
	}
	if strings.EqualFold(r.Header.Get("X-Requested-With"), "XMLHttpRequest") {
		return false
	}
	accept := r.Header.Get("Accept")
	return accept == "" || strings.Contains(accept, "text/html") || strings.Contains(accept, "*/*")
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNextPath(r.URL.Query().Get("next"))
	if s.isAuthenticated(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.renderLogin(w, http.StatusOK, loginPageData{Next: next})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginOK(r) {
		http.Error(w, "Cross-origin request denied", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, http.StatusBadRequest, loginPageData{Next: "/", Error: "Invalid sign-in request."})
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	next := safeNextPath(r.FormValue("next"))
	if !s.validCredentials(username, password) {
		s.renderLogin(w, http.StatusUnauthorized, loginPageData{
			Username: username,
			Next:     next,
			Error:    "Invalid username or password.",
		})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.issueSessionToken(time.Now()),
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOriginOK(r) {
		http.Error(w, "Cross-origin request denied", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, data loginPageData) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = loginTemplate.Execute(w, data)
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			if wantsLoginRedirect(r) {
				target := safeNextPath(r.URL.RequestURI())
				dest := "/login"
				if target != "/" {
					dest = fmt.Sprintf("/login?next=%s", url.QueryEscape(target))
				}
				w.Header().Set("Cache-Control", "private, no-store")
				http.Redirect(w, r, dest, http.StatusSeeOther)
				return
			}
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && !sameOriginOK(r) {
			http.Error(w, "Cross-origin request denied", http.StatusForbidden)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/grafana/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		next(w, r)
	}
}
