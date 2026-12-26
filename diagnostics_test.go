package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func testPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
		}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true}},
		},
	}
}

func TestDiagnosePod(t *testing.T) {
	healthy := testPod("healthy")
	crashing := testPod("crashing")
	crashing.Status.ContainerStatuses[0] = corev1.ContainerStatus{
		Name: "app", RestartCount: 6,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}},
	}
	image := testPod("image")
	image.Status.Phase = corev1.PodPending
	image.Status.ContainerStatuses[0] = corev1.ContainerStatus{
		Name:  "app",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}
	pending := testPod("pending")
	pending.Status = corev1.PodStatus{
		Phase: corev1.PodPending,
		Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: "Unschedulable", Message: "Insufficient cpu",
		}},
	}
	s := &K8sDiagnosticsServer{clientset: fake.NewSimpleClientset(healthy, crashing, image, pending)}

	tests := []struct {
		name string
		want string
	}{
		{"healthy", ""},
		{"crashing", "OOMKilled"},
		{"image", "ImagePullBackOff"},
		{"pending", "Unschedulable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.diagnosePod(context.Background(), "default", tt.name)
			if err != nil {
				t.Fatal(err)
			}
			issues := strings.Join(got.Issues, "\n")
			if tt.want == "" && issues != "" {
				t.Fatalf("healthy pod has issues: %s", issues)
			}
			if !strings.Contains(issues, tt.want) {
				t.Fatalf("issues %q do not contain %q", issues, tt.want)
			}
		})
	}
	if _, err := s.diagnosePod(context.Background(), "default", "missing"); err == nil {
		t.Fatal("expected an error for a missing pod")
	}
}

func TestEmptyClusterHealth(t *testing.T) {
	s := &K8sDiagnosticsServer{clientset: fake.NewSimpleClientset()}
	health, err := s.analyzeClusterHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(health); err != nil {
		t.Fatalf("empty cluster health cannot be encoded: %v", err)
	}
	if got := health.ResourceUsage["problem_percentage"]; got != float64(0) {
		t.Fatalf("problem percentage = %v, want 0", got)
	}
}

func TestPodSearchAndResourceSorting(t *testing.T) {
	small := testPod("small")
	large := testPod("large")
	large.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("2")
	large.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
	large.Labels = map[string]string{"app": "Elasticsearch"}
	large.Status.ContainerStatuses[0].RestartCount = 4
	system := testPod("system")
	system.Namespace = "kube-system"
	s := &K8sDiagnosticsServer{clientset: fake.NewSimpleClientset(small, large, system)}
	ctx := context.Background()

	found, err := s.searchPods(ctx, "elastic", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Name != "large" {
		t.Fatalf("unexpected search results: %+v", found)
	}
	problems, err := s.findProblematicPods(ctx, "", "restarting")
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || problems[0].Name != "large" {
		t.Fatalf("unexpected problematic pods: %+v", problems)
	}
	for _, order := range []string{"cpu", "memory", "restarts"} {
		got, err := s.getResourceUsage(ctx, "", order)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Name != "large" || got[1].Name != "small" {
			t.Fatalf("unexpected order for %s: %+v", order, got)
		}
	}
}

func TestIncidentRecordReplayAndCompare(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pod := testPod("api")
	pod.Annotations = map[string]string{"private": "annotation-private-value"}
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "PASSWORD", Value: "environment-private-value"}}
	pod.Status.ContainerStatuses[0].Ready = false
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "event", Namespace: "default"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "api"},
		Reason:         "BackOff",
		Message:        "password=event-private-value Bearer abcdefghijklmnop user@example.com",
		LastTimestamp:  metav1.NewTime(time.Now()),
	}
	client := fake.NewSimpleClientset(pod, event)
	s := &K8sDiagnosticsServer{clientset: client}

	before, err := s.recordIncident(ctx, dir, "default")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, before.ID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"annotation-private-value", "environment-private-value", "event-private-value", "abcdefghijklmnop", "user@example.com"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("recorded incident contains sensitive value %q", secret)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("incident permissions = %o, want 600", info.Mode().Perm())
	}

	loaded, err := loadIncident(dir, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	replay := replayIncident(loaded)
	if !replay.Matches || len(replay.Diagnostics) != 1 {
		t.Fatalf("unexpected replay: %+v", replay)
	}
	if len(replay.Diagnostics[0].Events) != 1 {
		t.Fatalf("expected recorded event, got %+v", replay.Diagnostics[0])
	}

	if _, err := client.CoreV1().Pods("default").Update(ctx, testPod("api"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	after, err := s.recordIncident(ctx, dir, "default")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := compareIncidents(loaded, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Change != "changed" || len(changes[0].After) != 0 {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	list, err := listIncidents(dir)
	if err != nil || len(list) != 2 {
		t.Fatalf("list incidents = %v, %v", list, err)
	}
	if _, err := loadIncident(dir, "../outside"); err == nil {
		t.Fatal("expected invalid incident ID to be rejected")
	}

	loaded.Diagnostics[0].Issues = []string{"different"}
	if replayIncident(loaded).Matches {
		t.Fatal("expected replay to detect changed diagnostics")
	}
}

func TestHTTPDiagnostics(t *testing.T) {
	s := &HTTPServer{demoMode: true}
	tests := []struct {
		name   string
		method string
		body   string
		status int
	}{
		{"valid", http.MethodPost, `{"pod_name":"api"}`, http.StatusOK},
		{"method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"invalid json", http.MethodPost, "{", http.StatusBadRequest},
		{"missing pod", http.MethodPost, "{}", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/diagnose_pod", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()
			s.handleDiagnosePod(rec, req)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.status, rec.Body.String())
			}
		})
	}
}
