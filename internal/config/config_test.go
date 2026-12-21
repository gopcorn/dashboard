package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKernelMetricsPath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "kernels.yaml")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"DASHBOARD_KERNELS_FILE": file, "DASHBOARD_KERNELS": "c=https://c:8443", "DASHBOARD_KERNEL_TOKEN_C": "tok-c"}
	getenv := func(k string) string { return env[k] }

	write(`kernels:
  - name: a
    url: https://a:8443
    token: tok-a
  - name: b
    url: https://b:8443
    token: tok-b
    metrics_path: /internal/metrics
`)
	ks, err := loadKernels(getenv)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, k := range ks {
		got[k.Name] = k.MetricsPath
	}
	if got["a"] != "/metrics" || got["b"] != "/internal/metrics" || got["c"] != "/metrics" {
		t.Errorf("metrics paths = %v", got)
	}

	for _, bad := range []string{"metrics", "/metrics?x=1", "/a b"} {
		write("kernels:\n  - name: a\n    url: https://a:8443\n    token: tok-a\n    metrics_path: \"" + bad + "\"\n")
		if _, err := loadKernels(getenv); err == nil || !strings.Contains(err.Error(), "metrics_path") {
			t.Errorf("metrics_path %q: %v", bad, err)
		}
	}
}
