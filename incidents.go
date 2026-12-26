package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const incidentVersion = 1
const maxIncidentSize = 32 << 20

// IncidentSnapshot stores only the pod and event fields needed for diagnostics.
type IncidentSnapshot struct {
	Version     int             `json:"version"`
	ID          string          `json:"id"`
	CapturedAt  time.Time       `json:"captured_at"`
	Namespace   string          `json:"namespace"`
	Pods        []corev1.Pod    `json:"pods"`
	Events      []corev1.Event  `json:"events"`
	Diagnostics []PodDiagnostic `json:"diagnostics"`
}

type IncidentReplay struct {
	ID          string          `json:"id"`
	CapturedAt  time.Time       `json:"captured_at"`
	Namespace   string          `json:"namespace"`
	Diagnostics []PodDiagnostic `json:"diagnostics"`
	Matches     bool            `json:"matches_recording"`
}

type IncidentChange struct {
	Pod    string   `json:"pod"`
	Change string   `json:"change"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

type redactionRule struct {
	pattern     *regexp.Regexp
	replacement string
}

var redactionRules = []redactionRule{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), "[REDACTED PRIVATE KEY]"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`), "$1 [REDACTED]"},
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`), "$1[REDACTED]@"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`), "[REDACTED]"},
	{regexp.MustCompile(`(?i)((?:[a-z0-9_-]*(?:password|passwd|secret|token|api[_-]?key|authorization|credential)[a-z0-9_-]*)["']?\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s,;&]+)`), "$1[REDACTED]"},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`), "[REDACTED]"},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), "[REDACTED EMAIL]"},
}

var incidentIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func redact(value string) string {
	for _, rule := range redactionRules {
		value = rule.pattern.ReplaceAllString(value, rule.replacement)
	}
	return value
}

func incidentDir() (string, error) {
	if dir := os.Getenv("K8S_INCIDENT_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".k8s-diagnostics", "incidents"), nil
}

func sanitizeContainerState(state corev1.ContainerState) corev1.ContainerState {
	var result corev1.ContainerState
	if state.Waiting != nil {
		result.Waiting = &corev1.ContainerStateWaiting{Reason: redact(state.Waiting.Reason)}
	}
	if state.Terminated != nil {
		result.Terminated = &corev1.ContainerStateTerminated{
			ExitCode: state.Terminated.ExitCode,
			Reason:   redact(state.Terminated.Reason),
		}
	}
	return result
}

func sanitizeStatuses(statuses []corev1.ContainerStatus) []corev1.ContainerStatus {
	var result []corev1.ContainerStatus
	for _, status := range statuses {
		result = append(result, corev1.ContainerStatus{
			Name:                 redact(status.Name),
			Ready:                status.Ready,
			RestartCount:         status.RestartCount,
			State:                sanitizeContainerState(status.State),
			LastTerminationState: sanitizeContainerState(status.LastTerminationState),
		})
	}
	return result
}

// sanitizePod copies an allowlist of diagnostic fields. Environment variables,
// commands, volumes, annotations, labels, and logs are never recorded.
func sanitizePod(pod corev1.Pod) corev1.Pod {
	result := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      redact(pod.Name),
			Namespace: redact(pod.Namespace),
			UID:       pod.UID,
		},
		Status: corev1.PodStatus{
			Phase:                 pod.Status.Phase,
			Reason:                redact(pod.Status.Reason),
			Message:               redact(pod.Status.Message),
			ContainerStatuses:     sanitizeStatuses(pod.Status.ContainerStatuses),
			InitContainerStatuses: sanitizeStatuses(pod.Status.InitContainerStatuses),
		},
	}
	for _, container := range pod.Spec.Containers {
		result.Spec.Containers = append(result.Spec.Containers, corev1.Container{
			Name:      redact(container.Name),
			Resources: *container.Resources.DeepCopy(),
		})
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled {
			result.Status.Conditions = append(result.Status.Conditions, corev1.PodCondition{
				Type:    condition.Type,
				Status:  condition.Status,
				Reason:  redact(condition.Reason),
				Message: redact(condition.Message),
			})
		}
	}
	return result
}

func diagnoseIncident(snapshot *IncidentSnapshot) []PodDiagnostic {
	result := make([]PodDiagnostic, 0, len(snapshot.Pods))
	byPod := make(map[string][]corev1.Event)
	for _, event := range snapshot.Events {
		key := event.Namespace + "/" + event.InvolvedObject.Name
		byPod[key] = append(byPod[key], event)
	}
	for i := range snapshot.Pods {
		pod := &snapshot.Pods[i]
		result = append(result, *diagnosePodSnapshot(pod, byPod[pod.Namespace+"/"+pod.Name], snapshot.CapturedAt))
	}
	return result
}

func (s *K8sDiagnosticsServer) recordIncident(ctx context.Context, dir, namespace string) (*IncidentSnapshot, error) {
	if namespace == "" {
		namespace = "default"
	}
	if namespace == "all" {
		namespace = ""
	}
	pods, err := s.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	events, err := s.clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	snapshot := &IncidentSnapshot{
		Version:    incidentVersion,
		ID:         hex.EncodeToString(random),
		CapturedAt: time.Now().UTC(),
		Namespace:  redact(namespace),
		Pods:       []corev1.Pod{},
		Events:     []corev1.Event{},
	}
	podKeys := make(map[string]bool)
	for _, pod := range pods.Items {
		clean := sanitizePod(pod)
		snapshot.Pods = append(snapshot.Pods, clean)
		podKeys[clean.Namespace+"/"+clean.Name] = true
	}
	for _, event := range events.Items {
		if event.InvolvedObject.Kind != "" && event.InvolvedObject.Kind != "Pod" {
			continue
		}
		if !podKeys[redact(event.Namespace)+"/"+redact(event.InvolvedObject.Name)] {
			continue
		}
		snapshot.Events = append(snapshot.Events, corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         redact(event.Namespace),
				CreationTimestamp: event.CreationTimestamp,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind: event.InvolvedObject.Kind,
				Name: redact(event.InvolvedObject.Name),
				UID:  event.InvolvedObject.UID,
			},
			Reason:        redact(event.Reason),
			Message:       redact(event.Message),
			LastTimestamp: event.LastTimestamp,
			EventTime:     event.EventTime,
		})
	}
	sort.Slice(snapshot.Pods, func(i, j int) bool {
		a, b := snapshot.Pods[i], snapshot.Pods[j]
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	snapshot.Diagnostics = diagnoseIncident(snapshot)

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(data) > maxIncidentSize {
		return nil, fmt.Errorf("incident exceeds %d bytes; record a smaller namespace", maxIncidentSize)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, ".incident-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, snapshot.ID+".json")); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func readIncident(path string) (*IncidentSnapshot, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("incident must be a regular file")
	}
	if info.Size() > maxIncidentSize {
		return nil, fmt.Errorf("incident file is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var snapshot IncidentSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("decode incident: %w", err)
	}
	if snapshot.Version != incidentVersion {
		return nil, fmt.Errorf("unsupported incident version: %d", snapshot.Version)
	}
	return &snapshot, nil
}

func loadIncident(dir, id string) (*IncidentSnapshot, error) {
	if !incidentIDPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid incident ID")
	}
	path := filepath.Join(dir, id+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("incident must be a regular file")
	}
	snapshot, err := readIncident(path)
	if err != nil {
		return nil, err
	}
	if snapshot.ID != id {
		return nil, fmt.Errorf("incident ID does not match its filename")
	}
	return snapshot, nil
}

func replayIncident(snapshot *IncidentSnapshot) IncidentReplay {
	diagnostics := diagnoseIncident(snapshot)
	// Normalize time zones and empty collections through JSON before comparing.
	a, errA := json.Marshal(diagnostics)
	b, errB := json.Marshal(snapshot.Diagnostics)
	var av, bv interface{}
	_ = json.Unmarshal(a, &av)
	_ = json.Unmarshal(b, &bv)
	return IncidentReplay{
		ID:          snapshot.ID,
		CapturedAt:  snapshot.CapturedAt,
		Namespace:   snapshot.Namespace,
		Diagnostics: diagnostics,
		Matches:     errA == nil && errB == nil && reflect.DeepEqual(av, bv),
	}
}

func compareIncidents(before, after *IncidentSnapshot) ([]IncidentChange, error) {
	if before.Namespace != after.Namespace {
		return nil, fmt.Errorf("incidents must cover the same namespace")
	}
	index := func(snapshot *IncidentSnapshot) map[string]PodDiagnostic {
		result := make(map[string]PodDiagnostic)
		for _, diagnostic := range diagnoseIncident(snapshot) {
			result[diagnostic.Namespace+"/"+diagnostic.Name] = diagnostic
		}
		return result
	}
	a, b := index(before), index(after)
	keys := make(map[string]bool)
	for key := range a {
		keys[key] = true
	}
	for key := range b {
		keys[key] = true
	}
	changes := []IncidentChange{}
	for key := range keys {
		old, hadOld := a[key]
		current, hasCurrent := b[key]
		switch {
		case !hadOld:
			changes = append(changes, IncidentChange{Pod: key, Change: "added", After: current.Issues})
		case !hasCurrent:
			changes = append(changes, IncidentChange{Pod: key, Change: "removed", Before: old.Issues})
		case old.Status != current.Status || old.RestartCount != current.RestartCount || !reflect.DeepEqual(old.Issues, current.Issues):
			changes = append(changes, IncidentChange{Pod: key, Change: "changed", Before: old.Issues, After: current.Issues})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Pod < changes[j].Pod })
	return changes, nil
}

func listIncidents(dir string) ([]map[string]interface{}, error) {
	result := []map[string]interface{}{}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !strings.HasSuffix(entry.Name(), ".json") || !incidentIDPattern.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		snapshot, err := loadIncident(dir, id)
		if err != nil {
			return nil, err
		}
		result = append(result, map[string]interface{}{
			"id":          snapshot.ID,
			"captured_at": snapshot.CapturedAt,
			"namespace":   snapshot.Namespace,
			"pod_count":   len(snapshot.Pods),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i]["captured_at"].(time.Time).After(result[j]["captured_at"].(time.Time))
	})
	return result, nil
}

func incidentResult(value interface{}, err error) (*mcp.CallToolResult, error) {
	if err == nil {
		var data []byte
		data, err = json.MarshalIndent(value, "", "  ")
		if err == nil {
			return mcp.NewToolResultText(string(data)), nil
		}
	}
	return mcp.NewToolResultError(err.Error()), nil
}

func registerIncidentTools(s *server.MCPServer, diagnostics *K8sDiagnosticsServer) {
	type handler func(context.Context, mcp.CallToolRequest, string) (interface{}, error)
	add := func(tool mcp.Tool, fn handler) {
		s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			dir, err := incidentDir()
			if err != nil {
				return incidentResult(nil, err)
			}
			return incidentResult(fn(ctx, req, dir))
		})
	}

	add(mcp.NewTool("record_incident",
		mcp.WithDescription("Save a redacted snapshot of pod diagnostics and events to local disk for later offline replay"),
		mcp.WithString("namespace", mcp.Description("Namespace to record; use all for every namespace (default: default)")),
	), func(ctx context.Context, req mcp.CallToolRequest, dir string) (interface{}, error) {
		snapshot, err := diagnostics.recordIncident(ctx, dir, req.GetString("namespace", "default"))
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{
			"id": snapshot.ID, "captured_at": snapshot.CapturedAt,
			"namespace": snapshot.Namespace, "pod_count": len(snapshot.Pods),
		}, nil
	})

	add(mcp.NewTool("list_incidents", mcp.WithDescription("List locally recorded incidents, newest first")),
		func(ctx context.Context, req mcp.CallToolRequest, dir string) (interface{}, error) {
			return listIncidents(dir)
		})

	add(mcp.NewTool("replay_incident",
		mcp.WithDescription("Rerun diagnostics on a saved incident without contacting the cluster"),
		mcp.WithString("id", mcp.Required(), mcp.Description("Incident ID")),
	), func(ctx context.Context, req mcp.CallToolRequest, dir string) (interface{}, error) {
		id, err := req.RequireString("id")
		if err != nil {
			return nil, err
		}
		snapshot, err := loadIncident(dir, id)
		if err != nil {
			return nil, err
		}
		return replayIncident(snapshot), nil
	})

	add(mcp.NewTool("compare_incidents",
		mcp.WithDescription("Compare two saved incidents to identify new, changed, resolved, added, or removed pod problems"),
		mcp.WithString("before_id", mcp.Required(), mcp.Description("Earlier incident ID")),
		mcp.WithString("after_id", mcp.Required(), mcp.Description("Later incident ID")),
	), func(ctx context.Context, req mcp.CallToolRequest, dir string) (interface{}, error) {
		beforeID, err := req.RequireString("before_id")
		if err != nil {
			return nil, err
		}
		afterID, err := req.RequireString("after_id")
		if err != nil {
			return nil, err
		}
		before, err := loadIncident(dir, beforeID)
		if err != nil {
			return nil, err
		}
		after, err := loadIncident(dir, afterID)
		if err != nil {
			return nil, err
		}
		return compareIncidents(before, after)
	})
}

func runOfflineReplay(path string) error {
	snapshot, err := readIncident(path)
	if err != nil {
		return err
	}
	result := replayIncident(snapshot)
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		return err
	}
	if !result.Matches {
		return fmt.Errorf("replayed diagnostics differ from the recorded diagnostics")
	}
	return nil
}
