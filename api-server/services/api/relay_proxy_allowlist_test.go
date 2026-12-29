package api

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRefuseRelayProxyAction(t *testing.T) {
	req := func(actionName string, params map[string]any) *relayProxyRequest {
		return &relayProxyRequest{Body: map[string]any{"action_name": actionName, "action_params": params}}
	}
	nodePool := map[string]any{"metadata": map[string]any{"name": "np"}, "spec": map[string]any{}}
	deployment := map[string]any{"kind": "Deployment", "spec": map[string]any{}}

	cases := []struct {
		name       string
		actionName string
		params     map[string]any
		refuse     bool
	}{
		{"ui read", "get_resource", map[string]any{"resource_type": "services"}, false},
		{"ui logs", relayKubectlAction, map[string]any{"kind": "pod"}, false},
		{"ui write", "replace_workload", map[string]any{"kind": "Deployment"}, false},
		{"pod script run", "pod_script_run_enricher", map[string]any{"image": "busybox"}, true},
		{"pod bash", "pod_bash_enricher", nil, true},
		{"pod profiler", "pod_profiler", nil, true},
		{"read action the UI never sends", "metrics", nil, true},
		{"empty", "", nil, true},
		{"create nodepool", "create_workload", map[string]any{"kind": "NodePool", "nodepool": nodePool}, false},
		{"create nodeclass lower case", "create_workload", map[string]any{"kind": "ec2nodeclass"}, false},
		{"create aks nodeclass", "create_workload", map[string]any{"kind": "AKSNodeClass"}, false},
		{"create deployment", "create_workload", map[string]any{"kind": "Deployment", "deployment": deployment}, true},
		{"create pod", "create_workload", map[string]any{"kind": "pod"}, true},
		{"create no kind", "create_workload", map[string]any{"body": nodePool}, true},
		{"create nodepool kind with a deployment manifest", "create_workload",
			map[string]any{"kind": "NodePool", "body": deployment}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseRelayProxyAction("request", tc.actionName, req(tc.actionName, tc.params))
			if (err != nil) != tc.refuse {
				t.Fatalf("refuseRelayProxyAction(%q) err = %v, want refused=%v", tc.actionName, err, tc.refuse)
			}
		})
	}
}

// unmountedRelayUI are OSS screens no page imports. Their actions stay refused;
// mounting one means adding its actions to relayProxyActionNames and removing it here.
var unmountedRelayUI = map[string]bool{
	"KubernetesAlertSilencer.tsx":       true,
	"KubernetesSilenceAlertListing.tsx": true,
	"KubernetesMonitoringView.tsx":      true,
}

// TestRelayProxyActionNamesMatchUI ties relayProxyActionNames to the UI: every
// action_name a relayForwardRequest caller sends must be allowlisted (or the UI
// feature silently stops working), and each must be a literal so it can be
// checked here.
func TestRelayProxyActionNamesMatchUI(t *testing.T) {
	appSrc := filepath.Join("..", "..", "..", "app", "src")
	if _, err := os.Stat(appSrc); err != nil {
		t.Skipf("app sources not present: %v", err)
	}
	actionNameRe := regexp.MustCompile(`action_name:\s*([^,\n]+)`)
	literalRe := regexp.MustCompile("['\"`]([a-z0-9_]+)['\"`]")
	seen := map[string]bool{}
	err := filepath.WalkDir(appSrc, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "__tests__" || d.Name() == "api1" {
				return filepath.SkipDir
			}
			return nil
		}
		if unmountedRelayUI[d.Name()] {
			return nil
		}
		if ext := filepath.Ext(path); ext != ".js" && ext != ".jsx" && ext != ".ts" && ext != ".tsx" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(raw)
		if !strings.Contains(src, "relayForwardRequest") {
			return nil
		}
		for _, m := range actionNameRe.FindAllStringSubmatch(src, -1) {
			literals := literalRe.FindAllStringSubmatch(m[1], -1)
			if len(literals) == 0 {
				t.Errorf("%s: action_name %q is not a string literal; the relay proxy allowlist cannot check it", path, strings.TrimSpace(m[1]))
			}
			for _, l := range literals {
				seen[l[1]] = true
				if !relayProxyActionNames[l[1]] {
					t.Errorf("%s sends action_name %q, which relayProxyActionNames does not allow", path, l[1])
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range relayProxyActionNames {
		if !seen[name] {
			t.Errorf("relayProxyActionNames allows %q, but no UI relay call sends it; drop it", name)
		}
	}
}
