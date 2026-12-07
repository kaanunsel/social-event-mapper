package main

import (
	"context"
	_ "embed"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	run "google.golang.org/api/run/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

//go:embed resources.html
var resourcesHTML string
var resourcesTemplate = template.Must(template.New("resources").Parse(resourcesHTML))

type inventory struct {
	server *Server
	kube   core.CoreV1Interface
	run    *run.Service
}

func newInventory(ctx context.Context, s *Server) (*inventory, error) {
	var kube core.CoreV1Interface
	cfg, err := rest.InClusterConfig()
	if err == nil {
		kube, err = core.NewForConfig(cfg)
	}
	if err != nil && !errors.Is(err, rest.ErrNotInCluster) {
		return nil, err
	}
	worker, err := run.NewService(ctx)
	if err != nil {
		return nil, err
	}
	return &inventory{s, kube, worker}, nil
}

type nodeRow struct {
	Name, Ready string
	Pods        int
}
type resourceRow struct{ Name, State string }
type snapshot struct {
	Project, Zone, Updated             string
	Nodes                              []nodeRow
	Pods, Unassigned                   int
	VMs                                []resourceRow
	Worker                             resourceRow
	ClusterError, VMError, WorkerError bool
}

func (i *inventory) cluster(ctx context.Context, snap *snapshot) error {
	if i.kube == nil {
		return rest.ErrNotInCluster
	}
	nodes, err := i.kube.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	pods, err := i.kube.Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, pod := range pods.Items {
		counts[pod.Spec.NodeName]++
	}
	snap.Pods = len(pods.Items)
	snap.Unassigned = counts[""]
	for _, n := range nodes.Items {
		ready := "Unknown"
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" {
				switch c.Status {
				case "True":
					ready = "Ready"
				case "False":
					ready = "Not ready"
				}
				break
			}
		}
		snap.Nodes = append(snap.Nodes, nodeRow{n.Name, ready, counts[n.Name]})
	}
	sort.Slice(snap.Nodes, func(a, b int) bool { return snap.Nodes[a].Name < snap.Nodes[b].Name })
	return nil
}

func (i *inventory) vms(ctx context.Context, snap *snapshot) error {
	it := i.server.instances.List(ctx, &computepb.ListInstancesRequest{Project: i.server.projectID, Zone: i.server.zone})
	for {
		vm, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.HasPrefix(vm.GetName(), "sem-") {
			snap.VMs = append(snap.VMs, resourceRow{vm.GetName(), vm.GetStatus()})
		}
	}
}

func (i *inventory) worker(ctx context.Context, snap *snapshot) error {
	region := envOr("GCP_REGION", "europe-north2")
	svc, err := i.run.Projects.Locations.Services.Get("projects/" + i.server.projectID + "/locations/" + region + "/services/sem-worker").Context(ctx).Do()
	if err != nil {
		return err
	}
	state := "Unknown"
	if svc.TerminalCondition != nil {
		state = svc.TerminalCondition.State
	}
	snap.Worker = resourceRow{"sem-worker", state}
	return nil
}

func (i *inventory) render(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	snap := snapshot{Project: i.server.projectID, Zone: i.server.zone}
	var reads sync.WaitGroup
	for _, source := range []struct {
		name   string
		read   func(context.Context, *snapshot) error
		failed *bool
	}{
		{"cluster", i.cluster, &snap.ClusterError},
		{"virtual machines", i.vms, &snap.VMError},
		{"worker", i.worker, &snap.WorkerError},
	} {
		reads.Add(1)
		go func() {
			defer reads.Done()
			if err := source.read(ctx, &snap); err != nil {
				slog.Warn("inventory unavailable", "source", source.name, "error", err)
				*source.failed = true
			}
		}()
	}
	reads.Wait()
	snap.Updated = time.Now().UTC().Format("15:04:05 UTC")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = resourcesTemplate.Execute(w, snap)
}
