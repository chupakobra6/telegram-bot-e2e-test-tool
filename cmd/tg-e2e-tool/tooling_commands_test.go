package main

import (
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/protocol"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/scenario"
)

func TestDefaultSuiteMatchesBundledScenarioFiles(t *testing.T) {
	repoRoot := detectRepoRoot()

	patterns := []string{
		filepath.Join(repoRoot, "examples", "suite", "*.jsonl"),
		filepath.Join(repoRoot, "examples", "suite", "*.jsonl.tmpl"),
	}
	var bundled []string
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("Glob(%q) error = %v", pattern, err)
		}
		for _, match := range matches {
			bundled = append(bundled, match)
		}
	}

	var planned []string
	suiteDir := filepath.Join(repoRoot, "examples", "suite")
	for _, path := range defaultSuite.plannedPaths(repoRoot) {
		if filepath.Dir(path) == suiteDir {
			planned = append(planned, path)
		}
	}
	sort.Strings(bundled)
	sort.Strings(planned)

	if !reflect.DeepEqual(planned, bundled) {
		t.Fatalf("planned suite does not match bundled files:\n plan: %v\nfiles: %v", planned, bundled)
	}
}

func TestDefaultSuiteRequiresAllBundledFixtures(t *testing.T) {
	repoRoot := detectRepoRoot()
	runPrefix := "testrun"
	sources, err := pathScenarioSources(defaultSuite.plannedPaths(repoRoot), "@example_bot", &runPrefix)
	if err != nil {
		t.Fatal(err)
	}
	plannedFixtures := defaultSuite.requiredFixturePaths(repoRoot)
	exercised := make(map[string]bool)
	fixturePrefix := filepath.FromSlash(scenario.DefaultFixtureDir) + string(filepath.Separator)
	for _, source := range sources {
		if err := source.Read(func(cmd protocol.Command) error {
			for _, path := range append([]string{cmd.Path}, cmd.Paths...) {
				if strings.HasPrefix(path, fixturePrefix) {
					exercised[filepath.Join(repoRoot, path)] = true
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for path := range exercised {
		if !slices.Contains(plannedFixtures, path) {
			t.Errorf("suite references %s without preparing it", path)
		}
	}
	for _, path := range plannedFixtures {
		if !exercised[path] {
			t.Errorf("suite prepares unused fixture %s", path)
		}
	}
}

func TestBundledScenariosParse(t *testing.T) {
	repoRoot := detectRepoRoot()
	patterns := []string{
		filepath.Join(repoRoot, "examples", "suite", "*.jsonl"),
		filepath.Join(repoRoot, "examples", "suite", "*.jsonl.tmpl"),
		filepath.Join(repoRoot, "examples", "helpers", "*.jsonl"),
		filepath.Join(repoRoot, "examples", "bench", "*.jsonl"),
		filepath.Join(repoRoot, "examples", "shelfy-smoke.jsonl"),
	}

	files := make([]string, 0)
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("Glob(%q) error = %v", pattern, err)
		}
		files = append(files, matches...)
	}
	sort.Strings(files)

	if len(files) == 0 {
		t.Fatal("expected bundled scenarios")
	}

	for _, file := range files {
		file := file
		t.Run(filepath.Base(file), func(t *testing.T) {
			commands := 0
			runPrefix := "testrun"
			source, err := pathScenarioSource(file, "@example_bot", &runPrefix)
			if err != nil {
				t.Fatalf("pathScenarioSource() error = %v", err)
			}
			err = source.Read(func(_ protocol.Command) error {
				commands++
				return nil
			})
			if err != nil {
				t.Fatalf("ReadWithOptions() error = %v", err)
			}
			if commands == 0 {
				t.Fatal("expected at least one command")
			}
		})
	}
}
