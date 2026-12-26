package main

import (
	"context"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Tool: Find and diagnose problematic pods
func (s *K8sDiagnosticsServer) findProblematicPods(ctx context.Context, namespace string, criteria string) ([]PodDiagnostic, error) {
	var pods *corev1.PodList
	var err error

	if namespace == "" || namespace == "all" {
		pods, err = s.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	} else {
		pods, err = s.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	}

	if err != nil {
		return nil, err
	}

	var problematicPods []PodDiagnostic

	for _, pod := range pods.Items {
		// Skip system namespaces unless specifically requested
		if namespace == "" && (strings.HasPrefix(pod.Namespace, "kube-") ||
			pod.Namespace == "kube-system" || pod.Namespace == "kube-public" ||
			pod.Namespace == "kube-node-lease") {
			continue
		}

		isProblem := false

		switch criteria {
		case "failing", "failed", "error":
			isProblem = pod.Status.Phase == "Failed" || pod.Status.Phase == "Pending"
		case "restarting", "restart":
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.RestartCount > 3 {
					isProblem = true
					break
				}
			}
		case "not-ready", "unready":
			for _, cs := range pod.Status.ContainerStatuses {
				if !cs.Ready {
					isProblem = true
					break
				}
			}
		case "resource-issues":
			// Check for resource-related issues
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil &&
					(strings.Contains(cs.State.Waiting.Reason, "Memory") ||
						strings.Contains(cs.State.Waiting.Reason, "CPU")) {
					isProblem = true
					break
				}
			}
		case "image-issues":
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil &&
					(cs.State.Waiting.Reason == "ImagePullBackOff" ||
						cs.State.Waiting.Reason == "ErrImagePull") {
					isProblem = true
					break
				}
			}
		default: // "all" or any other criteria - find any problematic pods
			isProblem = pod.Status.Phase != "Running" && pod.Status.Phase != "Succeeded"
			if !isProblem {
				for _, cs := range pod.Status.ContainerStatuses {
					if cs.RestartCount > 3 || !cs.Ready {
						isProblem = true
						break
					}
				}
			}
		}

		if isProblem {
			diagnostic, err := s.diagnosePod(ctx, pod.Namespace, pod.Name)
			if err == nil {
				problematicPods = append(problematicPods, *diagnostic)
			}
		}
	}

	return problematicPods, nil
}

// Tool: Search pods by name pattern
func (s *K8sDiagnosticsServer) searchPods(ctx context.Context, namePattern string, namespace string) ([]PodDiagnostic, error) {
	var pods *corev1.PodList
	var err error

	if namespace == "" || namespace == "all" {
		pods, err = s.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	} else {
		pods, err = s.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	}

	if err != nil {
		return nil, err
	}

	var matchingPods []PodDiagnostic
	pattern := strings.ToLower(namePattern)

	for _, pod := range pods.Items {
		// Skip system namespaces unless specifically requested
		if namespace == "" && (strings.HasPrefix(pod.Namespace, "kube-") ||
			pod.Namespace == "kube-system" || pod.Namespace == "kube-public" ||
			pod.Namespace == "kube-node-lease") {
			continue
		}

		podName := strings.ToLower(pod.Name)
		podNamespace := strings.ToLower(pod.Namespace)

		// Match against pod name, namespace, or labels
		if strings.Contains(podName, pattern) ||
			strings.Contains(podNamespace, pattern) {
			diagnostic, err := s.diagnosePod(ctx, pod.Namespace, pod.Name)
			if err == nil {
				matchingPods = append(matchingPods, *diagnostic)
			}
		} else {
			// Check labels
			for key, value := range pod.Labels {
				if strings.Contains(strings.ToLower(key), pattern) ||
					strings.Contains(strings.ToLower(value), pattern) {
					diagnostic, err := s.diagnosePod(ctx, pod.Namespace, pod.Name)
					if err == nil {
						matchingPods = append(matchingPods, *diagnostic)
					}
					break
				}
			}
		}
	}

	return matchingPods, nil
}

// Tool: Get resource usage across pods
func (s *K8sDiagnosticsServer) getResourceUsage(ctx context.Context, namespace string, sortBy string) ([]PodResourceInfo, error) {
	var pods *corev1.PodList
	var err error

	if namespace == "" || namespace == "all" {
		pods, err = s.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	} else {
		pods, err = s.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	}

	if err != nil {
		return nil, err
	}

	var resourceInfo []PodResourceInfo

	for _, pod := range pods.Items {
		// Skip system namespaces unless specifically requested
		if namespace == "" && (strings.HasPrefix(pod.Namespace, "kube-") ||
			pod.Namespace == "kube-system" || pod.Namespace == "kube-public" ||
			pod.Namespace == "kube-node-lease") {
			continue
		}

		info := PodResourceInfo{
			Name:      pod.Name,
			Namespace: pod.Namespace,
			Status:    string(pod.Status.Phase),
		}

		totalRestarts := int32(0)
		hasResourceIssues := false

		// Aggregate resource information from all containers
		for _, container := range pod.Spec.Containers {
			if container.Resources.Requests != nil {
				if cpu := container.Resources.Requests.Cpu(); cpu != nil {
					info.CPURequest += cpu.String() + " "
				}
				if memory := container.Resources.Requests.Memory(); memory != nil {
					info.MemoryRequest += memory.String() + " "
				}
			}
			if container.Resources.Limits != nil {
				if cpu := container.Resources.Limits.Cpu(); cpu != nil {
					info.CPULimit += cpu.String() + " "
				}
				if memory := container.Resources.Limits.Memory(); memory != nil {
					info.MemoryLimit += memory.String() + " "
				}
			}

			// Check if container has no resource configuration
			if container.Resources.Requests == nil && container.Resources.Limits == nil {
				hasResourceIssues = true
			}
		}

		// Get restart count
		for _, cs := range pod.Status.ContainerStatuses {
			totalRestarts += cs.RestartCount

			// Check for resource-related waiting states
			if cs.State.Waiting != nil {
				reason := cs.State.Waiting.Reason
				if strings.Contains(reason, "Memory") || strings.Contains(reason, "CPU") ||
					reason == "OOMKilled" {
					hasResourceIssues = true
				}
			}
		}

		info.RestartCount = totalRestarts
		info.HasResourceIssues = hasResourceIssues

		resourceInfo = append(resourceInfo, info)
	}

	sort.Slice(resourceInfo, func(i, j int) bool {
		a, b := resourceInfo[i], resourceInfo[j]
		var cmp int
		switch sortBy {
		case "cpu":
			cmp = compareResource(b.CPURequest, a.CPURequest)
		case "memory":
			cmp = compareResource(b.MemoryRequest, a.MemoryRequest)
		default:
			cmp = int(b.RestartCount) - int(a.RestartCount)
		}
		if cmp != 0 {
			return cmp < 0
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})

	return resourceInfo, nil
}

// compareResource compares the sums of the per-container quantities.
func compareResource(a, b string) int {
	sum := func(value string) resource.Quantity {
		var total resource.Quantity
		for _, field := range strings.Fields(value) {
			total.Add(resource.MustParse(field))
		}
		return total
	}
	aq, bq := sum(a), sum(b)
	return aq.Cmp(bq)
}
