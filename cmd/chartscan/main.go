package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Jaydee94/chartscan/internal/finder"
	"github.com/Jaydee94/chartscan/internal/models"
	"github.com/Jaydee94/chartscan/internal/renderer"
	"github.com/briandowns/spinner"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var version = "dev"

func main() {
	if err := buildRootCmd().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func buildRootCmd() *cobra.Command {
	var configFile string
	var listEnvironments bool

	rootCmd := &cobra.Command{
		Use:           "chartscan",
		Short:         "ChartScan is a tool to scan Helm charts",
		SilenceErrors: true, // main prints them
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			// Arguments are valid from here on, so later errors need no usage text.
			cmd.SilenceUsage = true
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if listEnvironments {
				return listConfiguredEnvironments(configFile)
			}
			return cmd.Help()
		},
	}

	rootCmd.PersistentFlags().StringVarP(&configFile, "config", "c", "", "Path to configuration file")
	rootCmd.Flags().BoolVarP(&listEnvironments, "list-environments", "l", false, "List all configured environments if a chartscan.yaml is found or explicitly passed")

	rootCmd.AddCommand(buildScanCmd(&configFile))
	rootCmd.AddCommand(buildTemplateCmd(&configFile))
	rootCmd.AddCommand(buildVersionCmd())
	return rootCmd
}

// buildScanCmd constructs and returns the `scan` subcommand.
func buildScanCmd(configFile *string) *cobra.Command {
	var (
		valuesFiles []string
		format      string
		environment string
		failOnError bool
		setValues   []string
	)

	cmd := &cobra.Command{
		Use:   "scan [chart-path]...",
		Short: "Scan Helm charts for potential issues",
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := loadConfig(*configFile, valuesFiles, format, environment)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}
			if len(args) == 0 {
				if config.ChartPath == "" {
					return fmt.Errorf("no chart path given, pass one or set chartPath in chartscan.yaml")
				}
				args = []string{config.ChartPath}
			}

			startTime := time.Now()
			var chartDirs []string
			for _, chartPath := range args {
				dirs, err := finder.FindHelmChartDirs(chartPath)
				if err != nil {
					return fmt.Errorf("finding Helm charts in %s: %w", chartPath, err)
				}
				chartDirs = append(chartDirs, dirs...)
			}

			results, invalidCharts := processCharts(chartDirs, *config, setValues)
			duration := time.Since(startTime)

			var output []byte
			switch config.Format {
			case "pretty":
				renderer.PrintResultsPretty(results, duration)
			case "json":
				output, err = json.MarshalIndent(results, "", "  ")
			case "yaml":
				output, err = yaml.Marshal(results)
			case "junit":
				err = printJUnitTestReport(results)
			default:
				return fmt.Errorf("unknown output format: %s", config.Format)
			}
			if err != nil {
				return fmt.Errorf("processing results: %w", err)
			}
			if output != nil {
				fmt.Println(string(output))
			}

			if len(results) == 0 {
				message := "no Helm charts found in " + strings.Join(args, ", ")
				if failOnError {
					return errors.New(message)
				}
				fmt.Fprintf(os.Stderr, "Warning: %s\n", message)
			}
			if failOnError && invalidCharts > 0 {
				return fmt.Errorf("%d of %d charts are invalid", invalidCharts, len(results))
			}
			return nil
		},
	}

	cmd.Flags().StringSliceVarP(&valuesFiles, "values", "f", []string{}, "Specify values files for rendering (optional)")
	cmd.Flags().StringVarP(&format, "output-format", "o", "", "Output format: pretty, json, yaml, junit (default: format from the config file, else pretty)")
	cmd.Flags().StringVarP(&environment, "environment", "e", "", "(Optional) Specify the environment to use (e.g., test, staging, production).")
	cmd.Flags().BoolVar(&failOnError, "fail-on-error", false, "Exit with error code 1 if there are invalid charts or no charts at all")
	cmd.Flags().StringArrayVar(&setValues, "set", []string{}, "Set values on the command line (key1=val1,key2=val2)")

	return cmd
}

// buildTemplateCmd constructs and returns the `template` subcommand.
func buildTemplateCmd(configFile *string) *cobra.Command {
	var (
		valuesFiles []string
		outputFile  string
		environment string
		setValues   []string
	)

	cmd := &cobra.Command{
		Use:   "template [chart-path]...",
		Short: "Render Helm charts using helm template",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := loadConfig(*configFile, valuesFiles, "", environment)
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}

			s := spinner.New(spinner.CharSets[4], 100*time.Millisecond)
			s.Start()
			defer s.Stop()

			// Write only after every chart rendered, so a failure keeps the old file.
			var output bytes.Buffer
			for _, chartPath := range args {
				s.Lock()
				s.Suffix = fmt.Sprintf(" Templating: %s", chartPath)
				s.Unlock()
				rendered, err := renderer.TemplateHelmChart(chartPath, config.ValuesFiles, setValues)
				if err != nil {
					return fmt.Errorf("rendering chart %s: %w", chartPath, err)
				}
				output.Write(rendered)
				output.WriteByte('\n')
			}
			s.Stop()

			if outputFile != "" {
				return os.WriteFile(outputFile, output.Bytes(), 0644)
			}
			_, err = output.WriteTo(os.Stdout)
			return err
		},
	}

	cmd.Flags().StringSliceVarP(&valuesFiles, "values", "f", nil, "Specify values files for rendering")
	cmd.Flags().StringVarP(&outputFile, "output", "o", "", "Output file to write the rendered chart (optional)")
	cmd.Flags().StringVarP(&environment, "environment", "e", "", "(Optional) Specify the environment to use.")
	cmd.Flags().StringArrayVar(&setValues, "set", []string{}, "Set values on the command line (key1=val1,key2=val2)")

	return cmd
}

// buildVersionCmd constructs and returns the `version` subcommand.
func buildVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version of ChartScan",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("ChartScan version %s\n", version)
		},
	}
}

// findConfigFile returns the path to chartscan.yaml in the root of the current
// Git repository, or an empty string if there is none. It looks for .git itself
// because the git command is often missing or refuses to run in CI containers.
func findConfigFile() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			configFile := filepath.Join(dir, "chartscan.yaml")
			if _, err := os.Stat(configFile); err != nil {
				return ""
			}
			fmt.Fprintf(os.Stderr, "Using config file from project root: %s\n", configFile)
			return configFile
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// listConfiguredEnvironments prints all environments defined in the config file
// as a formatted table.
func listConfiguredEnvironments(configFile string) error {
	if configFile == "" {
		configFile = findConfigFile()
	}
	config, err := loadConfigFromFile(configFile)
	if err != nil {
		return err
	}

	if config.Environments == nil {
		fmt.Println("No environments configured.")
		return nil
	}

	table := tablewriter.NewTable(os.Stdout,
		tablewriter.WithHeader([]string{"Environment", "Values Files"}),
		tablewriter.WithRowAlignment(tw.AlignLeft),
	)

	for _, env := range slices.Sorted(maps.Keys(config.Environments)) {
		envConfig := config.Environments[env]
		valuesFiles := ""
		if len(envConfig.ValuesFiles) > 0 {
			valuesFiles = "• " + strings.Join(envConfig.ValuesFiles, "\n• ")
		}
		table.Append([]string{env, valuesFiles}) //nolint:errcheck
	}

	table.Render() //nolint:errcheck
	return nil
}

// loadConfigFromFile reads the YAML configuration file. An empty path gives an
// empty configuration.
func loadConfigFromFile(configFile string) (*models.Config, error) {
	config := &models.Config{}
	if configFile == "" {
		return config, nil
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, config); err != nil {
		return nil, err
	}
	return config, nil
}

// printJUnitTestReport generates a JUnit-compatible XML test report from results
// and prints it to stdout.
func printJUnitTestReport(results []models.Result) error {
	var testCases []models.TestCase
	failures := 0

	for _, result := range results {
		testCase := models.TestCase{
			Name:      result.ChartPath,
			ClassName: "ChartScan",
			Time:      "0",
		}

		if !result.Success {
			testCase.Failure = &models.Failure{
				Message: "Chart rendering failed",
				Type:    "RenderingError",
				Content: fmt.Sprintf("Errors: %v\nUndefined Values: %v", result.Errors, result.UndefinedValues),
			}
			failures++
		} else {
			testCase.SystemOut = &models.SystemOut{
				Content: fmt.Sprintf("Chart %v rendered successfully", result.ChartPath),
			}
		}

		testCases = append(testCases, testCase)
	}

	suite := models.TestSuite{
		Name:      "Helm Chart Scan",
		Tests:     len(results),
		Failures:  failures,
		TestCases: testCases,
	}

	output, err := xml.MarshalIndent(suite, "", "  ")
	if err != nil {
		return err
	}

	fmt.Println(string(output))
	return nil
}

// loadConfig builds a Config from the config file and CLI overrides. Paths in
// the config file are relative to that file, CLI paths to the working directory.
func loadConfig(configFile string, valuesFiles []string, format string, environment string) (*models.Config, error) {
	if configFile == "" {
		configFile = findConfigFile()
	}
	config, err := loadConfigFromFile(configFile)
	if err != nil {
		return nil, err
	}

	if environment != "" {
		envConfig, exists := config.Environments[environment]
		if !exists {
			return nil, fmt.Errorf("environment %s not found in chartscan.yaml", environment)
		}
		config.ValuesFiles = envConfig.ValuesFiles
	}

	configDir := filepath.Dir(configFile)
	if config.ChartPath != "" {
		config.ChartPath = resolvePath(configDir, config.ChartPath)
	}
	for i, vf := range config.ValuesFiles {
		config.ValuesFiles[i] = resolvePath(configDir, vf)
	}

	if len(valuesFiles) > 0 {
		config.ValuesFiles = valuesFiles
	}
	if format != "" {
		config.Format = format
	}
	if config.Format == "" {
		config.Format = "pretty"
	}
	return config, nil
}

func resolvePath(baseDir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(baseDir, path)
}

// processCharts scans chart directories concurrently and returns the results in
// the same order, with the total count of invalid charts.
func processCharts(chartDirs []string, config models.Config, setValues []string) ([]models.Result, int) {
	s := spinner.New(spinner.CharSets[4], 100*time.Millisecond)
	s.Start()
	defer s.Stop()

	results := make([]models.Result, len(chartDirs))
	slots := make(chan struct{}, runtime.NumCPU()) // each scan runs a helm process
	var wg sync.WaitGroup
	for i, chartDir := range chartDirs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()

			s.Lock()
			s.Suffix = fmt.Sprintf(" Scanning: %s", chartDir)
			s.Unlock()

			success, errors, values, undefinedValues := renderer.ScanHelmChart(chartDir, config.ValuesFiles, setValues)
			results[i] = models.Result{
				ChartPath:       chartDir,
				Success:         success,
				Errors:          errors,
				Values:          values,
				UndefinedValues: undefinedValues,
			}
		})
	}
	wg.Wait()

	invalidCharts := 0
	for _, result := range results {
		if !result.Success {
			invalidCharts++
		}
	}
	return results, invalidCharts
}
