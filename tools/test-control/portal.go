package main

import (
	"context"
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"

	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

const grafanaAudience = "https://portal.socialeventmapper.com/grafana/"

//go:embed portal.html
var portalHTML string
var portalTemplate = template.Must(template.New("portal").Parse(portalHTML))

type portalPage struct{ Title, Frame string }

func (s *Server) registerPortal(ctx context.Context, mux *http.ServeMux) error {
	s.registerAuth(mux)
	tokens, err := idtoken.NewTokenSource(ctx, grafanaAudience)
	if err != nil {
		slog.Warn("Grafana identity unavailable", "error", err)
	}
	inventory, err := newInventory(ctx, s)
	if err != nil {
		return err
	}
	mux.HandleFunc("GET /views/resources", s.withAuth(inventory.render))
	upstream := &url.URL{Scheme: "http", Host: "sem-grafana"}
	mux.HandleFunc("/grafana/", s.withAuth(grafanaProxy(upstream, tokens)))
	s.registerPages(mux)
	return nil
}

func (s *Server) registerPages(mux *http.ServeMux) {
	for path, page := range map[string]portalPage{
		"/{$}":       {"Metrics", "/grafana/d/sem-overview/metrics?kiosk&theme=dark"},
		"/logs":      {"Logs", "/grafana/d/sem-logs/logs?kiosk&theme=dark"},
		"/resources": {"GCP Resources", "/views/resources"},
		"/tests":     {"Test Controller", "/views/tests"},
	} {
		mux.HandleFunc("GET "+path, s.withAuth(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'; frame-src 'self'")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = portalTemplate.Execute(w, page)
		}))
	}
}

func grafanaProxy(upstream *url.URL, tokens oauth2.TokenSource) http.HandlerFunc {
	proxy := &httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) {
		req.SetURL(upstream)
		req.Out.Host = req.In.Host
		req.Out.Header.Del("Authorization")
		req.Out.Header.Del("Cookie")
		req.SetXForwarded()
		req.Out.Header.Set("X-Forwarded-Proto", "https")
	}}
	return func(w http.ResponseWriter, r *http.Request) {
		if tokens == nil {
			http.Error(w, "Grafana identity unavailable", http.StatusBadGateway)
			return
		}
		token, err := tokens.Token()
		if err != nil {
			http.Error(w, "Grafana identity unavailable", http.StatusBadGateway)
			return
		}
		r.Header.Set("X-SEM-Identity", token.AccessToken)
		proxy.ServeHTTP(w, r)
	}
}
