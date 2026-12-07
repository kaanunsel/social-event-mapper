package main

import (
	"context"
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
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated response: %d", w.Code)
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
		&k8s.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "sem"}, Spec: k8s.PodSpec{NodeName: "node-a"}},
		&k8s.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dns", Namespace: "kube-system"}, Spec: k8s.PodSpec{NodeName: "node-a"}},
		&k8s.Pod{ObjectMeta: metav1.ObjectMeta{Name: "waiting", Namespace: "sem"}},
	)
	inv := inventory{kube: kube.CoreV1()}
	var snap snapshot
	if err := inv.cluster(context.Background(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Pods != 3 || snap.Unassigned != 1 || len(snap.Nodes) != 2 || snap.Nodes[0] != (nodeRow{"node-a", "Ready", 2}) || snap.Nodes[1] != (nodeRow{"node-b", "Unknown", 0}) {
		t.Fatalf("inventory: %+v", snap)
	}
}

func TestPortalNavigation(t *testing.T) {
	s := Server{password: "test"}
	mux := http.NewServeMux()
	s.registerPages(mux)
	for path, frame := range map[string]string{
		"/":          "/grafana/d/sem-overview/metrics?kiosk&amp;theme=dark",
		"/logs":      "/grafana/d/sem-logs/logs?kiosk&amp;theme=dark",
		"/resources": "/views/resources",
		"/tests":     "/views/tests",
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
