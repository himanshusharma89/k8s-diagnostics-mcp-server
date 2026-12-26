package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func runMCPServer() {
	s := server.NewMCPServer(
		"K8s Diagnostics MCP Server",
		"1.0.0",
		server.WithToolCapabilities(false),
		server.WithRecovery(),
	)

	diagnostics, err := NewK8sDiagnosticsServer()
	if err != nil {
		log.Fatalf("Failed to create diagnostics server: %v", err)
	}

	// Tool: Diagnose Pod
	diagnosePodTool := mcp.NewTool("diagnose_pod",
		mcp.WithDescription("Diagnose issues with a specific Kubernetes pod"),
		mcp.WithString("namespace", mcp.Description("Namespace of the pod (default: default)")),
		mcp.WithString("pod_name", mcp.Required(), mcp.Description("Name of the pod")),
	)

	s.AddTool(diagnosePodTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "default")
		podName, err := req.RequireString("pod_name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		result, err := diagnostics.diagnosePod(ctx, namespace, podName)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to diagnose pod", err), nil
		}

		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Analyze cluster health
	analyzeClusterTool := mcp.NewTool("analyze_cluster_health",
		mcp.WithDescription("Analyze overall cluster health and identify issues"),
	)

	s.AddTool(analyzeClusterTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, err := diagnostics.analyzeClusterHealth(ctx)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("cluster health analysis failed", err), nil
		}
		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Get workload recommendations
	recommendTool := mcp.NewTool("get_workload_recommendations",
		mcp.WithDescription("Get optimization recommendations for workloads in a namespace"),
		mcp.WithString("namespace", mcp.Description("Namespace to scan (default: default)")),
	)

	s.AddTool(recommendTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "default")
		result, err := diagnostics.getWorkloadRecommendations(ctx, namespace)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("recommendation generation failed", err), nil
		}
		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Analyze pod logs
	analyzePodLogsTool := mcp.NewTool("analyze_pod_logs",
		mcp.WithDescription("Get and analyze pod logs for common error patterns"),
		mcp.WithString("namespace", mcp.Description("Kubernetes namespace (default: default)")),
		mcp.WithString("pod_name", mcp.Required(), mcp.Description("Name of the pod")),
		mcp.WithString("container", mcp.Description("Container name (optional)")),
		mcp.WithNumber("lines", mcp.Description("Number of log lines to retrieve (default: 100)")),
	)

	s.AddTool(analyzePodLogsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "default")
		podName, err := req.RequireString("pod_name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		container := req.GetString("container", "")
		lines := int64(req.GetInt("lines", 100))
		if lines <= 0 {
			lines = 100
		}

		result, err := diagnostics.analyzePodLogs(ctx, namespace, podName, container, lines)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("log analysis failed", err), nil
		}

		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: List pods in namespace
	listPodsTool := mcp.NewTool("list_pods",
		mcp.WithDescription("List all pods in a namespace with their status"),
		mcp.WithString("namespace", mcp.Description("Namespace to list pods from (default: default)")),
		mcp.WithBoolean("show_system", mcp.Description("Include system namespaces (default: false)")),
	)

	s.AddTool(listPodsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "default")
		showSystem := req.GetBool("show_system", false)

		var pods *corev1.PodList
		var err error

		if namespace == "all" || showSystem {
			pods, err = diagnostics.clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		} else {
			pods, err = diagnostics.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
		}

		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to list pods", err), nil
		}

		type PodInfo struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
			Status    string `json:"status"`
			Ready     string `json:"ready"`
			Restarts  int32  `json:"restarts"`
			Age       string `json:"age"`
		}

		var podList []PodInfo
		for _, pod := range pods.Items {
			// Skip system namespaces unless explicitly requested
			if !showSystem && (strings.HasPrefix(pod.Namespace, "kube-") ||
				pod.Namespace == "kube-system" || pod.Namespace == "kube-public" ||
				pod.Namespace == "kube-node-lease") {
				continue
			}

			readyCount := 0
			totalCount := len(pod.Status.ContainerStatuses)
			restarts := int32(0)

			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Ready {
					readyCount++
				}
				restarts += cs.RestartCount
			}

			age := time.Since(pod.CreationTimestamp.Time).Truncate(time.Second).String()

			podList = append(podList, PodInfo{
				Name:      pod.Name,
				Namespace: pod.Namespace,
				Status:    string(pod.Status.Phase),
				Ready:     fmt.Sprintf("%d/%d", readyCount, totalCount),
				Restarts:  restarts,
				Age:       age,
			})
		}

		result := map[string]interface{}{
			"namespace": namespace,
			"pod_count": len(podList),
			"pods":      podList,
		}

		jsonBytes, _ := json.MarshalIndent(result, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Find problematic pods
	findProblematicTool := mcp.NewTool("find_problematic_pods",
		mcp.WithDescription("Find and diagnose pods with issues (failing, restarting, not ready, etc.)"),
		mcp.WithString("namespace", mcp.Description("Namespace to search (default: all non-system namespaces)")),
		mcp.WithString("criteria", mcp.Description("Type of problems to find: failing, restarting, not-ready, resource-issues, image-issues, or all (default: all)")),
	)

	s.AddTool(findProblematicTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "")
		criteria := req.GetString("criteria", "all")

		result, err := diagnostics.findProblematicPods(ctx, namespace, criteria)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to find problematic pods", err), nil
		}

		response := map[string]interface{}{
			"search_criteria":  criteria,
			"namespace":        namespace,
			"problem_count":    len(result),
			"problematic_pods": result,
		}

		jsonBytes, _ := json.MarshalIndent(response, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Search pods by pattern
	searchPodsTool := mcp.NewTool("search_pods",
		mcp.WithDescription("Search for pods by name pattern, namespace, or labels and get their diagnostics"),
		mcp.WithString("pattern", mcp.Required(), mcp.Description("Search pattern (pod name, namespace, or label value)")),
		mcp.WithString("namespace", mcp.Description("Namespace to search (default: all non-system namespaces)")),
	)

	s.AddTool(searchPodsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		pattern, err := req.RequireString("pattern")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		namespace := req.GetString("namespace", "")

		result, err := diagnostics.searchPods(ctx, pattern, namespace)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("pod search failed", err), nil
		}

		response := map[string]interface{}{
			"search_pattern": pattern,
			"namespace":      namespace,
			"matches_found":  len(result),
			"matching_pods":  result,
		}

		jsonBytes, _ := json.MarshalIndent(response, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Get resource usage overview
	resourceUsageTool := mcp.NewTool("get_resource_usage",
		mcp.WithDescription("Get resource usage overview for pods to identify resource-related issues"),
		mcp.WithString("namespace", mcp.Description("Namespace to analyze (default: all non-system namespaces)")),
		mcp.WithString("sort_by", mcp.Description("Sort results by: restarts, cpu, memory (default: restarts)")),
	)

	s.AddTool(resourceUsageTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		namespace := req.GetString("namespace", "")
		sortBy := req.GetString("sort_by", "restarts")

		result, err := diagnostics.getResourceUsage(ctx, namespace, sortBy)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("resource usage analysis failed", err), nil
		}

		response := map[string]interface{}{
			"namespace":      namespace,
			"sort_by":        sortBy,
			"pod_count":      len(result),
			"resource_usage": result,
		}

		jsonBytes, _ := json.MarshalIndent(response, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	// Tool: Quick cluster triage
	triageTool := mcp.NewTool("quick_triage",
		mcp.WithDescription("Perform quick cluster triage to identify immediate issues across all namespaces"),
	)

	s.AddTool(triageTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Get cluster health
		clusterHealth, err := diagnostics.analyzeClusterHealth(ctx)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("cluster health check failed", err), nil
		}

		// Find critical issues
		criticalPods, err := diagnostics.findProblematicPods(ctx, "", "failing")
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to find critical pods", err), nil
		}

		// Find high restart pods
		restartingPods, err := diagnostics.findProblematicPods(ctx, "", "restarting")
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to find restarting pods", err), nil
		}

		response := map[string]interface{}{
			"timestamp":       time.Now(),
			"cluster_health":  clusterHealth,
			"critical_pods":   criticalPods,
			"restarting_pods": restartingPods,
			"immediate_actions": []string{
				"Check critical/failing pods first",
				"Investigate high restart count pods",
				"Review cluster resource availability",
				"Check node health status",
			},
		}

		jsonBytes, _ := json.MarshalIndent(response, "", "  ")
		return mcp.NewToolResultText(string(jsonBytes)), nil
	})

	registerIncidentTools(s, diagnostics)

	// Add comprehensive troubleshooting guide resource
	troubleshootingGuide := `# Kubernetes Diagnostics MCP Server Guide

This MCP server provides comprehensive Kubernetes cluster diagnostics and troubleshooting capabilities.

## Available Tools

### 1. diagnose_pod
Performs detailed analysis of a specific pod including:
- Container status and restart counts
- Resource configuration
- Recent events
- Common issues and suggestions

**Usage:** Provide namespace and pod_name

### 2. analyze_cluster_health
Provides cluster-wide health analysis including:
- Node status and health
- Namespace and pod statistics
- Problem pod identification
- Resource usage metrics
- Recommendations for cluster improvements

### 3. get_workload_recommendations
Analyzes workloads (deployments) for best practices:
- Resource requests and limits
- Replica counts for HA
- Health probe configurations
- Security and reliability recommendations

### 4. analyze_pod_logs
Advanced log analysis with pattern detection:
- Error pattern identification
- Warning detection
- Contextual suggestions
- Statistical analysis of log issues

### 5. list_pods
Lists pods with status information:
- Pod status and readiness
- Restart counts
- Age information
- Namespace filtering

### 6. find_problematic_pods
Finds pods with specific issues:
- Failing pods
- Restarting pods
- Not ready pods
- Resource-related issues
- Image pull issues
- All problematic pods
- Provides diagnostics for identified pods

### 7. search_pods
Searches for pods by name pattern, namespace, or labels:
- Find pods matching a specific name or label
- Get diagnostics for matching pods

### 8. get_resource_usage
Analyzes resource usage across pods:
- CPU and memory requests/limits
- Restart counts
- Resource issues detection
- Sorting options for resource usage

### 9. quick_triage
Performs quick cluster triage:
- Cluster health overview
- Critical/failing pod identification
- High restart pod detection
- Immediate actions for cluster issues

## Integration with Other MCP Servers

This server is designed to work alongside:
- **Filesystem MCP Server**: For reading issue reports and saving diagnostic results
- **GitHub MCP Server**: For creating issues from diagnostic reports

## Common Troubleshooting Patterns

### High Restart Count
1. Use diagnose_pod to identify the problematic pod
2. Use analyze_pod_logs to examine error patterns
3. Check resource limits and requests
4. Review recent events for context

### Cluster Performance Issues
1. Use analyze_cluster_health for overview
2. Use get_workload_recommendations for optimization
3. Check node health and resource allocation
4. Identify problematic workloads

### Application Errors
1. Use analyze_pod_logs for detailed error analysis
2. Cross-reference with pod diagnostic information
3. Check networking and permissions
4. Review resource constraints

## Best Practices

- Always start with cluster health analysis
- Use pod diagnostics for specific issues
- Combine log analysis with diagnostic data
- Save diagnostic reports for tracking
- Create GitHub issues for follow-up actions
`

	guideResource := mcp.NewResource("k8s://diagnostics/guide",
		"Comprehensive Kubernetes diagnostics guide",
		mcp.WithMIMEType("text/markdown"))

	s.AddResource(guideResource, func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:      request.Params.URI,
				MIMEType: "text/markdown",
				Text:     troubleshootingGuide,
			},
		}, nil
	})

	if err := server.ServeStdio(s); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
