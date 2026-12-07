package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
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
	corev1 "k8s.io/api/core/v1"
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

type podRow struct {
	Name      string
	Namespace string
	Status    string
	Ready     string
	Restarts  int32
	Healthy   bool
	Failed    bool
}

type nodeRow struct {
	Name    string
	Ready   string
	Pods    int
	SemPods int
	PodList []podRow
}

type resourceRow struct{ Name, State string }

type snapshot struct {
	Project, Zone, Updated             string
	Nodes                              []nodeRow
	Pods, Unassigned                   int
	UnassignedPods                     []podRow
	VMs                                []resourceRow
	Worker                             resourceRow
	ClusterError, VMError, WorkerError bool
}

func summarizePod(pod corev1.Pod) podRow {
	total := len(pod.Spec.Containers)
	if total == 0 {
		total = len(pod.Status.ContainerStatuses)
	}
	readyCount := 0
	var restarts int32
	for _, cs := range pod.Status.InitContainerStatuses {
		restarts += cs.RestartCount
	}
	status := string(pod.Status.Phase)
	if status == "" {
		status = "Unknown"
	}
	for _, cs := range pod.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.Ready {
			readyCount++
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			status = cs.State.Waiting.Reason
		} else if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" && pod.Status.Phase != corev1.PodRunning {
			status = cs.State.Terminated.Reason
		}
	}
	if pod.DeletionTimestamp != nil {
		status = "Terminating"
	}
	healthy := status == "Running" || status == "Succeeded" || status == "Completed"
	failed := status == "Failed" || strings.Contains(status, "Error") || strings.Contains(status, "CrashLoop") || strings.Contains(status, "BackOff")
	return podRow{
		Name:      pod.Name,
		Namespace: pod.Namespace,
		Status:    status,
		Ready:     fmt.Sprintf("%d/%d", readyCount, total),
		Restarts:  restarts,
		Healthy:   healthy,
		Failed:    failed,
	}
}

func sortPodRows(pods []podRow) {
	sort.Slice(pods, func(a, b int) bool {
		aSem := pods[a].Namespace == "sem"
		bSem := pods[b].Namespace == "sem"
		if aSem != bSem {
			return aSem
		}
		if pods[a].Namespace != pods[b].Namespace {
			return pods[a].Namespace < pods[b].Namespace
		}
		return pods[a].Name < pods[b].Name
	})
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
	byNode := map[string][]podRow{}
	for _, pod := range pods.Items {
		byNode[pod.Spec.NodeName] = append(byNode[pod.Spec.NodeName], summarizePod(pod))
	}
	snap.Pods = len(pods.Items)
	snap.UnassignedPods = byNode[""]
	sortPodRows(snap.UnassignedPods)
	snap.Unassigned = len(snap.UnassignedPods)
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
		nodePods := byNode[n.Name]
		sortPodRows(nodePods)
		semCount := 0
		for _, p := range nodePods {
			if p.Namespace == "sem" {
				semCount++
			}
		}
		snap.Nodes = append(snap.Nodes, nodeRow{
			Name:    n.Name,
			Ready:   ready,
			Pods:    len(nodePods),
			SemPods: semCount,
			PodList: nodePods,
		})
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
