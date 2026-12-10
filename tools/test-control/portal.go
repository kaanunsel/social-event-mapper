package main

import (
	"context"
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

const grafanaAudience = "https://portal.socialeventmapper.com/grafana/"

//go:embed portal.html
var portalHTML string
var portalTemplate = template.Must(template.New("portal").Parse(portalHTML))

type portalFilter struct {
	Label  string
	Href   string
	Active bool
}

type portalPage struct {
	Title   string
	Frame   string
	Filters []portalFilter
	Source  string
	Search  string
}

type logSource struct {
	Key   string
	Label string
	Frame string
}

var logSources = []logSource{
	{Key: "api", Label: "API", Frame: "/grafana/d/sem-logs-api/api-logs?kiosk&theme=dark"},
	{Key: "app", Label: "Application", Frame: "/grafana/d/sem-logs/logs?kiosk&theme=dark"},
	{Key: "db", Label: "Database", Frame: "/grafana/d/sem-logs-db/database-logs?kiosk&theme=dark"},
	{Key: "lb", Label: "Load Balancer", Frame: "/grafana/d/sem-logs-lb/load-balancer-logs?kiosk&theme=dark"},
	{Key: "worker", Label: "Cloud Run Worker", Frame: "/grafana/d/sem-logs-worker/worker-logs?kiosk&theme=dark"},
}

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

func (s *Server) renderPortalPage(w http.ResponseWriter, page portalPage) {
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'; frame-src 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = portalTemplate.Execute(w, page)
}

func resolveLogSource(key string) logSource {
	for _, src := range logSources {
		if src.Key == key {
			return src
		}
	}
	return logSources[0]
}

func (s *Server) registerPages(mux *http.ServeMux) {
	for path, page := range map[string]portalPage{
		"/{$}":       {Title: "Metrics", Frame: "/grafana/d/sem-overview/metrics?kiosk&theme=dark"},
		"/resources": {Title: "GCP Resources", Frame: "/views/resources"},
		"/tests":     {Title: "Test Controller", Frame: "/views/tests"},
	} {
		p := page
		mux.HandleFunc("GET "+path, s.withAuth(func(w http.ResponseWriter, _ *http.Request) {
			s.renderPortalPage(w, p)
		}))
	}

	mux.HandleFunc("GET /logs", s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		selected := resolveLogSource(r.URL.Query().Get("source"))
		search := strings.TrimSpace(r.URL.Query().Get("q"))
		frame := selected.Frame
		if search != "" {
			// A quoted global restriction matches text without changing the dashboard's source filter.
			frame += "&" + url.Values{"var-logSearch": {strconv.Quote(search)}}.Encode()
		}
		filters := make([]portalFilter, 0, len(logSources))
		for _, src := range logSources {
			href := "/logs"
			if src.Key != logSources[0].Key {
				href = "/logs?source=" + src.Key
			}
			filters = append(filters, portalFilter{
				Label:  src.Label,
				Href:   href,
				Active: src.Key == selected.Key,
			})
		}
		s.renderPortalPage(w, portalPage{
			Title:   "Logs",
			Frame:   frame,
			Filters: filters,
			Source:  selected.Key,
			Search:  search,
		})
	}))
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
