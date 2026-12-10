package main

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"
	k8s "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestGrafanaProxyIdentity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/grafana/d/sem-overview/metrics?kiosk" || r.Header.Get("X-SEM-Identity") != "viewer" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected upstream path or credentials")
		}
		io.WriteString(w, "dashboard")
	}))
	defer upstream.Close()
	dest, _ := url.Parse(upstream.URL)
	s := Server{password: "test"}
	h := s.withAuth(grafanaProxy(dest, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "viewer"})))
	r := httptest.NewRequest("GET", "/grafana/d/sem-overview/metrics?kiosk", nil)
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated response: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("unexpected WWW-Authenticate header: %q", w.Header().Get("WWW-Authenticate"))
	}
	r.SetBasicAuth("operator", "test")
	r.Header.Set("X-SEM-Identity", "untrusted")
	r.Header.Set("Cookie", "grafana_session=other")
	w = httptest.NewRecorder()
	h(w, r)
	if w.Code != 200 || w.Body.String() != "dashboard" {
		t.Fatalf("proxy response: %d", w.Code)
	}
}

func TestNodeInventory(t *testing.T) {
	kube := fake.NewSimpleClientset(
		&k8s.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}, Status: k8s.NodeStatus{Conditions: []k8s.NodeCondition{{Type: k8s.NodeReady, Status: k8s.ConditionTrue}}}},
		&k8s.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
		&k8s.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "sem"},
			Spec:       k8s.PodSpec{NodeName: "node-a", Containers: []k8s.Container{{Name: "api"}}},
			Status:     k8s.PodStatus{Phase: k8s.PodRunning, ContainerStatuses: []k8s.ContainerStatus{{Ready: true, RestartCount: 1}}},
		},
		&k8s.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "dns", Namespace: "kube-system"},
			Spec:       k8s.PodSpec{NodeName: "node-a", Containers: []k8s.Container{{Name: "dns"}}},
			Status:     k8s.PodStatus{Phase: k8s.PodRunning, ContainerStatuses: []k8s.ContainerStatus{{Ready: true}}},
		},
		&k8s.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "waiting", Namespace: "sem"},
			Spec:       k8s.PodSpec{Containers: []k8s.Container{{Name: "w"}}},
			Status:     k8s.PodStatus{Phase: k8s.PodPending},
		},
	)
	inv := inventory{kube: kube.CoreV1()}
	var snap snapshot
	if err := inv.cluster(context.Background(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Pods != 2 || snap.Unassigned != 1 || len(snap.UnassignedPods) != 1 || snap.UnassignedPods[0].Name != "waiting" {
		t.Fatalf("unexpected totals/unassigned (kube-system pods must be excluded): %+v", snap)
	}
	if len(snap.Nodes) != 2 || snap.Nodes[0].Name != "node-a" || snap.Nodes[0].Ready != "Ready" || snap.Nodes[0].Pods != 1 {
		t.Fatalf("unexpected node-a: %+v", snap.Nodes)
	}
	if len(snap.Nodes[0].PodList) != 1 || snap.Nodes[0].PodList[0].Name != "api" || snap.Nodes[0].PodList[0].Ready != "1/1" || snap.Nodes[0].PodList[0].Restarts != 1 {
		t.Fatalf("unexpected node-a pods (only sem namespace should be included): %+v", snap.Nodes[0].PodList)
	}
	if snap.Nodes[1].Name != "node-b" || snap.Nodes[1].Ready != "Unknown" || snap.Nodes[1].Pods != 0 {
		t.Fatalf("unexpected node-b: %+v", snap.Nodes[1])
	}
}

func TestPortalNavigation(t *testing.T) {
	s := Server{password: "test"}
	mux := http.NewServeMux()
	s.registerPages(mux)
	for path, frame := range map[string]string{
		"/":                    "/grafana/d/sem-overview/metrics?kiosk&amp;theme=dark",
		"/logs":                "/grafana/d/sem-logs-api/api-logs?kiosk&amp;theme=dark",
		"/logs?source=unknown": "/grafana/d/sem-logs-api/api-logs?kiosk&amp;theme=dark",
		"/logs?source=api":     "/grafana/d/sem-logs-api/api-logs?kiosk&amp;theme=dark",
		"/logs?source=app":     "/grafana/d/sem-logs/logs?kiosk&amp;theme=dark",
		"/logs?source=db":      "/grafana/d/sem-logs-db/database-logs?kiosk&amp;theme=dark",
		"/logs?source=lb":      "/grafana/d/sem-logs-lb/load-balancer-logs?kiosk&amp;theme=dark",
		"/logs?source=worker":  "/grafana/d/sem-logs-worker/worker-logs?kiosk&amp;theme=dark",
		"/resources":           "/views/resources",
		"/tests":               "/views/tests",
	} {
		r := httptest.NewRequest("GET", path, nil)
		r.SetBasicAuth("operator", "test")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `src="`+frame+`"`) || strings.Count(w.Body.String(), `aria-current="page"`) != 1 {
			t.Errorf("invalid portal page %s", path)
		}
	}
}

func TestPortalLogSearch(t *testing.T) {
	s := Server{password: "test"}
	mux := http.NewServeMux()
	s.registerPages(mux)
	search := url.Values{"source": {"app"}, "q": {`error "timeout" + retry&`}}
	r := httptest.NewRequest("GET", "/logs?"+search.Encode(), nil)
	r.SetBasicAuth("operator", "test")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected log page status: %d", w.Code)
	}
	body := w.Body.String()
	for _, expected := range []string{
		`name="source" value="app"`,
		`name="q" value="error &#34;timeout&#34; &#43; retry&amp;"`,
		`href="/logs" >API</a>`,
		`href="/logs?source=app" aria-current="true">Application</a>`,
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("log page missing %q", expected)
		}
	}
	frame := `/grafana/d/sem-logs/logs?kiosk&theme=dark&var-logSearch=%22error+%5C%22timeout%5C%22+%2B+retry%26%22`
	if !strings.Contains(html.UnescapeString(body), `src="`+frame+`"`) {
		t.Error("log dashboard did not receive the quoted search term")
	}
}

func TestLoginSessionFlow(t *testing.T) {
	s := Server{password: "secret-pass"}
	mux := http.NewServeMux()
	s.registerAuth(mux)
	s.registerPages(mux)
	mux.HandleFunc("GET /api/runs", s.withAuth(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "[]")
	}))

	// 1. Browser visit to protected route redirects to /login without WWW-Authenticate
	r := httptest.NewRequest("GET", "/resources", nil)
	r.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login?next=%2Fresources" || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("expected redirect to login, got %d loc=%q www-auth=%q", w.Code, w.Header().Get("Location"), w.Header().Get("WWW-Authenticate"))
	}

	// 2. API route returns 401 without WWW-Authenticate
	r = httptest.NewRequest("GET", "/api/runs", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("expected clean 401 on API, got %d www-auth=%q", w.Code, w.Header().Get("WWW-Authenticate"))
	}

	// 3. GET /login renders login UI
	r = httptest.NewRequest("GET", "/login?next=%2Fresources", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `autocomplete="current-password"`) {
		t.Fatalf("expected login form, got %d", w.Code)
	}

	// 4. Wrong password returns 401 with error message and no session cookie
	form := url.Values{"username": {"operator"}, "password": {"wrong"}, "next": {"/resources"}}
	r = httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "Invalid username or password.") || len(w.Result().Cookies()) != 0 {
		t.Fatalf("unexpected failed login response: %d", w.Code)
	}

	// 5. Valid credentials set HttpOnly cookie and sanitize open-redirect next
	form = url.Values{"username": {"operator"}, "password": {"secret-pass"}, "next": {"//evil.example"}}
	r = httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Forwarded-Proto", "https")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("expected redirect to /, got %d loc=%q", w.Code, w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("unexpected session cookie: %+v", cookies)
	}
	sessionCookie := cookies[0]

	// 6. Session cookie accesses portal pages and API
	r = httptest.NewRequest("GET", "/resources", nil)
	r.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/logout"`) {
		t.Fatalf("expected authenticated portal page, got %d", w.Code)
	}

	r = httptest.NewRequest("GET", "/api/runs", nil)
	r.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "[]" {
		t.Fatalf("expected authenticated API response, got %d", w.Code)
	}

	// 7. POST /logout clears cookie and redirects to /login
	r = httptest.NewRequest("POST", "/logout", nil)
	r.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("expected logout redirect, got %d loc=%q", w.Code, w.Header().Get("Location"))
	}
	if cleared := w.Result().Cookies(); len(cleared) != 1 || cleared[0].MaxAge != -1 {
		t.Fatalf("expected cleared cookie, got %+v", cleared)
	}
}
