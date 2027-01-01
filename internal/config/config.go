// Package config reads the settings of the dashboard from environment variables
// and from the file that lists the kernels.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/secrets"
	"go.yaml.in/yaml/v3"
)

// Kernel is one kernel that the dashboard watches.
type Kernel struct {
	Name       string `yaml:"name"`
	URL        string `yaml:"url"`         // the admin address, https://host:port
	Token      string `yaml:"token"`       // an admin token; prefer token_file
	TokenFile  string `yaml:"token_file"`  // a file that holds the admin token
	CAFile     string `yaml:"ca_file"`     // the CA that signed the kernel's certificate
	ClientCert string `yaml:"client_cert"` // the certificate that this dashboard shows to the kernel
	ClientKey  string `yaml:"client_key"`
	Insecure   bool   `yaml:"insecure_plain_http"` // allow http:// (development only)
	// MetricsPath is where the kernel serves its Prometheus text (WithMetricsPath on the kernel).
	// The dashboard reads it once a minute for the latency of each operation. Default /metrics.
	MetricsPath string `yaml:"metrics_path"`
	// FeatureLogs are the features processes of this kernel that serve their own log lines.
	FeatureLogs []FeatureLog `yaml:"feature_logs"`
}

// FeatureLog is a features process that answers GET /admin/logs with its own lines.
type FeatureLog struct {
	URL       string `yaml:"url"`
	Token     string `yaml:"token"`
	TokenFile string `yaml:"token_file"`
}

// Config is everything the dashboard needs to start.
type Config struct {
	Addr        string
	TLSCert     string
	TLSKey      string
	DatabaseURL string
	SecretKey   []byte
	Kernels     []Kernel
	AdminUser   string
	AdminPass   string // used only while the database has no users
	RPID        string // the host name for passkeys, for example dashboard.example.com
	Origin      string // the address people open, for example https://dashboard.example.com
	Dev         bool   // plain HTTP and cookies without the Secure flag
	Trusted     []netip.Prefix
	IdleTimeout time.Duration
	MaxSession  time.Duration
	Blocklist   string
	HistoryOn   bool
	HistoryDays int
	DefaultCA   string
	DefaultCert string
	DefaultKey  string
}

// Load reads the settings. getenv is os.Getenv in production.
func Load(getenv func(string) string) (*Config, error) {
	c := &Config{
		Addr: orDefault(getenv("DASHBOARD_ADDR"), ":8090"), TLSCert: getenv("DASHBOARD_TLS_CERT"), TLSKey: getenv("DASHBOARD_TLS_KEY"),
		DatabaseURL: getenv("DATABASE_URL"), AdminUser: orDefault(getenv("DASHBOARD_ADMIN_USER"), "admin"),
		RPID: getenv("DASHBOARD_RP_ID"), Origin: strings.TrimRight(getenv("DASHBOARD_ORIGIN"), "/"),
		Dev: getenv("DASHBOARD_DEV") == "true", Blocklist: getenv("DASHBOARD_PASSWORD_BLOCKLIST"),
		IdleTimeout: 30 * time.Minute, MaxSession: 12 * time.Hour, HistoryOn: getenv("DASHBOARD_HISTORY") != "off", HistoryDays: 30,
		DefaultCA: getenv("DASHBOARD_KERNEL_CA"), DefaultCert: getenv("DASHBOARD_CLIENT_CERT"), DefaultKey: getenv("DASHBOARD_CLIENT_KEY"),
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, errors.New("DASHBOARD_TLS_CERT and DASHBOARD_TLS_KEY go together")
	}
	if c.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required: the dashboard keeps its users, sessions, kernels and history in PostgreSQL")
	}
	var err error
	if c.IdleTimeout, err = durationEnv(getenv, "DASHBOARD_SESSION_IDLE", c.IdleTimeout); err != nil {
		return nil, err
	}
	if c.MaxSession, err = durationEnv(getenv, "DASHBOARD_SESSION_MAX", c.MaxSession); err != nil {
		return nil, err
	}
	if v := getenv("DASHBOARD_HISTORY_DAYS"); v != "" {
		if c.HistoryDays, err = strconv.Atoi(v); err != nil || c.HistoryDays < 1 || c.HistoryDays > 365 {
			return nil, errors.New("DASHBOARD_HISTORY_DAYS must be 1 to 365")
		}
	}
	keyText, err := secretEnv(getenv, "DASHBOARD_SECRET_KEY")
	if err != nil {
		return nil, err
	}
	if keyText == "" {
		return nil, errors.New("DASHBOARD_SECRET_KEY (or DASHBOARD_SECRET_KEY_FILE) is required: it encrypts the kernel tokens in the database (openssl rand -hex 32)")
	}
	if c.SecretKey, err = secrets.ParseKey(keyText); err != nil {
		return nil, fmt.Errorf("DASHBOARD_SECRET_KEY: %w", err)
	}
	if c.AdminPass, err = secretEnv(getenv, "DASHBOARD_ADMIN_PASSWORD"); err != nil {
		return nil, err
	}
	for _, p := range strings.Split(getenv("DASHBOARD_TRUSTED_PROXIES"), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		pref, err := netip.ParsePrefix(p)
		if err != nil {
			a, err2 := netip.ParseAddr(p)
			if err2 != nil {
				return nil, fmt.Errorf("DASHBOARD_TRUSTED_PROXIES: %q is not an address or a network", p)
			}
			pref = netip.PrefixFrom(a, a.BitLen())
		}
		c.Trusted = append(c.Trusted, pref)
	}
	if c.Kernels, err = loadKernels(getenv); err != nil {
		return nil, err
	}
	if c.Origin == "" && !c.Dev {
		return nil, errors.New("DASHBOARD_ORIGIN is required (for example https://dashboard.example.com): passkeys and the checks on forms use it. For a trial on this computer set DASHBOARD_DEV=true")
	}
	if c.Dev && c.Origin == "" {
		port := c.Addr[strings.LastIndex(c.Addr, ":")+1:]
		c.Origin = "http://localhost:" + port
	}
	if c.RPID == "" {
		c.RPID = hostOf(c.Origin)
	}
	if _, err := netip.ParseAddr(c.RPID); err == nil {
		return nil, fmt.Errorf("passkeys need a host name, not the address %s: open the dashboard by name and set DASHBOARD_ORIGIN (and DASHBOARD_RP_ID if it differs)", c.RPID)
	}
	if !c.Dev && c.TLSCert == "" && !strings.HasPrefix(c.Origin, "https://") {
		return nil, errors.New("the dashboard must be served over HTTPS: set DASHBOARD_TLS_CERT and DASHBOARD_TLS_KEY, or an https:// DASHBOARD_ORIGIN when TLS ends at a proxy")
	}
	return c, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func hostOf(origin string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://")
	if i := strings.IndexAny(s, ":/"); i >= 0 {
		s = s[:i]
	}
	return s
}

func durationEnv(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("%s must be a duration of at least 1m, for example 30m", name)
	}
	return d, nil
}

// secretEnv reads NAME, or the file named by NAME_FILE. The file wins, and its trailing newline is dropped.
func secretEnv(getenv func(string) string, name string) (string, error) {
	if f := getenv(name + "_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return getenv(name), nil
}

type kernelFile struct {
	Kernels []Kernel `yaml:"kernels"`
}

// loadKernels reads DASHBOARD_KERNELS_FILE (YAML) and the list in DASHBOARD_KERNELS
// (name=https://host:port, comma separated; the token of a kernel is in DASHBOARD_KERNEL_TOKEN_<NAME>
// or the file DASHBOARD_KERNEL_TOKEN_<NAME>_FILE, with NAME in capitals and - changed to _).
func loadKernels(getenv func(string) string) ([]Kernel, error) {
	var out []Kernel
	if f := getenv("DASHBOARD_KERNELS_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("DASHBOARD_KERNELS_FILE: %w", err)
		}
		var kf kernelFile
		if err := yaml.Unmarshal(b, &kf); err != nil {
			return nil, fmt.Errorf("DASHBOARD_KERNELS_FILE: %w", err)
		}
		out = append(out, kf.Kernels...)
	}
	for _, item := range strings.Split(getenv("DASHBOARD_KERNELS"), ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, url, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("DASHBOARD_KERNELS: %q must look like name=https://host:port", item)
		}
		out = append(out, Kernel{Name: strings.TrimSpace(name), URL: strings.TrimSpace(url)})
	}
	seen := map[string]bool{}
	for i := range out {
		k := &out[i]
		if !ValidKernelName(k.Name) {
			return nil, fmt.Errorf("kernel name %q must have 1 to 64 letters, digits, . _ or -", k.Name)
		}
		if seen[k.Name] {
			return nil, fmt.Errorf("kernel %q is listed twice", k.Name)
		}
		seen[k.Name] = true
		if !strings.HasPrefix(k.URL, "https://") && !(k.Insecure && strings.HasPrefix(k.URL, "http://")) {
			return nil, fmt.Errorf("kernel %s: the address must start with https:// (set insecure_plain_http: true to allow http:// while developing)", k.Name)
		}
		k.URL = strings.TrimRight(k.URL, "/")
		if k.MetricsPath == "" {
			k.MetricsPath = "/metrics"
		}
		if !strings.HasPrefix(k.MetricsPath, "/") || strings.ContainsAny(k.MetricsPath, " ?#") {
			return nil, fmt.Errorf("kernel %s: metrics_path %q must be a path that starts with /, for example /metrics", k.Name, k.MetricsPath)
		}
		if k.TokenFile != "" {
			b, err := os.ReadFile(k.TokenFile)
			if err != nil {
				return nil, fmt.Errorf("kernel %s: token_file: %w", k.Name, err)
			}
			k.Token = strings.TrimSpace(string(b))
		}
		if k.Token == "" {
			env := "DASHBOARD_KERNEL_TOKEN_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(k.Name))
			t, err := secretEnv(getenv, env)
			if err != nil {
				return nil, err
			}
			k.Token = strings.TrimSpace(t)
		}
		if k.Token == "" {
			return nil, fmt.Errorf("kernel %s has no admin token (token_file, or DASHBOARD_KERNEL_TOKEN_<NAME>)", k.Name)
		}
		for j := range k.FeatureLogs {
			fl := &k.FeatureLogs[j]
			if !strings.HasPrefix(fl.URL, "https://") && !(k.Insecure && strings.HasPrefix(fl.URL, "http://")) {
				return nil, fmt.Errorf("kernel %s: feature_logs: the address must start with https://", k.Name)
			}
			fl.URL = strings.TrimRight(fl.URL, "/")
			if fl.TokenFile != "" {
				b, err := os.ReadFile(fl.TokenFile)
				if err != nil {
					return nil, fmt.Errorf("kernel %s: feature_logs: token_file: %w", k.Name, err)
				}
				fl.Token = strings.TrimSpace(string(b))
			}
			if fl.Token == "" {
				return nil, fmt.Errorf("kernel %s: feature_logs: %s has no token", k.Name, fl.URL)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ValidKernelName accepts 1 to 64 letters, digits, dots, underscores and hyphens.
func ValidKernelName(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
