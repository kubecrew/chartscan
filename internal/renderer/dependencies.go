package renderer

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type dependency struct {
	Name  string `yaml:"name"`
	Alias string `yaml:"alias"`
}

// readDependencies returns the dependencies declared in the chart's Chart.yaml.
func readDependencies(chartPath string) ([]dependency, error) {
	data, err := os.ReadFile(filepath.Join(chartPath, "Chart.yaml"))
	if err != nil {
		return nil, err
	}
	var chart struct {
		Dependencies []dependency `yaml:"dependencies"`
	}
	err = yaml.Unmarshal(data, &chart)
	return chart.Dependencies, err
}

// subchartNames returns the top-level values keys that belong to subcharts.
func subchartNames(chartPath string, deps []dependency) map[string]bool {
	names := map[string]bool{}
	for _, dep := range deps {
		names[dep.Name] = true
		if dep.Alias != "" {
			names[dep.Alias] = true
		}
	}
	entries, _ := os.ReadDir(filepath.Join(chartPath, "charts")) // usually absent
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	return names
}

// absoluteFileRepos makes `repository: file://../other-chart` entries absolute,
// so they still work in a copy of the chart.
func absoluteFileRepos(chartYaml []byte, absChart string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(chartYaml, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return chartYaml, nil
	}
	deps := mapValue(doc.Content[0], "dependencies")
	if deps == nil {
		return chartYaml, nil
	}
	for _, dep := range deps.Content {
		repo := mapValue(dep, "repository")
		if repo == nil {
			continue
		}
		if path, ok := strings.CutPrefix(repo.Value, "file://"); ok && !filepath.IsAbs(path) {
			repo.Value = "file://" + filepath.Join(absChart, path)
		}
	}
	return yaml.Marshal(&doc)
}

// mapValue returns the value of key in a YAML mapping, or nil.
func mapValue(node *yaml.Node, key string) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			value := node.Content[i+1]
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			return value
		}
	}
	return nil
}

// prepareChart returns a directory in which Helm can process the chart. Charts
// with dependencies are copied to a temporary directory first, because
// `helm dependency update` changes charts/ and Chart.lock. Always call cleanup.
func prepareChart(chartPath string, deps []dependency) (dir string, cleanup func(), err error) {
	if len(deps) == 0 {
		return chartPath, func() {}, nil
	}

	absChart, err := filepath.Abs(chartPath)
	if err != nil {
		return "", func() {}, err
	}
	tempDir, err := os.MkdirTemp("", "chartscan")
	if err != nil {
		return "", func() {}, fmt.Errorf("error creating temp dir: %v", err)
	}
	cleanup = func() { os.RemoveAll(tempDir) }

	dir = filepath.Join(tempDir, "chart", filepath.Base(absChart))
	if err := copyDir(absChart, dir); err != nil {
		return "", cleanup, fmt.Errorf("error copying chart: %v", err)
	}

	chartYaml := filepath.Join(dir, "Chart.yaml")
	data, err := os.ReadFile(chartYaml)
	if err != nil {
		return "", cleanup, err
	}
	if data, err = absoluteFileRepos(data, absChart); err != nil {
		return "", cleanup, fmt.Errorf("error parsing Chart.yaml: %v", err)
	}
	if err := os.WriteFile(chartYaml, data, 0600); err != nil {
		return "", cleanup, err
	}

	cmd := exec.Command("helm", "dependency", "update", "--repository-cache", filepath.Join(tempDir, "cache"), dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", cleanup, fmt.Errorf("error updating dependencies: %v: %s", err, strings.TrimSpace(string(output)))
	}
	return dir, cleanup, nil
}

// copyDir copies src to dst. Like Helm it follows symlinks, which os.CopyFS does not.
func copyDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		from, to := filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())
		info, err := os.Stat(from)
		if err != nil {
			return err
		}
		if info.IsDir() {
			err = copyDir(from, to)
		} else if info.Mode().IsRegular() {
			err = copyFile(from, to)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
