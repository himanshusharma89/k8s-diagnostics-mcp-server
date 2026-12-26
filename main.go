package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

type K8sDiagnosticsServer struct {
	clientset kubernetes.Interface
}

type PodDiagnostic struct {
	Name         string            `json:"name"`
	Namespace    string            `json:"namespace"`
	Status       string            `json:"status"`
	RestartCount int32             `json:"restart_count"`
	Issues       []string          `json:"issues"`
	Suggestions  []string          `json:"suggestions"`
	Events       []string          `json:"recent_events"`
	Resources    map[string]string `json:"resources"`
	CreatedAt    time.Time         `json:"created_at"`
}

type ClusterHealth struct {
	NodeCount       int                    `json:"node_count"`
	HealthyNodes    int                    `json:"healthy_nodes"`
	NamespaceCount  int                    `json:"namespace_count"`
	PodIssues       []PodDiagnostic        `json:"pod_issues"`
	ResourceUsage   map[string]interface{} `json:"resource_usage"`
	Recommendations []string               `json:"recommendations"`
	Timestamp       time.Time              `json:"timestamp"`
}

type LogAnalysis struct {
	PodName      string   `json:"pod_name"`
	Namespace    string   `json:"namespace"`
	LogLines     int      `json:"log_lines"`
	ErrorsFound  []string `json:"errors_found"`
	Suggestions  []string `json:"suggestions"`
	ErrorCount   int      `json:"error_count"`
	WarningCount int      `json:"warning_count"`
}

// PodResourceInfo holds resource usage and status info for a pod
type PodResourceInfo struct {
	Name              string `json:"name"`
	Namespace         string `json:"namespace"`
	CPURequest        string `json:"cpu_request"`
	MemoryRequest     string `json:"memory_request"`
	CPULimit          string `json:"cpu_limit"`
	MemoryLimit       string `json:"memory_limit"`
	RestartCount      int32  `json:"restart_count"`
	Status            string `json:"status"`
	HasResourceIssues bool   `json:"has_resource_issues"`
}

func NewK8sDiagnosticsServer() (*K8sDiagnosticsServer, error) {
	var config *rest.Config
	var err error

	// Try in-cluster config first
	config, err = rest.InClusterConfig()
	if err != nil {
		// Fall back to kubeconfig
		var kubeconfig string
		if home := homedir.HomeDir(); home != "" {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
		if kubeconfigEnv := os.Getenv("KUBECONFIG"); kubeconfigEnv != "" {
			kubeconfig = kubeconfigEnv
		}

		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create kubernetes config: %w", err)
		}
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	return &K8sDiagnosticsServer{clientset: clientset}, nil
}
