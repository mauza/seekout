package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/mauza/seekout/internal/alerters"
	"github.com/mauza/seekout/internal/match"
	"github.com/mauza/seekout/internal/sources"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

func TestMCPAndStaticRoutesShareMux(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := serveRoutes(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("register /mcp for explicit HTTP methods so it can coexist with the static GET catch-all: %v", v)
		}
	}()
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(method, "/mcp", nil))
		if res.Code != http.StatusUnauthorized {
			t.Errorf("%s /mcp = %d; register the method explicitly so unauthenticated callers get 401 with the static GET catch-all installed", method, res.Code)
		}
	}
}

func TestConditionEditorPreservesEveryKey(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to run the condition editor check")
	}
	// Load the real app with a signed-out PocketBase stub and run the same
	// condition serialization that the editor uses when saving.
	const script = `
		const fs = require("node:fs");
		const vm = require("node:vm");
		const el = { addEventListener() {} };
		const context = {
			PocketBase: class { authStore = { isValid: false }; autoCancellation() {} },
			window: el,
			document: { getElementById: () => el, querySelector: () => el },
			location: { replace() {} },
		};
		vm.runInNewContext(fs.readFileSync("web/app/app.js", "utf8") +
			'\nconsole.log(JSON.stringify(conditionFromRow({soft: true, querySelector: () => ({value: "42"})})));',
			{...context, console});
	`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("run the condition editor: %v\n%s", err, out)
	}
	var c map[string]json.RawMessage
	if err := json.Unmarshal(out, &c); err != nil {
		t.Fatal(err)
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[match.Condition]()) {
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.IsExported() && key != "-" {
			if key == "" {
				key = f.Name
			}
			if _, ok := c[key]; !ok {
				t.Errorf("match.Condition.%s: serialize %q in conditionFromRow in web/app/app.js so UI saves preserve it", f.Name, key)
			}
		}
	}
}

func TestPluginEditorHasNoTypeSpecificBranches(t *testing.T) {
	js, err := os.ReadFile("web/app/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range append(sources.Infos(), alerters.Infos()...) {
		typ := `["']` + regexp.QuoteMeta(info.Type) + `["']`
		property := `\.type\b`
		comparison := `\s*[!=]={1,2}\s*`
		branch := regexp.MustCompile(property + comparison + typ + "|" +
			typ + comparison + `[\w.]+` + property + `|\bcase\s+` + typ + `\s*:`)
		if found := branch.Find(js); found != nil {
			t.Errorf("web/app/app.js branches on plugin %q (%s); use the plugin field metadata so registering a source or alerter requires no UI changes", info.Type, found)
		}
	}
}

func TestReleaseDryRun(t *testing.T) {
	dir := t.TempDir()
	pin := filepath.Join(dir, "apps", "seekout", "deployment.yaml")
	if err := os.MkdirAll(filepath.Dir(pin), 0o755); err != nil {
		t.Fatal(err)
	}
	const image = "docker.mau.guru/library/seekout:"
	const fixture = "image: " + image + "0.0.1\n"
	if err := os.WriteFile(pin, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	// Any attempt to execute a release command fails without reaching a
	// registry or cluster, even when the script loses its dry-run guard.
	for _, name := range []string{"docker", "ship-pin", "curl", "kubectl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME_K8S", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := exec.Command("scripts/release", "--dry-run", "verify release").CombinedOutput()
	if err != nil {
		t.Fatalf("release --dry-run should print the plan without executing it: %v\n%s", err, out)
	}
	for _, want := range []string{
		"docker buildx build --builder multiarch-hostnet --platform linux/amd64\\,linux/arm64 -t " + image + version + " --push .",
		"ship-pin -a seekout -m", image + "0.0.1 " + image + version + " apps/seekout/deployment.yaml",
		"curl -fsS https://seekout.mau.guru/api/health", "kubectl -n seekout get pods",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("release --dry-run must show %q so the platform, version, pin and live checks can be verified before release; got:\n%s", want, out)
		}
	}
	if b, err := os.ReadFile(pin); err != nil || string(b) != fixture {
		t.Fatalf("release --dry-run must leave the original pin intact: %q, %v", b, err)
	}
}
