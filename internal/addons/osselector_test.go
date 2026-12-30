package addons

import (
	"bytes"
	"io"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const osLabel = "kubernetes.io/os"

func nested(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		next, _ := m[p].(map[string]any)
		if next == nil {
			return nil
		}
		m = next
	}
	return m
}

func TestEveryAddonPodIsPinnedToLinux(t *testing.T) {
	rendered := map[string][]byte{
		"coredns":    RenderCoreDNS(),
		"local-path": RenderLocalPath(),
		"cilium":     FillAPIServer(RenderCilium(false, CiliumSettings{}), APIServer{Host: "10.0.0.1"}),
		"dashboard":  RenderDashboard(DashboardSettings{NodePort: DefaultDashboardPort}),
	}
	for name, data := range rendered {
		workloads, helpers := 0, 0
		dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			var obj map[string]any
			if err := dec.Decode(&obj); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: decode: %v", name, err)
			}
			kind, _ := obj["kind"].(string)
			objName, _ := nested(obj, "metadata")["name"].(string)
			switch kind {
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				workloads++
				if got := nested(obj, "spec", "template", "spec", "nodeSelector")[osLabel]; got != "linux" {
					t.Errorf("%s: %s %s: nodeSelector[%s] = %v, want linux", name, kind, objName, osLabel, got)
				}
			case "ConfigMap":
				helper, ok := nested(obj, "data")["helperPod.yaml"].(string)
				if !ok {
					continue
				}
				helpers++
				var pod map[string]any
				if err := yaml.Unmarshal([]byte(helper), &pod); err != nil {
					t.Fatalf("%s: ConfigMap %s: helperPod.yaml: %v", name, objName, err)
				}
				if got := nested(pod, "spec", "nodeSelector")[osLabel]; got != "linux" {
					t.Errorf("%s: ConfigMap %s: helper pod nodeSelector[%s] = %v, want linux", name, objName, osLabel, got)
				}
			}
		}
		if workloads == 0 {
			t.Errorf("%s: no workload found; the manifest changed shape", name)
		}
		if name == "local-path" && helpers != 1 {
			t.Errorf("local-path: found %d helper pod templates, want 1", helpers)
		}
	}
}
