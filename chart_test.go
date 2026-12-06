package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	yaml "go.yaml.in/yaml/v3"
)

// renderChart renders helm/ with `helm template` and returns the parsed
// documents. It skips (never fails) when the helm binary is missing.
func renderChart(t *testing.T, sets ...string) []map[string]any {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm binary not available; chart rendering tests skipped")
	}
	args := []string{"template", "tunnel", "helm", "--namespace", "ns"}
	for _, s := range sets {
		args = append(args, "--set-string", s)
	}
	cmd := exec.Command(helm, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm template: %v\n%s", err, errb.String())
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(&out)
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func first(v any) map[string]any {
	l := asList(v)
	if len(l) == 0 {
		return map[string]any{}
	}
	return asMap(l[0])
}

func dig(m any, path ...string) any {
	for _, p := range path {
		mm, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		m = mm[p]
	}
	return m
}

func appDeployment(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == "Deployment" {
			return d
		}
	}
	t.Fatal("no Deployment rendered")
	return nil
}

// Pod hardening direction of the platform (and every default template):
// non-root uid/gid, no privilege escalation, drop ALL, seccomp RuntimeDefault,
// read-only root with writable state only on the declared volumes, no API token.
func TestChart_PodHardening(t *testing.T) {
	d := appDeployment(t, renderChart(t))
	pod := asMap(dig(d, "spec", "template", "spec"))
	if pod["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken must be false")
	}
	psc := asMap(pod["securityContext"])
	if psc["runAsNonRoot"] != true || dig(psc, "seccompProfile", "type") != "RuntimeDefault" {
		t.Errorf("pod securityContext must be runAsNonRoot + seccomp RuntimeDefault: %v", psc)
	}
	for _, k := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
		if psc[k] != 1000 {
			t.Errorf("pod securityContext %s = %v, want 1000", k, psc[k])
		}
	}
	c := first(pod["containers"])
	sc := asMap(c["securityContext"])
	if sc["allowPrivilegeEscalation"] != false || sc["readOnlyRootFilesystem"] != true || sc["runAsNonRoot"] != true {
		t.Errorf("container securityContext not hardened: %v", sc)
	}
	if drop, _ := dig(sc, "capabilities", "drop").([]any); len(drop) != 1 || drop[0] != "ALL" {
		t.Errorf("container must drop ALL capabilities: %v", sc["capabilities"])
	}
	if dig(sc, "seccompProfile", "type") != "RuntimeDefault" {
		t.Errorf("container seccomp must be RuntimeDefault")
	}
	mounts := map[string]bool{}
	for _, m := range asList(c["volumeMounts"]) {
		mounts[asMap(m)["mountPath"].(string)] = true
	}
	for _, p := range []string{"/tmp", "/var/lib/moses-tunnel/tsnet"} {
		if !mounts[p] {
			t.Errorf("missing writable mount %s", p)
		}
	}
}

// Every env name exactly once, even when the platform injects the same keys
// under top-level env AND globalEnv (Kubernetes keeps the LAST duplicate).
func TestChart_NoDuplicateEnvNames(t *testing.T) {
	d := appDeployment(t, renderChart(t,
		"env.MOSES_TENANT_ID=t1", "globalEnv.MOSES_TENANT_ID=t1",
		"env.MOSES_EDGE_URL=http://edge", "globalEnv.MOSES_EDGE_URL=http://edge",
		"env.MOSES_BASE_PATH=/apps/t/s", "globalEnv.MOSES_BASE_PATH=/apps/t/s",
		"env.MOSES_APP_HOSTNAME=h.example", "globalEnv.MOSES_APP_HOSTNAME=h.example",
		"globalEnv.MOSES_DEPLOYED=1",
	))
	c := first(dig(d, "spec", "template", "spec", "containers"))
	seen := map[string]int{}
	for _, e := range asList(c["env"]) {
		seen[asMap(e)["name"].(string)]++
	}
	for name, n := range seen {
		if n != 1 {
			t.Errorf("env %s rendered %d times", name, n)
		}
	}
	for _, want := range []string{"MOSES_TENANT_ID", "MOSES_DEPLOYED", "MOSES_EDGE_URL", "TS_STATE_DIR", "MOSES_TUNNEL_ACCESS_MODE"} {
		if seen[want] != 1 {
			t.Errorf("env %s missing", want)
		}
	}
}

// The node key lives on the PVC; a helm uninstall must not delete it (a lost
// node key forces a new login and a new, suffixed hostname).
func TestChart_StatePVCSurvivesUninstall(t *testing.T) {
	var pvc map[string]any
	for _, d := range renderChart(t) {
		if d["kind"] == "PersistentVolumeClaim" {
			pvc = d
		}
	}
	if pvc == nil {
		t.Fatal("no PVC rendered")
	}
	if got := dig(pvc, "metadata", "annotations", "helm.sh/resource-policy"); got != "keep" {
		t.Errorf("PVC helm.sh/resource-policy = %v, want keep", got)
	}
}

// Default node name must be explicit (tsnet otherwise names it after the
// binary: "server", "server-1", ...).
func TestChart_ExplicitHostnameFromValues(t *testing.T) {
	d := appDeployment(t, renderChart(t, "tailscale.hostname=moses-test"))
	c := first(dig(d, "spec", "template", "spec", "containers"))
	found := false
	for _, e := range asList(c["env"]) {
		m := asMap(e)
		if m["name"] == "TS_HOSTNAME" && m["value"] == "moses-test" {
			found = true
		}
	}
	if !found {
		t.Errorf("TS_HOSTNAME not rendered from tailscale.hostname")
	}
}

func envValue(d map[string]any, name string) (string, bool) {
	c := first(dig(d, "spec", "template", "spec", "containers"))
	for _, e := range asList(c["env"]) {
		m := asMap(e)
		if m["name"] == name {
			v, _ := m["value"].(string)
			return v, true
		}
	}
	return "", false
}

// Privacy default: tsnet must not upload node logs to Tailscale; opt-out is a
// value, not a code change.
func TestChart_NoLogUploadByDefault(t *testing.T) {
	if v, ok := envValue(appDeployment(t, renderChart(t)), "TS_NO_LOGS_NO_SUPPORT"); !ok || v != "true" {
		t.Errorf("TS_NO_LOGS_NO_SUPPORT = %q (present %v), want true", v, ok)
	}
	if _, ok := envValue(appDeployment(t, renderChart(t, "tailscale.uploadLogs=true")), "TS_NO_LOGS_NO_SUPPORT"); ok {
		t.Errorf("tailscale.uploadLogs=true must drop TS_NO_LOGS_NO_SUPPORT")
	}
}

// Chart.yaml, config, openapi and code report one version.
func TestChartVersionMatchesApp(t *testing.T) {
	raw, err := os.ReadFile("helm/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Version != appVersion || c.AppVersion != appVersion {
		t.Errorf("Chart.yaml version/appVersion = %q/%q, want %s", c.Version, c.AppVersion, appVersion)
	}
}

// Control fails closed by default; empty is the documented opt-out.
func TestChart_OperatorRoleDefaultsToOperator(t *testing.T) {
	if v, ok := envValue(appDeployment(t, renderChart(t)), "MOSES_TUNNEL_OPERATOR_ROLE"); !ok || v != "operator" {
		t.Errorf("MOSES_TUNNEL_OPERATOR_ROLE = %q (present %v), want operator", v, ok)
	}
	if v, ok := envValue(appDeployment(t, renderChart(t, "access.operatorRole=")), "MOSES_TUNNEL_OPERATOR_ROLE"); !ok || v != "" {
		t.Errorf("opt-out: MOSES_TUNNEL_OPERATOR_ROLE = %q (present %v), want present and empty", v, ok)
	}
}

// The memory the platform reads from moses-app.config.json and the chart's own
// value must agree, and must leave room for two tsnet nodes (estimate: 384Mi).
func TestMemoryLimitAgreesBetweenConfigAndChart(t *testing.T) {
	rawCfg, err := os.ReadFile("moses-app.config.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Services map[string]struct {
			Resources struct {
				Memory struct{ Request, Limit string } `json:"memory"`
			} `json:"resources"`
		} `json:"services"`
	}
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		t.Fatal(err)
	}
	rawVals, err := os.ReadFile("helm/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var vals struct {
		Services []struct {
			Name      string `yaml:"name"`
			Resources struct {
				Limits   map[string]string `yaml:"limits"`
				Requests map[string]string `yaml:"requests"`
			} `yaml:"resources"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(rawVals, &vals); err != nil {
		t.Fatal(err)
	}
	app := cfg.Services["app"].Resources.Memory
	for _, s := range vals.Services {
		if s.Name != "app" {
			continue
		}
		if s.Resources.Limits["memory"] != app.Limit || s.Resources.Requests["memory"] != app.Request {
			t.Errorf("memory request/limit differ: chart %s/%s, app config %s/%s",
				s.Resources.Requests["memory"], s.Resources.Limits["memory"], app.Request, app.Limit)
		}
		if s.Resources.Limits["memory"] == "256Mi" {
			t.Errorf("256Mi was sized for ONE tsnet node; two nodes need more (see values.yaml)")
		}
		return
	}
	t.Fatal("no app service in helm/values.yaml")
}

// GOMEMLIMIT is derived from the chart's own memory limit (85%), not a second
// hand-set number.
func TestChart_GoMemLimitDerivedFromLimit(t *testing.T) {
	d := appDeployment(t, renderChart(t))
	got, ok := envValue(d, "GOMEMLIMIT")
	if !ok || got != "326MiB" { // 85% of 384Mi
		t.Errorf("GOMEMLIMIT = %q (present %v), want 326MiB (85%% of the 384Mi limit)", got, ok)
	}
	var vals struct {
		Services []struct {
			Resources struct {
				Limits   map[string]string `yaml:"limits"`
				Requests map[string]string `yaml:"requests"`
			} `yaml:"resources"`
		} `yaml:"services"`
	}
	raw, _ := os.ReadFile("helm/values.yaml")
	if err := yaml.Unmarshal(raw, &vals); err != nil {
		t.Fatal(err)
	}
	if r := vals.Services[0].Resources; r.Limits["memory"] != "384Mi" || r.Requests["memory"] != "128Mi" {
		t.Errorf("memory request/limit = %s/%s, want 128Mi/384Mi", r.Requests["memory"], r.Limits["memory"])
	}
}
