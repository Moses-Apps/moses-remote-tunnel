package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

func readStatic(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(staticFiles, "static/"+name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

// The platform treats a third-party origin in an app page as a defect: the
// panel must load nothing from a CDN or font service.
func TestStatic_NoThirdPartySubresources(t *testing.T) {
	sub := regexp.MustCompile(`(?i)(<link[^>]+(href)=["']https?://|<script[^>]+src=["']https?://|@import\s+(url\()?["']?https?://|url\(\s*["']?https?://)`)
	for _, f := range []string{"index.html", "style.css", "app.js"} {
		if m := sub.FindString(readStatic(t, f)); m != "" {
			t.Errorf("%s loads a third-party subresource: %q", f, m)
		}
	}
	for _, f := range []string{"index.html", "style.css"} {
		if strings.Contains(readStatic(t, f), "fonts.googleapis.com") || strings.Contains(readStatic(t, f), "fonts.gstatic.com") {
			t.Errorf("%s still references Google Fonts", f)
		}
	}
}

// The panel runs on the apps origin under /apps/<tenant>/<slug>/: a
// root-relative fetch lands on the apps origin (the gateway), never on the
// Moses API, and is never authenticated as the viewer. Every request must be
// built from <base href>.
func TestStatic_NoRootRelativeFetch(t *testing.T) {
	re := regexp.MustCompile(`fetch\(\s*['"]/`)
	code := regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(readStatic(t, "app.js"), "")
	if re.MatchString(code) {
		t.Errorf("app.js calls fetch('/...') (root-relative) which bypasses the app sub-path")
	}
}

// The panel can no longer pretend to propose the hostname: it must tell the
// person, truthfully, that approval has to be requested in Moses, and name
// the hostname to approve.
func TestStatic_ProposeStatusIsTruthful(t *testing.T) {
	js := readStatic(t, "app.js")
	if strings.Contains(js, "remote-access/hostnames/propose") {
		t.Errorf("app.js must not call the platform propose endpoint from the apps origin (it cannot reach it)")
	}
	for _, want := range []string{"cannot request approval", "Remote Access"} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js propose status must mention %q", want)
		}
	}
	if strings.Contains(js, "waiting for an admin to approve") {
		t.Errorf("app.js must not claim a proposal is waiting when none was sent")
	}
}

// moses-app.config.json is what the platform validates at install; the version
// the app reports must match it and the OpenAPI info version.
func TestAppConfig_ValidAndVersionsAgree(t *testing.T) {
	raw, err := os.ReadFile("moses-app.config.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("moses-app.config.json is not valid JSON: %v", err)
	}
	if cfg.Name != "moses-tunnel" || cfg.Version != appVersion {
		t.Errorf("config name/version = %q/%q, want moses-tunnel/%s", cfg.Name, cfg.Version, appVersion)
	}
	var spec struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.Unmarshal(openapiSpec, &spec); err != nil || spec.Info.Version != appVersion {
		t.Errorf("openapi info.version = %q (err %v), want %s", spec.Info.Version, err, appVersion)
	}
}

// The second-address card: its text goes in as text, its login link is only
// used when it is https, and the approval sentence names the first address.
func TestStatic_AppsCard(t *testing.T) {
	html, js := readStatic(t, "index.html"), readStatic(t, "app.js")
	for _, id := range []string{"apps-card", "apps-toggle", "apps-status", "apps-url", "apps-approve", "apps-auth-link"} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("index.html lacks #%s", id)
		}
	}
	i := strings.Index(js, "function renderApps")
	j := strings.Index(js, "// ── data flow")
	if i < 0 || j < i {
		t.Fatal("renderApps not found")
	}
	body := js[i:j]
	if strings.Contains(body, "innerHTML") {
		t.Error("renderApps must not use innerHTML")
	}
	for _, want := range []string{"Apps for ", `/^https:\/\//`, "tunnel.apps"} {
		if !strings.Contains(body, want) {
			t.Errorf("renderApps lacks %q", want)
		}
	}
}
