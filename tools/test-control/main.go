package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

type Profile struct {
	Name      string
	Users     int
	SpawnRate int
	Duration  string
	MaxTTL    time.Duration
}

var profiles = map[string]Profile{
	"smoke":    {Name: "smoke", Users: 10, SpawnRate: 2, Duration: "1m", MaxTTL: 10 * time.Minute},
	"baseline": {Name: "baseline", Users: 50, SpawnRate: 5, Duration: "5m", MaxTTL: 15 * time.Minute},
	"stress":   {Name: "stress", Users: 150, SpawnRate: 15, Duration: "8m", MaxTTL: 20 * time.Minute},
}

type RunManifest struct {
	RunID           string     `json:"run_id"`
	Profile         string     `json:"profile"`
	TargetHost      string     `json:"target_host"`
	Users           int        `json:"users"`
	SpawnRate       int        `json:"spawn_rate"`
	Duration        string     `json:"duration"`
	Status          string     `json:"status"`
	DesiredState    string     `json:"desired_state"`
	VMName          string     `json:"vm_name"`
	CreatedAt       time.Time  `json:"created_at"`
	ExpiresAt       time.Time  `json:"expires_at"`
	StartedAt       string     `json:"started_at,omitempty"`
	FinishedAt      string     `json:"finished_at,omitempty"`
	StopRequestedAt *time.Time `json:"stop_requested_at,omitempty"`
	ExitCode        *int       `json:"exit_code,omitempty"`
	VMDeleted       bool       `json:"vm_deleted,omitempty"`
}

type Lease struct {
	RunID     string    `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

type EndpointStat struct {
	Method      string  `json:"method"`
	Name        string  `json:"name"`
	Requests    int64   `json:"requests"`
	Failures    int64   `json:"failures"`
	FailureRate float64 `json:"failure_rate"`
	MedianMs    float64 `json:"median_ms"`
	AvgMs       float64 `json:"avg_ms"`
	MinMs       float64 `json:"min_ms"`
	MaxMs       float64 `json:"max_ms"`
	P95Ms       float64 `json:"p95_ms"`
	P99Ms       float64 `json:"p99_ms"`
	RPS         float64 `json:"rps"`
}

type FailureStat struct {
	Method      string `json:"method"`
	Name        string `json:"name"`
	Error       string `json:"error"`
	Occurrences int64  `json:"occurrences"`
}

type RunReport struct {
	Manifest    RunManifest    `json:"manifest"`
	HasStats    bool           `json:"has_stats"`
	HasFailures bool           `json:"has_failures"`
	HasLog      bool           `json:"has_log"`
	Summary     *EndpointStat  `json:"summary,omitempty"`
	Endpoints   []EndpointStat `json:"endpoints"`
	Failures    []FailureStat  `json:"failures"`
	LogTail     string         `json:"log_tail,omitempty"`
}

type Server struct {
	projectID        string
	zone             string
	resultsBucket    string
	instanceTemplate string
	targetHost       string
	password         string
	gcs              *storage.Client
	instances        *compute.InstancesClient
}

func main() {
	ctx := context.Background()
	gcs, err := storage.NewClient(ctx)
	if err != nil {
		slog.Error("storage client init failed", "error", err)
		os.Exit(1)
	}
	defer gcs.Close()

	instances, err := compute.NewInstancesRESTClient(ctx)
	if err != nil {
		slog.Error("compute client init failed", "error", err)
		os.Exit(1)
	}
	defer instances.Close()

	srv := &Server{
		projectID:        mustEnv("GCP_PROJECT_ID"),
		zone:             envOr("GCP_ZONE", "europe-north2-a"),
		resultsBucket:    mustEnv("RESULTS_BUCKET"),
		instanceTemplate: mustEnv("LOCUST_INSTANCE_TEMPLATE"),
		targetHost:       envOr("TARGET_HOST", "https://app.socialeventmapper.com"),
		password:         mustEnv("CONTROLLER_PASSWORD"),
		gcs:              gcs,
		instances:        instances,
	}

	go srv.reconcileLoop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	if err := srv.registerPortal(ctx, mux); err != nil {
		slog.Error("portal initialization failed", "error", err)
		os.Exit(1)
	}
	mux.HandleFunc("GET /views/tests", srv.withAuth(srv.handleUI))
	mux.HandleFunc("GET /api/runs", srv.withAuth(srv.handleListRuns))
	mux.HandleFunc("POST /api/runs", srv.withAuth(srv.handleStartRun))
	mux.HandleFunc("POST /api/runs/{id}/stop", srv.withAuth(srv.handleStopRun))
	mux.HandleFunc("GET /api/runs/{id}/report", srv.withAuth(srv.handleRunReport))
	mux.HandleFunc("GET /api/runs/{id}/results/{file}", srv.withAuth(srv.handleDownloadResult))

	port := envOr("PORT", "8080")
	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("test controller listening", "addr", httpSrv.Addr)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "operator" || subtle.ConstantTimeCompare([]byte(pass), []byte(s.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="SEM Portal"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Origin") != "" {
			origin, err := url.Parse(r.Header.Get("Origin"))
			if err != nil || origin.Host != r.Host {
				http.Error(w, "Cross-origin request denied", http.StatusForbidden)
				return
			}
		}
		if !strings.HasPrefix(r.URL.Path, "/grafana/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		next(w, r)
	}
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	runs, _ := s.listRuns(r.Context())
	runsJSON, _ := json.Marshal(runs)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = uiTemplate.Execute(w, map[string]any{
		"TargetHost":  s.targetHost,
		"InitialRuns": template.JS(runsJSON),
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.listRuns(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if runs == nil {
		runs = []RunManifest{}
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) handleStartRun(w http.ResponseWriter, r *http.Request) {
	profileName := r.FormValue("profile")
	if profileName == "" {
		var body struct {
			Profile string `json:"profile"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		profileName = body.Profile
	}
	prof, ok := profiles[profileName]
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid profile")
		return
	}

	ctx := r.Context()
	now := time.Now().UTC()
	runID := fmt.Sprintf("run-%s-%s", now.Format("20060102-150405"), prof.Name)
	vmName := "sem-locust-" + runID

	if err := s.acquireLease(ctx, Lease{RunID: runID, ExpiresAt: now.Add(prof.MaxTTL)}); err != nil {
		writeJSONError(w, http.StatusConflict, "an experiment is already active: "+err.Error())
		return
	}

	manifest := RunManifest{
		RunID:        runID,
		Profile:      prof.Name,
		TargetHost:   s.targetHost,
		Users:        prof.Users,
		SpawnRate:    prof.SpawnRate,
		Duration:     prof.Duration,
		Status:       "STARTING",
		DesiredState: "RUNNING",
		VMName:       vmName,
		CreatedAt:    now,
		ExpiresAt:    now.Add(prof.MaxTTL),
	}
	if err := s.saveManifest(ctx, manifest); err != nil {
		s.releaseLease(ctx)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := s.createRunnerVM(ctx, manifest); err != nil {
		manifest.Status = "FAILED"
		manifest.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		_ = s.saveManifest(ctx, manifest)
		s.releaseLease(ctx)
		writeJSONError(w, http.StatusInternalServerError, "create runner VM: "+err.Error())
		return
	}

	if strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Redirect(w, r, "/tests", http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusCreated, manifest)
}

func (s *Server) handleStopRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	manifest, err := s.loadManifest(r.Context(), runID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "run not found")
		return
	}
	now := time.Now().UTC()
	manifest.DesiredState = "STOPPING"
	if manifest.Status == "STARTING" || manifest.Status == "RUNNING" {
		manifest.Status = "STOPPING"
	}
	if manifest.StopRequestedAt == nil {
		manifest.StopRequestedAt = &now
	}
	if err := s.saveManifest(r.Context(), manifest); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") && !strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Redirect(w, r, "/tests", http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, manifest)
}

func (s *Server) handleRunReport(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	ctx := r.Context()

	manifest, err := s.loadManifest(ctx, runID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "run not found")
		return
	}

	report := RunReport{
		Manifest:  manifest,
		Endpoints: []EndpointStat{},
		Failures:  []FailureStat{},
	}

	if statsData, err := s.readObjectBytes(ctx, fmt.Sprintf("runs/%s/locust_stats.csv", runID), 2*1024*1024); err == nil {
		summary, endpoints := parseLocustStatsCSV(string(statsData))
		report.HasStats = true
		report.Summary = summary
		report.Endpoints = endpoints
	}

	if failData, err := s.readObjectBytes(ctx, fmt.Sprintf("runs/%s/locust_failures.csv", runID), 2*1024*1024); err == nil {
		report.HasFailures = true
		report.Failures = parseLocustFailuresCSV(string(failData))
	}

	if logData, err := s.readObjectBytes(ctx, fmt.Sprintf("runs/%s/runner.log", runID), 512*1024); err == nil {
		report.HasLog = true
		report.LogTail = tailLines(string(logData), 150)
	}

	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleDownloadResult(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	file := r.PathValue("file")
	switch file {
	case "locust_stats.csv", "locust_stats_history.csv", "locust_failures.csv", "runner.log", "manifest.json":
	default:
		http.Error(w, "invalid file", http.StatusBadRequest)
		return
	}

	rc, err := s.gcs.Bucket(s.resultsBucket).Object(fmt.Sprintf("runs/%s/%s", runID, file)).NewReader(r.Context())
	if err != nil {
		http.Error(w, "artifact not found", http.StatusNotFound)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s"`, runID, file))
	_, _ = io.Copy(w, rc)
}

func (s *Server) createRunnerVM(ctx context.Context, m RunManifest) error {
	// Note: Setting InstanceResource.Metadata replaces the instance template's metadata map,
	// so startup-script-url MUST be included explicitly here.
	items := []*computepb.Items{
		{Key: strPtr("startup-script-url"), Value: strPtr(fmt.Sprintf("gs://%s/scripts/runner-entrypoint.sh", s.resultsBucket))},
		{Key: strPtr("run-id"), Value: strPtr(m.RunID)},
		{Key: strPtr("target-host"), Value: strPtr(m.TargetHost)},
		{Key: strPtr("users"), Value: strPtr(fmt.Sprintf("%d", m.Users))},
		{Key: strPtr("spawn-rate"), Value: strPtr(fmt.Sprintf("%d", m.SpawnRate))},
		{Key: strPtr("duration"), Value: strPtr(m.Duration)},
		{Key: strPtr("results-bucket"), Value: strPtr(s.resultsBucket)},
		{Key: strPtr("locustfile-gcs"), Value: strPtr(fmt.Sprintf("gs://%s/scripts/locustfile.py", s.resultsBucket))},
		{Key: strPtr("processes"), Value: strPtr("4")},
	}
	op, err := s.instances.Insert(ctx, &computepb.InsertInstanceRequest{
		Project:                s.projectID,
		Zone:                   s.zone,
		SourceInstanceTemplate: &s.instanceTemplate,
		InstanceResource: &computepb.Instance{
			Name: strPtr(m.VMName),
			Labels: map[string]string{
				"role":   "locust-runner",
				"run_id": m.RunID,
			},
			Metadata: &computepb.Metadata{
				Items: items,
			},
		},
	})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

func (s *Server) deleteRunnerVM(ctx context.Context, vmName string) error {
	op, err := s.instances.Delete(ctx, &computepb.DeleteInstanceRequest{
		Project:  s.projectID,
		Zone:     s.zone,
		Instance: vmName,
	})
	if err != nil {
		if strings.Contains(err.Error(), "notFound") || strings.Contains(err.Error(), "404") {
			return nil
		}
		return err
	}
	return op.Wait(ctx)
}

func (s *Server) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.reconcile(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) reconcile(ctx context.Context) {
	runs, err := s.listRuns(ctx)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, m := range runs {
		if m.VMDeleted {
			continue
		}
		terminal := m.Status == "SUCCEEDED" || m.Status == "FAILED" || m.Status == "STOPPED"
		expired := now.After(m.ExpiresAt)
		stoppingTimedOut := m.Status == "STOPPING" &&
			((m.StopRequestedAt != nil && now.Sub(*m.StopRequestedAt) > 45*time.Second) ||
				(m.StopRequestedAt == nil && now.Sub(m.CreatedAt) > 2*time.Minute))

		if terminal || expired || stoppingTimedOut {
			if err := s.deleteRunnerVM(ctx, m.VMName); err != nil {
				slog.Error("delete runner vm failed", "vm", m.VMName, "error", err)
				continue
			}
			m.VMDeleted = true
			if stoppingTimedOut && !terminal {
				m.Status = "STOPPED"
				if m.FinishedAt == "" {
					m.FinishedAt = now.Format(time.RFC3339)
				}
			} else if expired && !terminal {
				m.Status = "FAILED"
				if m.FinishedAt == "" {
					m.FinishedAt = now.Format(time.RFC3339)
				}
			}
			_ = s.saveManifest(ctx, m)
			s.releaseLease(ctx)
		}
	}
}

func (s *Server) acquireLease(ctx context.Context, lease Lease) error {
	data, _ := json.Marshal(lease)
	obj := s.gcs.Bucket(s.resultsBucket).Object("runs/lease.json")
	w := obj.If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s *Server) releaseLease(ctx context.Context) {
	_ = s.gcs.Bucket(s.resultsBucket).Object("runs/lease.json").Delete(ctx)
}

func (s *Server) saveManifest(ctx context.Context, m RunManifest) error {
	data, _ := json.MarshalIndent(m, "", "  ")
	w := s.gcs.Bucket(s.resultsBucket).Object(fmt.Sprintf("runs/%s/manifest.json", m.RunID)).NewWriter(ctx)
	w.ContentType = "application/json"
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s *Server) loadManifest(ctx context.Context, runID string) (RunManifest, error) {
	var m RunManifest
	rc, err := s.gcs.Bucket(s.resultsBucket).Object(fmt.Sprintf("runs/%s/manifest.json", runID)).NewReader(ctx)
	if err != nil {
		return m, err
	}
	defer rc.Close()
	err = json.NewDecoder(rc).Decode(&m)
	return m, err
}

func (s *Server) readObjectBytes(ctx context.Context, objectName string, maxBytes int64) ([]byte, error) {
	rc, err := s.gcs.Bucket(s.resultsBucket).Object(objectName).NewReader(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

func (s *Server) listRuns(ctx context.Context) ([]RunManifest, error) {
	it := s.gcs.Bucket(s.resultsBucket).Objects(ctx, &storage.Query{Prefix: "runs/"})
	var runs []RunManifest
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(attrs.Name, "/manifest.json") {
			continue
		}
		rc, err := s.gcs.Bucket(s.resultsBucket).Object(attrs.Name).NewReader(ctx)
		if err != nil {
			continue
		}
		var m RunManifest
		if json.NewDecoder(rc).Decode(&m) == nil {
			runs = append(runs, m)
		}
		_ = rc.Close()
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].CreatedAt.After(runs[j].CreatedAt) })
	return runs, nil
}

func parseLocustStatsCSV(raw string) (*EndpointStat, []EndpointStat) {
	r := csv.NewReader(strings.NewReader(raw))
	records, err := r.ReadAll()
	if err != nil || len(records) < 2 {
		return nil, []EndpointStat{}
	}
	col := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		col[strings.TrimSpace(strings.ToLower(h))] = i
	}
	get := func(row []string, key string) string {
		if idx, ok := col[key]; ok && idx < len(row) {
			return strings.TrimSpace(row[idx])
		}
		return ""
	}
	var summary *EndpointStat
	endpoints := []EndpointStat{}
	for _, row := range records[1:] {
		reqs := parseInt64(get(row, "request count"))
		fails := parseInt64(get(row, "failure count"))
		failRate := 0.0
		if reqs > 0 {
			failRate = (float64(fails) / float64(reqs)) * 100.0
		}
		stat := EndpointStat{
			Method:      get(row, "type"),
			Name:        get(row, "name"),
			Requests:    reqs,
			Failures:    fails,
			FailureRate: failRate,
			MedianMs:    parseFloat64(get(row, "median response time")),
			AvgMs:       parseFloat64(get(row, "average response time")),
			MinMs:       parseFloat64(get(row, "min response time")),
			MaxMs:       parseFloat64(get(row, "max response time")),
			P95Ms:       parseFloat64(get(row, "95%")),
			P99Ms:       parseFloat64(get(row, "99%")),
			RPS:         parseFloat64(get(row, "requests/s")),
		}
		if strings.EqualFold(stat.Name, "Aggregated") {
			sCopy := stat
			summary = &sCopy
		} else {
			endpoints = append(endpoints, stat)
		}
	}
	return summary, endpoints
}

func parseLocustFailuresCSV(raw string) []FailureStat {
	r := csv.NewReader(strings.NewReader(raw))
	records, err := r.ReadAll()
	if err != nil || len(records) < 2 {
		return []FailureStat{}
	}
	col := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		col[strings.TrimSpace(strings.ToLower(h))] = i
	}
	get := func(row []string, key string) string {
		if idx, ok := col[key]; ok && idx < len(row) {
			return strings.TrimSpace(row[idx])
		}
		return ""
	}
	failures := []FailureStat{}
	for _, row := range records[1:] {
		failures = append(failures, FailureStat{
			Method:      get(row, "method"),
			Name:        get(row, "name"),
			Error:       get(row, "error"),
			Occurrences: parseInt64(get(row, "occurrences")),
		})
	}
	return failures
}

func tailLines(s string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

func parseInt64(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func parseFloat64(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func mustEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		slog.Error("missing required env", "key", k)
		os.Exit(1)
	}
	return v
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func strPtr(s string) *string { return &s }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

//go:embed tests.html
var testsHTML string

var uiTemplate = template.Must(template.New("tests").Parse(testsHTML))
