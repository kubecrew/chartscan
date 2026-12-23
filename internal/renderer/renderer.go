package renderer

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"gopkg.in/yaml.v3"

	"github.com/Jaydee94/chartscan/internal/models"
)

const maxColumnWidth = 120

// ValuesLoader loads values from a YAML file and returns them as a map.
func ValuesLoader(valuesFile string) (map[string]interface{}, error) {
	valuesBytes, err := os.ReadFile(valuesFile)
	if err != nil {
		return nil, err
	}

	var values map[string]interface{}
	if err = yaml.Unmarshal(valuesBytes, &values); err != nil {
		return nil, err
	}

	for key, value := range values {
		values[key] = stringKeys(value)
	}
	return values, nil
}

// stringKeys converts maps with non-string keys, such as `80: http`, to
// string keys like Helm does. encoding/json rejects them otherwise.
func stringKeys(value interface{}) interface{} {
	switch v := value.(type) {
	case map[interface{}]interface{}:
		m := make(map[string]interface{}, len(v))
		for key, item := range v {
			m[fmt.Sprint(key)] = stringKeys(item)
		}
		return m
	case map[string]interface{}:
		for key, item := range v {
			v[key] = stringKeys(item)
		}
	case []interface{}:
		for i, item := range v {
			v[i] = stringKeys(item)
		}
	}
	return value
}

// mergeMaps merges source into target, combining nested maps recursively.
// Values in source overwrite values in target at non-map keys.
func mergeMaps(target, source map[string]interface{}) {
	for key, value := range source {
		if targetMap, ok := target[key].(map[string]interface{}); ok {
			if sourceMap, ok := value.(map[string]interface{}); ok {
				mergeMaps(targetMap, sourceMap)
				continue
			}
		}
		target[key] = value
	}
}

// ScanHelmChart renders a Helm chart and checks for undefined values.
// Returns: success, errors, merged values map, and a list of undefined values.
func ScanHelmChart(chartPath string, valuesFiles []string, setValues []string) (bool, []string, map[string]interface{}, []string) {
	if chartPath == "" {
		return false, []string{"Chart path is empty"}, nil, nil
	}

	if missingErrors := checkValuesFilesExistence(valuesFiles); len(missingErrors) > 0 {
		return false, missingErrors, nil, nil
	}

	deps, err := readDependencies(chartPath)
	if err != nil {
		return false, []string{fmt.Sprintf("Error reading Chart.yaml: %v", err)}, nil, nil
	}
	dir, cleanup, err := prepareChart(chartPath, deps)
	defer cleanup()
	if err != nil {
		return false, []string{err.Error()}, nil, nil
	}

	var allErrors []string
	for _, lintError := range lintChart(dir, valuesFiles, setValues) {
		allErrors = append(allErrors, strings.ReplaceAll(lintError, dir, chartPath))
	}

	values, loadErrors := loadAndMergeValues(chartPath, valuesFiles)
	allErrors = append(allErrors, loadErrors...)
	mergeSetValues(values, setValues)

	undefinedValues, templateErrors := findUndefinedValues(chartPath, values, subchartNames(chartPath, deps))
	allErrors = append(allErrors, templateErrors...)
	allErrors = append(allErrors, undefinedValues...)

	return len(allErrors) == 0, allErrors, values, undefinedValues
}

// TemplateHelmChart renders a Helm chart using `helm template` and returns the output.
func TemplateHelmChart(chartPath string, valuesFiles []string, setValues []string) ([]byte, error) {
	if chartPath == "" {
		return nil, fmt.Errorf("chart path is empty")
	}

	chartPath = filepath.Clean(chartPath)
	_, releaseName := filepath.Split(chartPath)

	if releaseName == "." {
		currentDir, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("error getting current directory: %v", err)
		}
		_, releaseName = filepath.Split(currentDir)
	}

	releaseName = strings.TrimSpace(releaseName)
	if !isValidReleaseName(releaseName) {
		return nil, fmt.Errorf("invalid release name: %s", releaseName)
	}

	deps, err := readDependencies(chartPath)
	if err != nil {
		return nil, fmt.Errorf("error reading Chart.yaml: %v", err)
	}
	dir, cleanup, err := prepareChart(chartPath, deps)
	defer cleanup()
	if err != nil {
		return nil, err
	}

	templateCmd := exec.Command("helm", "template", releaseName, dir)
	for _, vf := range valuesFiles {
		templateCmd.Args = append(templateCmd.Args, "--values", vf)
	}
	for _, sv := range setValues {
		templateCmd.Args = append(templateCmd.Args, "--set", sv)
	}

	var templateStdout, templateStderr bytes.Buffer
	templateCmd.Stdout = &templateStdout
	templateCmd.Stderr = &templateStderr

	if err := templateCmd.Run(); err != nil {
		return nil, fmt.Errorf("error running helm template: %v\nstderr: %s", err, templateStderr.String())
	}

	return templateStdout.Bytes(), nil
}

// isValidReleaseName returns true if name matches Helm's release name regex.
func isValidReleaseName(name string) bool {
	const releaseNamePattern = `^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	return regexp.MustCompile(releaseNamePattern).MatchString(name)
}

// checkValuesFilesExistence returns error messages for any values file that
// does not exist on the filesystem.
func checkValuesFilesExistence(valuesFiles []string) []string {
	var errors []string
	for _, vf := range valuesFiles {
		if _, err := os.Stat(vf); os.IsNotExist(err) {
			errors = append(errors, fmt.Sprintf("Values file does not exist: %s", vf))
		}
	}
	return errors
}

// lintChart runs `helm lint --strict` on the chart and returns any error messages.
func lintChart(chartPath string, valuesFiles []string, setValues []string) []string {
	lintCmd := exec.Command("helm", "lint", "--strict", chartPath)
	for _, vf := range valuesFiles {
		lintCmd.Args = append(lintCmd.Args, "--values", vf)
	}
	for _, sv := range setValues {
		lintCmd.Args = append(lintCmd.Args, "--set", sv)
	}

	var lintStdout, lintStderr bytes.Buffer
	lintCmd.Stdout = &lintStdout
	lintCmd.Stderr = &lintStderr

	if err := lintCmd.Run(); err != nil {
		output := lintStdout.String() + lintStderr.String()
		if errors := parseErrorLogs(output); len(errors) > 0 {
			return errors
		}
		return []string{strings.TrimSpace(fmt.Sprintf("Error running helm lint: %v\n%s", err, output))}
	}

	return nil
}

// loadAndMergeValues loads the chart's values.yaml and any additional values
// files, merging them into a single map. Errors are collected but do not abort.
func loadAndMergeValues(chartPath string, valuesFiles []string) (map[string]interface{}, []string) {
	values := make(map[string]interface{})
	var errors []string

	chartValuesFile := filepath.Join(chartPath, "values.yaml")

	if _, err := os.Stat(chartValuesFile); err == nil {
		if chartValues, err := ValuesLoader(chartValuesFile); err != nil {
			errors = append(errors, fmt.Sprintf("Error loading values.yaml: %v", err))
		} else if chartValues != nil {
			mergeMaps(values, chartValues)
		}
	} else if !os.IsNotExist(err) {
		errors = append(errors, fmt.Sprintf("Error checking values.yaml: %v", err))
	}

	for _, vf := range valuesFiles {
		if vf == chartValuesFile {
			continue
		}
		if additionalValues, err := ValuesLoader(vf); err != nil {
			errors = append(errors, fmt.Sprintf("Error loading additional values file %s: %v", vf, err))
		} else if additionalValues != nil {
			mergeMaps(values, additionalValues)
		}
	}

	return values, errors
}

// parseErrorLogs scans Helm command output and returns lines containing "[ERROR]".
func parseErrorLogs(output string) []string {
	var errorMessages []string
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "[ERROR]") {
			errorMessages = append(errorMessages, line)
		}
	}
	return errorMessages
}

// colorSymbol returns a green or red colored symbol based on success.
func colorSymbol(s string, success bool) string {
	if success {
		return color.GreenString(s)
	}
	return color.RedString(s)
}

// PrintResultsPretty prints the scan results as a formatted table, followed
// by a summary line with counts and elapsed time.
func PrintResultsPretty(results []models.Result, duration time.Duration) {
	table := tablewriter.NewTable(os.Stdout,
		tablewriter.WithHeader([]string{"Chart Name", "Success", "Details"}),
		tablewriter.WithRowAlignment(tw.AlignLeft),
		tablewriter.WithRowAutoWrap(tw.WrapNormal),
		tablewriter.WithRowMaxWidth(maxColumnWidth),
	)

	var validCharts, invalidCharts int

	for _, result := range results {
		chartName, err := getChartName(result.ChartPath)
		if err != nil {
			chartName = result.ChartPath
		}

		successStr := colorSymbol("✔", result.Success)
		if result.Success {
			validCharts++
		} else {
			successStr = colorSymbol("✘", result.Success)
			invalidCharts++
		}

		errorDetails := ""
		if sanitized := sanitizeErrors(result.Errors); len(sanitized) > 0 {
			errorDetails = "• " + strings.Join(sanitized, "\n• ")
		}

		table.Append([]string{chartName, successStr, errorDetails}) //nolint:errcheck
	}

	table.Render() //nolint:errcheck

	fmt.Printf("\nSummary: %d valid charts, %d invalid charts scanned in %v\n", validCharts, invalidCharts, duration)
}

// sanitizeErrors replaces characters in error messages that break the table.
func sanitizeErrors(errors []string) []string {
	var sanitized []string
	for _, err := range errors {
		sanitized = append(sanitized, strings.NewReplacer("|", "¦", "\\n", "\n").Replace(err))
	}
	return sanitized
}

// getChartName reads Chart.yaml from the given chart directory and returns
// the value of the "name" field.
func getChartName(chartPath string) (string, error) {
	chartYamlPath := filepath.Join(chartPath, "Chart.yaml")
	data, err := os.ReadFile(chartYamlPath)
	if err != nil {
		return "", fmt.Errorf("error reading Chart.yaml: %v", err)
	}

	var chartData map[string]interface{}
	if err = yaml.Unmarshal(data, &chartData); err != nil {
		return "", fmt.Errorf("error parsing Chart.yaml: %v", err)
	}

	name, ok := chartData["name"].(string)
	if !ok {
		return "", fmt.Errorf("missing or invalid name in Chart.yaml")
	}

	return name, nil
}

// maxListIndex is the highest list index Helm accepts in --set.
const maxListIndex = 65536

// mergeSetValues applies --set arguments to the values map like Helm: all
// arguments build one map, which then overrides the values. Lists are replaced
// as a whole and null removes a key. Helm itself reports invalid arguments.
func mergeSetValues(values map[string]interface{}, setValues []string) {
	overrides := map[string]interface{}{}
	for _, arg := range setValues {
		for _, pair := range splitUnescaped(arg, ',') {
			keyPath := splitUnescaped(pair, '=')[0]
			if keyPath == pair {
				continue
			}
			if path, ok := parseSetPath(keyPath); ok {
				setPath(overrides, path, parseSetValue(pair[len(keyPath)+1:]))
			}
		}
	}
	mergeMaps(values, overrides)
	removeNulls(values, overrides)
}

// parseSetPath splits `a.b[0]` into map keys (string) and list indexes (int).
func parseSetPath(keyPath string) ([]interface{}, bool) {
	var path []interface{}
	for _, key := range splitUnescaped(keyPath, '.') {
		parts := splitUnescaped(key, '[')
		path = append(path, unescape(parts[0]))
		for _, part := range parts[1:] {
			index, err := strconv.Atoi(strings.TrimSuffix(part, "]"))
			if err != nil || index < 0 || index > maxListIndex {
				return nil, false
			}
			path = append(path, index)
		}
	}
	return path, true
}

// setPath sets value at path inside current and returns the updated current.
func setPath(current interface{}, path []interface{}, value interface{}) interface{} {
	if len(path) == 0 {
		return value
	}
	if index, ok := path[0].(int); ok {
		list, _ := current.([]interface{})
		for len(list) <= index {
			list = append(list, nil)
		}
		list[index] = setPath(list[index], path[1:], value)
		return list
	}
	m, ok := current.(map[string]interface{})
	if !ok {
		m = map[string]interface{}{}
	}
	key := path[0].(string)
	m[key] = setPath(m[key], path[1:], value)
	return m
}

// removeNulls deletes the keys from values that overrides sets to null.
func removeNulls(values, overrides map[string]interface{}) {
	for key, override := range overrides {
		if override == nil {
			delete(values, key)
		} else if nested, ok := override.(map[string]interface{}); ok {
			removeNulls(values[key].(map[string]interface{}), nested)
		}
	}
}

func parseSetValue(s string) interface{} {
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		var list []interface{}
		for _, item := range splitUnescaped(s[1:len(s)-1], ',') {
			list = append(list, parseSetValue(item))
		}
		return list
	}
	if s == "null" {
		return nil
	}
	if s == "true" || s == "false" {
		return s == "true"
	}
	// Helm keeps decimals and numbers with a leading zero as text.
	if i, err := strconv.Atoi(s); err == nil && (s == "0" || s[0] != '0') {
		return i
	}
	return unescape(s)
}

// unescape removes the backslashes that escape characters.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// splitUnescaped splits s at sep, except in a `={a,b}` list or after a backslash.
func splitUnescaped(s string, sep byte) []string {
	var parts []string
	start, inList := 0, false
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\':
			i++
		case s[i] == '{' && i > 0 && s[i-1] == '=':
			inList = true
		case s[i] == '}':
			inList = false
		case s[i] == sep && !inList:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}
