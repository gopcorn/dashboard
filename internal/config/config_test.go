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

func TestFeatureLogs(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "tok")
	if err := os.WriteFile(tok, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(kernel, feature string) ([]Kernel, error) {
		f := filepath.Join(dir, "k.yaml")
		text := "kernels:\n  - name: k\n    token: t\n" + kernel + "    feature_logs:\n" + feature
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadKernels(func(k string) string { return map[string]string{"DASHBOARD_KERNELS_FILE": f}[k] })
	}
	ks, err := load("    url: https://k:1\n", "      - url: https://f:9191/\n        token_file: "+tok+"\n")
	if err != nil || len(ks[0].FeatureLogs) != 1 || ks[0].FeatureLogs[0].URL != "https://f:9191" || ks[0].FeatureLogs[0].Token != "from-file" {
		t.Errorf("%+v %v", ks, err)
	}
	if _, err := load("    url: http://k:1\n    insecure_plain_http: true\n", "      - {url: \"http://f:9191\", token: x}\n"); err != nil {
		t.Errorf("plain http in development: %v", err)
	}
	for feature, want := range map[string]string{
		"      - {url: \"http://f:9191\", token: x}\n": "must start with https://",
		"      - {url: \"https://f:9191\"}\n":          "has no token",
	} {
		if _, err := load("    url: https://k:1\n", feature); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", feature, err, want)
		}
	}
}
