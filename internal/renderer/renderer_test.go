package renderer

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestValuesLoader(t *testing.T) {
	tempDir := t.TempDir()
	valuesFile := filepath.Join(tempDir, "values.yaml")
	yamlContent := []byte(`
foo:
  bar: 123
  baz: true
`)
	if err := os.WriteFile(valuesFile, yamlContent, 0644); err != nil {
		t.Fatalf("Failed to create test values file: %v", err)
	}

	values, err := ValuesLoader(valuesFile)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if values == nil {
		t.Fatal("Expected values map, got nil")
	}

	fooMap, ok := values["foo"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected foo to be map, got %T", values["foo"])
	}

	if fooMap["bar"] != 123 && fooMap["bar"] != 123.0 { // yaml numbers decode to float64 or int contextually
		if intVal, ok := fooMap["bar"].(int); !ok || intVal != 123 {
			t.Errorf("Expected foo.bar to be 123, got %v", fooMap["bar"])
		}
	}
}

func TestSanitizeErrors(t *testing.T) {
	errors := []string{
		"Error: string with | pipes | and \n newlines",
	}

	sanitized := sanitizeErrors(errors)

	if len(sanitized) != 1 {
		t.Fatalf("Expected 1 sanitized error, got %d", len(sanitized))
	}

	if sanitized[0] == errors[0] { // simple assert it modified it
		t.Fatalf("Expected sanitized string to be different")
	}
}

func TestMergeSetValues(t *testing.T) {
	values := map[string]interface{}{
		"existing": "value",
	}

	setValues := []string{
		"newStr=strvalue",
		"newInt=123",
		"newFloat=1.23",
		"newBool=true",
		"nested.key=val",
	}

	setValues = append(setValues, `l={x,y},one=1,zip=0123,a\.b=c\,d,ports[0].x=1`, "existing2=x", "existing2=null")
	mergeSetValues(values, setValues)

	for key, want := range map[string]interface{}{
		"l": []interface{}{"x", "y"}, "one": 1, "zip": "0123", "a.b": "c,d", "ports": []interface{}{1}, "existing2": nil,
	} {
		if !reflect.DeepEqual(values[key], want) {
			t.Errorf("Expected %s=%v, got %#v", key, want, values[key])
		}
	}

	if values["existing"] != "value" {
		t.Errorf("Expected existing=value, got %v", values["existing"])
	}
	if values["newStr"] != "strvalue" {
		t.Errorf("Expected newStr=strvalue, got %v", values["newStr"])
	}
	if values["newInt"] != 123 {
		t.Errorf("Expected newInt=123, got %v", values["newInt"])
	}
	if values["newFloat"] != 1.23 {
		t.Errorf("Expected newFloat=1.23, got %v", values["newFloat"])
	}
	if values["newBool"] != true {
		t.Errorf("Expected newBool=true, got %v", values["newBool"])
	}

	nested, ok := values["nested"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected nested to be map[string]interface{}, got %T", values["nested"])
	}

	if nested["key"] != "val" {
		t.Errorf("Expected nested.key=val, got %v", nested["key"])
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeHelm puts a shell script named helm first in PATH.
func fakeHelm(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	writeFiles(t, bin, map[string]string{"helm": "#!/bin/sh\n" + script})
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestFindUndefinedValues(t *testing.T) {
	values := map[string]interface{}{
		"set": "x", "off": false, "null": nil, "type": "NodePort", "map": map[string]interface{}{"a": 1},
	}
	helpers := `{{ define "used" }}{{ .Values.gone }}{{ end }}{{ define "unused" }}{{ .Values.gone }}{{ end }}`

	for template, want := range map[string]int{
		`{{ .Values.set }}{{ .Values.map.a }}{{ .Values.null }}`: 0,
		`{{ .Values.gone }}`:                                                   1,
		`{{- .Values.gone -}}`:                                                 1,
		`{{ .Values.gone | quote }}`:                                           1,
		`{{ quote $.Values.map.gone }}`:                                        1,
		`{{ .Values.set.gone }}`:                                               1,
		`{{ .Values.gone | default "x" | quote }}`:                             0,
		`{{ $x := .Values.gone }}`:                                             0,
		`{{/* {{ .Values.gone }} */}}`:                                         0,
		`{{ .Values.sub.gone }}`:                                               0,
		`{{ if .Values.gone }}{{ .Values.gone.a }}{{ end }}`:                   0,
		`{{ if .Values.set }}{{ .Values.gone }}{{ end }}`:                      1,
		`{{ if .Values.set }}{{ else }}{{ .Values.gone }}{{ end }}`:            0,
		`{{ if not .Values.off }}{{ .Values.gone }}{{ end }}`:                  1,
		`{{ if and .Values.set .Values.off }}{{ .Values.gone }}{{ end }}`:      0,
		`{{ if or .Values.off .Values.set }}{{ .Values.gone }}{{ end }}`:       1,
		`{{ if eq .Values.type "NodePort" }}{{ .Values.gone }}{{ end }}`:       1,
		`{{ if ne .Values.type "NodePort" }}{{ .Values.gone }}{{ end }}`:       0,
		`{{ if .Values.gone | default true }}{{ .Values.gone }}{{ end }}`:      1,
		`{{ if .Capabilities.X }}{{ .Values.gone }}{{ end }}`:                  0,
		`{{ with .Values.gone }}{{ .a }}{{ else }}{{ .Values.gone }}{{ end }}`: 1,
		`{{ range .Values.map }}{{ $.Values.gone }}{{ end }}`:                  1,
		`{{ include "used" . }}{{ include "used" . }}`:                         1,
		`{{ template "used" . }}`:                                              1,
		`{{ if .Values.off }}{{ include "used" . }}{{ end }}`:                  0,
	} {
		chart := t.TempDir()
		writeFiles(t, chart, map[string]string{"templates/a.yaml": template, "templates/_helpers.tpl": helpers})
		undefined, errors := findUndefinedValues(chart, values, map[string]bool{"sub": true})
		if len(undefined) != want || len(errors) != 0 {
			t.Errorf("%s: want %d undefined, got %v, errors %v", template, want, undefined, errors)
		}
	}

	chart := t.TempDir()
	writeFiles(t, chart, map[string]string{"templates/a.yaml": "a: 1\n\nb: {{ .Values.x.y }}"})
	undefined, _ := findUndefinedValues(chart, values, nil)
	want := "Undefined value: 'x.y' referenced in " + filepath.Join(chart, "templates", "a.yaml") + " at line 3"
	if !reflect.DeepEqual(undefined, []string{want}) {
		t.Errorf("want %q, got %q", want, undefined)
	}
}

func TestScanAndTemplateKeepUserFiles(t *testing.T) {
	// Fails on a relative file:// repository, like Helm does for a copied chart.
	fakeHelm(t, `if [ "$1" = dependency ]; then
  for dir; do :; done
  grep -q "file:///" "$dir/Chart.yaml" || exit 1
  rm -r "$dir/charts" "$dir/Chart.lock"
fi`)
	files := map[string]string{
		"charts/sub/NOTES": "keep",
		"Chart.lock":       "keep",
		"templates/a.yaml": "a: 1",
	}
	for _, chartYaml := range []string{
		"name: app",
		"name: app\ndependencies:\n  - name: sub\n    repository: file://../sub\n",
	} {
		chart := filepath.Join(t.TempDir(), "app")
		files["Chart.yaml"] = chartYaml
		writeFiles(t, chart, files)

		if ok, errors, _, _ := ScanHelmChart(chart, nil, nil); !ok {
			t.Errorf("scan failed: %v", errors)
		}
		if _, err := TemplateHelmChart(chart, nil, nil); err != nil {
			t.Errorf("template failed: %v", err)
		}
		for name, want := range files {
			if got, err := os.ReadFile(filepath.Join(chart, name)); err != nil || string(got) != want {
				t.Errorf("%s changed: %q, %v", name, got, err)
			}
		}
	}
}

func TestScanReportsHelmFailures(t *testing.T) {
	chart := t.TempDir()
	writeFiles(t, chart, map[string]string{"Chart.yaml": "name: app"})

	t.Run("error text without [ERROR]", func(t *testing.T) {
		fakeHelm(t, `echo "Error: boom" >&2; exit 1`)
		if ok, errors, _, _ := ScanHelmChart(chart, nil, nil); ok || !strings.Contains(strings.Join(errors, ""), "boom") {
			t.Errorf("want boom, got %v %v", ok, errors)
		}
	})
	t.Run("helm not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if ok, errors, _, _ := ScanHelmChart(chart, nil, nil); ok || len(errors) == 0 {
			t.Error("a scan without helm must fail")
		}
	})
	t.Run("dependency error", func(t *testing.T) {
		fakeHelm(t, `echo "no such repo" >&2; exit 1`)
		writeFiles(t, chart, map[string]string{"Chart.yaml": "name: app\ndependencies: [{name: x}]"})
		if ok, errors, _, _ := ScanHelmChart(chart, nil, nil); ok || !strings.Contains(strings.Join(errors, ""), "no such repo") {
			t.Errorf("want the helm output, got %v %v", ok, errors)
		}
	})
}
