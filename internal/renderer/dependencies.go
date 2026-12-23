package renderer

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// relativeFileRepo matches the path in `file://../other-chart`.
var relativeFileRepo = regexp.MustCompile(`file://([^/"'\s][^"'\s]*)`)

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
	data = relativeFileRepo.ReplaceAllFunc(data, func(match []byte) []byte {
		return []byte("file://" + filepath.Join(absChart, strings.TrimPrefix(string(match), "file://")))
	})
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
