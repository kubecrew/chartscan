package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Jaydee94/chartscan/internal/models"
	"gopkg.in/yaml.v3"
)

// setup creates a repository with two charts and a fake helm, and enters it.
func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		".git/HEAD":                 "",
		"chartscan.yaml":            "chartPath: charts\nformat: json\nvaluesFiles: [v.yaml]\nenvironments: {test: {valuesFiles: [test.yaml]}}\n",
		"v.yaml":                    "a: 1\n",
		"charts/a/Chart.yaml":       "name: a\n",
		"charts/a/values.yaml":      "ports: {80: http}\n",
		"charts/b/Chart.yaml":       "name: b\n",
		"charts/b/templates/b.yaml": "{{ .Values.gone | quote }}",
		"empty/x":                   "",
		"bin/helm":                  "#!/bin/sh\n[ \"$1\" = lint ] || echo \"kind: X\"\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// run executes chartscan and returns what it wrote to stdout.
func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stdout := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = stdout }()

	cmd := buildRootCmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	runErr := cmd.Execute()
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data), runErr
}

func TestScanUsesConfigAndPrintsCleanOutput(t *testing.T) {
	dir := setup(t)
	out, err := run(t, "scan")
	if err != nil {
		t.Fatal(err)
	}
	var fromJSON, fromYAML []models.Result
	if err := json.Unmarshal([]byte(out), &fromJSON); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(fromJSON) != 2 || fromJSON[0].ChartPath != filepath.Join(dir, "charts", "a") || !fromJSON[0].Success || fromJSON[1].Success {
		t.Errorf("unexpected results: %s", out)
	}

	out, err = run(t, "scan", "-o", "yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(out), &fromYAML); err != nil || !strings.HasPrefix(out, "- ChartPath:") || len(fromYAML) != 2 {
		t.Errorf("unexpected YAML: %v\n%s", err, out)
	}
}

func TestFailOnError(t *testing.T) {
	setup(t)
	for path, wantErr := range map[string]bool{"charts/a": false, "charts": true, "empty": true} {
		if _, err := run(t, "scan", path, "--fail-on-error"); (err != nil) != wantErr {
			t.Errorf("%s: got error %v", path, err)
		}
	}
}

func TestLoadConfigPaths(t *testing.T) {
	dir := setup(t)
	t.Chdir("charts")
	for _, test := range []struct {
		flag []string
		env  string
		want string
	}{
		{nil, "", filepath.Join(dir, "v.yaml")},
		{nil, "test", filepath.Join(dir, "test.yaml")},
		{[]string{"local.yaml"}, "test", "local.yaml"},
		{[]string{"/abs/v.yaml"}, "", "/abs/v.yaml"},
	} {
		config, err := loadConfig("", test.flag, "", test.env)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(config.ValuesFiles, []string{test.want}) {
			t.Errorf("%+v: got %v", test, config.ValuesFiles)
		}
	}
}

func TestOutsideGitRepo(t *testing.T) {
	dir := setup(t)
	if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, "nogit")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "scan", "charts/a"); err != nil {
		t.Error(err)
	}
}

func TestTemplateReplacesOutputFile(t *testing.T) {
	setup(t)
	for range 2 {
		if _, err := run(t, "template", "charts/a", "charts/b", "-o", "out.yaml"); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile("out.yaml")
	if err != nil || strings.Count(string(data), "kind: X") != 2 {
		t.Errorf("want each chart once, got %q, %v", data, err)
	}
}
