package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (s *K8sDiagnosticsServer) diagnosePod(ctx context.Context, namespace, podName string) (*PodDiagnostic, error) {
	pod, err := s.clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	// Get recent events
	events, err := s.clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s", podName),
	})
	var items []corev1.Event
	if err == nil {
		items = events.Items
	}
	return diagnosePodSnapshot(pod, items, time.Now()), nil
}

func diagnosePodSnapshot(pod *corev1.Pod, events []corev1.Event, now time.Time) *PodDiagnostic {
	diagnostic := &PodDiagnostic{
		Name:        pod.Name,
		Namespace:   pod.Namespace,
		Status:      string(pod.Status.Phase),
		Issues:      []string{},
		Suggestions: []string{},
		Resources:   make(map[string]string),
		CreatedAt:   now,
	}

	// Analyze container statuses
	for _, containerStatus := range pod.Status.ContainerStatuses {
		diagnostic.RestartCount += containerStatus.RestartCount

		if containerStatus.RestartCount > 5 {
			diagnostic.Issues = append(diagnostic.Issues,
				fmt.Sprintf("Container %s has high restart count: %d",
					containerStatus.Name, containerStatus.RestartCount))
			diagnostic.Suggestions = append(diagnostic.Suggestions,
				"Check container logs and resource limits")
		}

		if !containerStatus.Ready {
			diagnostic.Issues = append(diagnostic.Issues,
				fmt.Sprintf("Container %s is not ready", containerStatus.Name))
		}

		// Check waiting state
		if containerStatus.State.Waiting != nil {
			reason := containerStatus.State.Waiting.Reason
			diagnostic.Issues = append(diagnostic.Issues,
				fmt.Sprintf("Container %s is waiting: %s", containerStatus.Name, reason))

			switch reason {
			case "ImagePullBackOff", "ErrImagePull":
				diagnostic.Suggestions = append(diagnostic.Suggestions,
					"Check image name, registry credentials, and network connectivity")
			case "CrashLoopBackOff":
				diagnostic.Suggestions = append(diagnostic.Suggestions,
					"Check application logs and startup configuration")
			}
		}
	}

	// Check resource requests/limits
	for _, container := range pod.Spec.Containers {
		if container.Resources.Requests == nil && container.Resources.Limits == nil {
			diagnostic.Issues = append(diagnostic.Issues,
				fmt.Sprintf("Container %s has no resource requests/limits", container.Name))
			diagnostic.Suggestions = append(diagnostic.Suggestions,
				"Set appropriate resource requests and limits")
		}

		// Store resource information
		if container.Resources.Requests != nil {
			if cpu := container.Resources.Requests.Cpu(); cpu != nil {
				diagnostic.Resources[container.Name+"_cpu_request"] = cpu.String()
			}
			if memory := container.Resources.Requests.Memory(); memory != nil {
				diagnostic.Resources[container.Name+"_memory_request"] = memory.String()
			}
		}
	}

	for _, status := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		terminated := status.State.Terminated
		if terminated == nil {
			terminated = status.LastTerminationState.Terminated
		}
		if terminated != nil && terminated.Reason == "OOMKilled" {
			diagnostic.Issues = append(diagnostic.Issues, fmt.Sprintf("Container %s was terminated: OOMKilled", status.Name))
			diagnostic.Suggestions = append(diagnostic.Suggestions, "Check memory usage and memory limits for this container")
		}
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if waiting := status.State.Waiting; waiting != nil && waiting.Reason != "PodInitializing" {
			diagnostic.Issues = append(diagnostic.Issues, fmt.Sprintf("Init container %s is waiting: %s", status.Name, waiting.Reason))
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			diagnostic.Issues = append(diagnostic.Issues, fmt.Sprintf("Pod cannot be scheduled: %s %s", condition.Reason, condition.Message))
			diagnostic.Suggestions = append(diagnostic.Suggestions, "Check node capacity, scheduling constraints, taints, and persistent volume availability")
		}
	}
	if pod.Status.Phase == corev1.PodFailed {
		diagnostic.Issues = append(diagnostic.Issues, strings.TrimSpace(fmt.Sprintf("Pod failed: %s %s", pod.Status.Reason, pod.Status.Message)))
	}

	for _, event := range events {
		if event.InvolvedObject.Name != "" && event.InvolvedObject.Name != pod.Name {
			continue
		}
		if event.InvolvedObject.Kind != "" && event.InvolvedObject.Kind != "Pod" {
			continue
		}
		if event.InvolvedObject.UID != "" && pod.UID != "" && event.InvolvedObject.UID != pod.UID {
			continue
		}
		timestamp := event.LastTimestamp.Time
		if timestamp.IsZero() {
			timestamp = event.EventTime.Time
		}
		if timestamp.IsZero() {
			timestamp = event.CreationTimestamp.Time
		}
		if !timestamp.IsZero() && now.Sub(timestamp) < 24*time.Hour {
			diagnostic.Events = append(diagnostic.Events,
				fmt.Sprintf("%s: %s (%s)", event.Reason, event.Message, timestamp.Format(time.RFC3339)))
		}
	}
	return diagnostic
}

func (s *K8sDiagnosticsServer) analyzeClusterHealth(ctx context.Context) (*ClusterHealth, error) {
	health := &ClusterHealth{
		PodIssues:       []PodDiagnostic{},
		ResourceUsage:   make(map[string]interface{}),
		Recommendations: []string{},
		Timestamp:       time.Now(),
	}

	// Get node information
	nodes, err := s.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	health.NodeCount = len(nodes.Items)
	unhealthyNodes := []string{}

	for _, node := range nodes.Items {
		ready := false
		for _, condition := range node.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready = true
				break
			}
		}
		if ready {
			health.HealthyNodes++
		} else {
			unhealthyNodes = append(unhealthyNodes, node.Name)
		}
	}

	// Get namespace count
	namespaces, err := s.clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err == nil {
		health.NamespaceCount = len(namespaces.Items)
	}

	// Find problematic pods across all namespaces
	pods, err := s.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	problemPods := 0
	totalPods := 0

	for _, pod := range pods.Items {
		// Skip completed jobs and succeeded pods
		if pod.Status.Phase == "Succeeded" {
			continue
		}

		totalPods++
		hasIssues := false

		for _, containerStatus := range pod.Status.ContainerStatuses {
			if containerStatus.RestartCount > 3 || !containerStatus.Ready {
				hasIssues = true
				break
			}
		}

		if pod.Status.Phase != "Running" && pod.Status.Phase != "Succeeded" {
			hasIssues = true
		}

		if hasIssues {
			diagnostic, err := s.diagnosePod(ctx, pod.Namespace, pod.Name)
			if err == nil {
				health.PodIssues = append(health.PodIssues, *diagnostic)
				problemPods++
			}
		}
	}

	// Add resource usage statistics
	problemPercentage := 0.0
	if totalPods > 0 {
		problemPercentage = float64(problemPods) / float64(totalPods) * 100
	}
	health.ResourceUsage["total_pods"] = totalPods
	health.ResourceUsage["problem_pods"] = problemPods
	health.ResourceUsage["problem_percentage"] = problemPercentage

	// Generate recommendations
	if health.NodeCount > 0 && float64(health.HealthyNodes)/float64(health.NodeCount) < 0.8 {
		health.Recommendations = append(health.Recommendations,
			fmt.Sprintf("Cluster has %d unhealthy nodes: %s",
				len(unhealthyNodes), strings.Join(unhealthyNodes, ", ")))
	}

	if problemPods > 10 {
		health.Recommendations = append(health.Recommendations,
			"High number of problematic pods detected - investigate cluster resource constraints")
	}

	if problemPercentage > 20 {
		health.Recommendations = append(health.Recommendations,
			"More than 20% of pods have issues - consider cluster-wide investigation")
	}

	return health, nil
}

func (s *K8sDiagnosticsServer) analyzePodLogs(ctx context.Context, namespace, podName, container string, lines int64) (*LogAnalysis, error) {
	logOptions := &corev1.PodLogOptions{
		TailLines: &lines,
	}
	if container != "" {
		logOptions.Container = container
	}

	logs, err := s.clientset.CoreV1().Pods(namespace).GetLogs(podName, logOptions).Do(ctx).Raw()
	if err != nil {
		return nil, fmt.Errorf("failed to get logs: %w", err)
	}

	logText := string(logs)
	logLines := strings.Split(logText, "\n")

	analysis := &LogAnalysis{
		PodName:     podName,
		Namespace:   namespace,
		LogLines:    len(logLines),
		ErrorsFound: []string{},
		Suggestions: []string{},
	}

	// Analyze logs for common error patterns
	errorPatterns := []string{
		"error", "fatal", "exception", "panic", "failed", "timeout",
		"connection refused", "permission denied", "out of memory",
		"killed", "segmentation fault", "stack overflow",
	}

	warningPatterns := []string{
		"warning", "warn", "deprecated", "retry", "fallback",
	}

	errorMap := make(map[string]bool)
	suggestionMap := make(map[string]bool)

	for _, line := range logLines {
		lowerLine := strings.ToLower(line)

		// Check for errors
		for _, pattern := range errorPatterns {
			if strings.Contains(lowerLine, pattern) {
				if !errorMap[line] {
					analysis.ErrorsFound = append(analysis.ErrorsFound, line)
					analysis.ErrorCount++
					errorMap[line] = true
				}

				// Add specific suggestions
				var suggestion string
				switch pattern {
				case "out of memory":
					suggestion = "Consider increasing memory limits or optimizing application memory usage"
				case "connection refused":
					suggestion = "Check network policies, service configurations, and target service availability"
				case "permission denied":
					suggestion = "Review RBAC permissions and file system permissions"
				case "timeout":
					suggestion = "Check network connectivity and increase timeout values if appropriate"
				case "killed":
					suggestion = "Pod may have been killed due to resource limits (OOMKilled) - check resource usage"
				case "segmentation fault":
					suggestion = "Application crash detected - review application code and dependencies"
				}

				if suggestion != "" && !suggestionMap[suggestion] {
					analysis.Suggestions = append(analysis.Suggestions, suggestion)
					suggestionMap[suggestion] = true
				}
				break
			}
		}

		// Check for warnings
		for _, pattern := range warningPatterns {
			if strings.Contains(lowerLine, pattern) {
				analysis.WarningCount++
				break
			}
		}
	}

	// Add general suggestions based on error count
	if analysis.ErrorCount > 10 {
		analysis.Suggestions = append(analysis.Suggestions,
			"High error rate detected - consider reviewing application stability")
	}

	if analysis.WarningCount > 5 {
		analysis.Suggestions = append(analysis.Suggestions,
			"Multiple warnings detected - review application configuration")
	}

	return analysis, nil
}

func (s *K8sDiagnosticsServer) getWorkloadRecommendations(ctx context.Context, namespace string) ([]string, error) {
	recommendations := []string{}

	// Check deployments
	deployments, err := s.clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	for _, deployment := range deployments.Items {
		hasLimits := false
		hasRequests := false

		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Resources.Limits != nil {
				hasLimits = true
			}
			if container.Resources.Requests != nil {
				hasRequests = true
			}
		}

		if !hasLimits {
			recommendations = append(recommendations,
				fmt.Sprintf("Deployment %s/%s should have resource limits",
					deployment.Namespace, deployment.Name))
		}

		if !hasRequests {
			recommendations = append(recommendations,
				fmt.Sprintf("Deployment %s/%s should have resource requests",
					deployment.Namespace, deployment.Name))
		}

		// Check replica count
		if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 1 {
			recommendations = append(recommendations,
				fmt.Sprintf("Deployment %s/%s has only 1 replica - consider scaling for HA",
					deployment.Namespace, deployment.Name))
		}

		// Check for missing probes
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.LivenessProbe == nil {
				recommendations = append(recommendations,
					fmt.Sprintf("Container %s in deployment %s/%s missing liveness probe",
						container.Name, deployment.Namespace, deployment.Name))
			}
			if container.ReadinessProbe == nil {
				recommendations = append(recommendations,
					fmt.Sprintf("Container %s in deployment %s/%s missing readiness probe",
						container.Name, deployment.Namespace, deployment.Name))
			}
		}
	}

	return recommendations, nil
}

// Additional exploratory tools to add to the existing K8s diagnostics MCP server
