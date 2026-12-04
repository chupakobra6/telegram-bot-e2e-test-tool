package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/config"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/fixturegen"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/mtproto"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/textcase"
)

const controlRequestTimeout = 3 * time.Minute
const maxControlResponseBytes = 1 << 20

type builtInSuite struct {
	coreScenarioRelPaths  []string
	timedSetupRelPaths    []string
	timedObserveRelPaths  []string
	timedCloseRelPaths    []string
	timedCleanupRelPaths  []string
	paginationRelPaths    []string
	rapidOrderingRelPaths []string
	requiredFixtureNames  []string
}

var defaultSuite = builtInSuite{
	coreScenarioRelPaths: []string{
		"examples/suite/01-start-and-stale-dashboard.jsonl",
		"examples/suite/02-dashboard-navigation-and-settings.jsonl",
		"examples/suite/03-text-fast-path-complete.jsonl",
		"examples/suite/04-name-only-edit-name.jsonl",
		"examples/suite/05-edit-date-valid-invalid.jsonl",
		"examples/suite/06-unsupported-document.jsonl",
		"examples/suite/07-photo-unsupported.jsonl",
		"examples/suite/08-product-close-and-stats.jsonl",
		"examples/suite/09-voice-flow.jsonl",
		"examples/suite/10-audio-flow.jsonl",
		"examples/suite/21-draft-incomplete-and-delete.jsonl",
		"examples/suite/22-product-discarded-and-deleted.jsonl",
	},
	timedSetupRelPaths: []string{
		"examples/helpers/00-home-ready.jsonl",
		"examples/suite/11-timed-digest-setup.jsonl.tmpl",
	},
	timedObserveRelPaths: []string{
		"examples/suite/12-timed-digest-observe.jsonl",
	},
	timedCloseRelPaths: []string{
		"examples/suite/13-timed-digest-close-product.jsonl.tmpl",
	},
	timedCleanupRelPaths: []string{
		"examples/suite/14-timed-digest-cleanup-observe.jsonl",
	},
	paginationRelPaths: []string{
		"examples/helpers/00-home-ready.jsonl",
		"examples/suite/15-dashboard-pagination.jsonl.tmpl",
	},
	rapidOrderingRelPaths: []string{
		"examples/helpers/00-home-ready.jsonl",
		"examples/suite/16-rapid-interaction-ordering.jsonl",
	},
	requiredFixtureNames: []string{
		fixturegen.PhotoFixtureName,
		fixturegen.DocumentFixtureName,
		fixturegen.VoiceFixtureName,
		fixturegen.AudioFixtureName,
	},
}

type authorizedClient interface {
	RunAuthorized(context.Context, func(context.Context, *mtproto.Session) error) error
}

func runScenarioCommand(cfg config.Config, client authorizedClient, scenarioPaths []string) error {
	if len(scenarioPaths) < 1 {
		return fmt.Errorf("run-scenario requires at least one JSONL path")
	}
	return runRecorded(cfg, scenarioPaths, func(result *runResult) error {
		sources, err := pathScenarioSources(scenarioPaths, strings.TrimSpace(os.Getenv("CHAT")), nil)
		if err != nil {
			return atStage("read", err)
		}
		return runAuthorizedScenarioSources(client, result, sources)
	})
}

func runBlockCommand(cfg config.Config, client controlClient, args []string) error {
	fs := flag.NewFlagSet("run-block", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	noReset := fs.Bool("no-reset", false, "skip the Shelfy reset before the block")
	clearTime := fs.Bool("clear-time", false, "clear dev time after the block exits")
	controlURL := fs.String("control-url", defaultControlURL(), "dev control base URL")
	runPrefix := fs.String("run-prefix", defaultRunPrefix(), "prefix used when rendering .jsonl.tmpl scenarios")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(fs.Args()) < 1 {
		return fmt.Errorf("run-block requires at least one scenario path")
	}
	return runRecorded(cfg, fs.Args(), func(result *runResult) error {
		targetChat := strings.TrimSpace(os.Getenv("CHAT"))
		if targetChat == "" {
			return atStage("prepare", fmt.Errorf("CHAT is required"))
		}
		sources, err := pathScenarioSources(fs.Args(), targetChat, runPrefix)
		if err != nil {
			return atStage("read", err)
		}
		return atStage("authorize", client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) (runErr error) {
			var control boundControl
			if !*noReset || *clearTime {
				verified, err := bindControlScenarios(ctx, client.controlIdentity(session), *controlURL, targetChat, sources)
				if err != nil {
					return atStage("prepare", err)
				}
				control, sources = verified.control, verified.sources
			}
			if *clearTime {
				defer func() {
					runErr = errors.Join(runErr, atStage("cleanup", control.post("/time/clear")))
				}()
			}
			if !*noReset {
				if err := control.post("/reset"); err != nil {
					return atStage("prepare", err)
				}
			}
			fmt.Fprintf(os.Stderr, "RUN_PREFIX=%s\n", *runPrefix)
			return result.execute(ctx, session, sources)
		}))
	})
}

func runTextMatrixCommand(cfg config.Config, client authorizedClient, args []string) error {
	fs := flag.NewFlagSet("run-text-matrix", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	casesFile := fs.String("cases", strings.TrimSpace(os.Getenv("CASES")), "path to the text cases file")
	cancelButton := fs.String("cancel-button", defaultString(strings.TrimSpace(os.Getenv("CANCEL_BUTTON_TEXT")), "↩️ Отмена"), "cleanup button text for the transient draft")
	waitTimeoutMS := fs.Int("wait-timeout-ms", defaultInt(os.Getenv("WAIT_TIMEOUT_MS"), 12000), "timeout for wait actions")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runRecorded(cfg, []string{*casesFile}, func(result *runResult) error {
		targetChat := strings.TrimSpace(os.Getenv("CHAT"))
		if targetChat == "" {
			return fmt.Errorf("CHAT is required")
		}
		if strings.TrimSpace(*casesFile) == "" {
			return fmt.Errorf("CASES or --cases is required")
		}
		resolvedCases := resolveInputPath(*casesFile)
		body, err := os.ReadFile(resolvedCases)
		if err != nil {
			return fmt.Errorf("read cases file: %w", err)
		}

		sources := make([]scenarioSource, 0)
		lines := strings.Split(string(body), "\n")
		caseIndex := 0
		for _, line := range lines {
			phrase := strings.TrimSpace(line)
			if phrase == "" || strings.HasPrefix(phrase, "#") {
				continue
			}
			caseIndex++
			fmt.Fprintf(os.Stdout, "==> text case %d: %s\n", caseIndex, phrase)
			commands := textcase.Render(targetChat, phrase, *cancelButton, *waitTimeoutMS)
			path := fmt.Sprintf("%s#%02d", resolvedCases, caseIndex)
			prefix := fmt.Sprintf("case-%02d", caseIndex)
			sources = append(sources, commandScenarioSource(path, prefix, commands))
		}
		if len(sources) == 0 {
			return fmt.Errorf("no runnable cases found in %s", resolvedCases)
		}

		result.entries = nil
		for _, source := range sources {
			result.plan([]string{source.ScenarioPath})
		}
		if err := result.publish(cfg, "running"); err != nil {
			return atStage("save", err)
		}
		if err := runAuthorizedScenarioSources(client, result, sources); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "text matrix completed")
		return nil
	})
}

func runSuiteCommand(cfg config.Config, client controlClient, repoRoot string) error {
	return runRecorded(cfg, defaultSuite.plannedPaths(repoRoot), func(result *runResult) error {
		targetChat := strings.TrimSpace(os.Getenv("CHAT"))
		if targetChat == "" {
			return atStage("prepare", fmt.Errorf("CHAT is required"))
		}
		if err := prepareSuiteFixtures(repoRoot); err != nil {
			return atStage("prepare", err)
		}
		controlURL := defaultControlURL()
		return atStage("authorize", client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			prefix := defaultRunPrefix()
			sources, err := pathScenarioSources(defaultSuite.plannedPaths(repoRoot), targetChat, &prefix)
			if err != nil {
				return atStage("read", err)
			}
			bound, err := bindControlScenarios(ctx, client.controlIdentity(session), controlURL, targetChat, sources)
			if err != nil {
				return atStage("prepare", err)
			}
			byPath := make(map[string]scenarioSource, len(bound.sources))
			for _, source := range bound.sources {
				byPath[source.ScenarioPath] = source
			}
			if err := bound.control.post("/time/clear"); err != nil {
				return atStage("prepare", err)
			}
			if err := bound.control.post("/reset"); err != nil {
				return atStage("prepare", err)
			}
			if err := runSuitePhase(ctx, session, result, "core", defaultSuite.scenarioPaths(repoRoot), byPath); err != nil {
				return err
			}
			if err := runTimedDigestSuite(ctx, session, repoRoot, bound.control, result, byPath); err != nil {
				return err
			}
			if err := bound.control.post("/reset"); err != nil {
				return atStage("prepare", err)
			}
			if err := runSuitePhase(ctx, session, result, "pagination", defaultSuite.paginationPaths(repoRoot), byPath); err != nil {
				return err
			}
			if err := bound.control.post("/reset"); err != nil {
				return atStage("prepare", err)
			}
			return runSuitePhase(ctx, session, result, "ordering", defaultSuite.rapidOrderingPaths(repoRoot), byPath)
		}))
	})
}

func runAuthorizedScenarioSources(client authorizedClient, result *runResult, sources []scenarioSource) error {
	return atStage("authorize", client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
		return result.execute(ctx, session, sources)
	}))
}

func pathScenarioSources(paths []string, targetChat string, runPrefix *string) ([]scenarioSource, error) {
	sources := make([]scenarioSource, 0, len(paths))
	for _, path := range paths {
		source, err := pathScenarioSource(path, targetChat, runPrefix)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func (s builtInSuite) plannedPaths(repoRoot string) []string {
	paths := s.scenarioPaths(repoRoot)
	paths = append(paths, s.timedSetupPaths(repoRoot)...)
	paths = append(paths, s.timedObservePaths(repoRoot)...)
	paths = append(paths, s.timedClosePaths(repoRoot)...)
	paths = append(paths, s.timedCleanupPaths(repoRoot)...)
	paths = append(paths, s.paginationPaths(repoRoot)...)
	paths = append(paths, s.rapidOrderingPaths(repoRoot)...)
	return paths
}

func (s builtInSuite) scenarioPaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.coreScenarioRelPaths)
}

func (s builtInSuite) timedSetupPaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.timedSetupRelPaths)
}

func (s builtInSuite) timedObservePaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.timedObserveRelPaths)
}

func (s builtInSuite) timedClosePaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.timedCloseRelPaths)
}

func (s builtInSuite) timedCleanupPaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.timedCleanupRelPaths)
}

func (s builtInSuite) paginationPaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.paginationRelPaths)
}

func (s builtInSuite) rapidOrderingPaths(repoRoot string) []string {
	return builtInRepoPaths(repoRoot, s.rapidOrderingRelPaths)
}

func (s builtInSuite) requiredFixturePaths(repoRoot string) []string {
	paths := make([]string, 0, len(s.requiredFixtureNames))
	for _, name := range s.requiredFixtureNames {
		paths = append(paths, builtInRepoPath(repoRoot, filepath.Join("artifacts", "fixtures", name)))
	}
	return paths
}

func defaultControlURL() string {
	if value := strings.TrimSpace(os.Getenv("CONTROL_URL")); value != "" {
		return value
	}
	return "http://127.0.0.1:8081"
}

func defaultRunPrefix() string {
	if value := strings.TrimSpace(os.Getenv("RUN_PREFIX")); value != "" {
		return value
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())[:10]
}

func (c boundControl) post(action string) error {
	return c.postJSON(action, nil)
}

func (c boundControl) postJSON(action string, payload any) error {
	path := controlActionPrefix + action
	var bodyReader *bytes.Reader
	if payload == nil {
		bodyReader = bytes.NewReader(nil)
	} else {
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(controlBindingHeader, c.binding)
	resp, err := controlHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("control endpoint %s returned HTTP %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxControlResponseBytes+1))
	if err != nil {
		return fmt.Errorf("could not read response from control endpoint %s: %w", path, err)
	}
	if len(body) > maxControlResponseBytes {
		return fmt.Errorf("control endpoint %s response exceeds %d bytes", path, maxControlResponseBytes)
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(body, &receipt); err != nil || !bytes.Equal(receipt["ok"], []byte("true")) {
		return fmt.Errorf("control endpoint %s: expected a JSON object with ok=true", path)
	}
	return nil
}

func runTimedDigestSuite(ctx context.Context, session *mtproto.Session, repoRoot string, control boundControl, result *runResult, byPath map[string]scenarioSource) (runErr error) {
	if err := control.post("/reset"); err != nil {
		return atStage("prepare", err)
	}
	if err := runSuitePhase(ctx, session, result, "timed-digest-setup", defaultSuite.timedSetupPaths(repoRoot), byPath); err != nil {
		return err
	}
	digestAt, err := nextDigestTriggerTime()
	if err != nil {
		return atStage("prepare", err)
	}
	// Clear time even if set returned an error: the server may have applied it.
	defer func() {
		runErr = errors.Join(runErr, atStage("cleanup", control.post("/time/clear")))
	}()
	if err := control.postJSON("/time/set", map[string]any{"now": digestAt.Format(time.RFC3339)}); err != nil {
		return atStage("prepare", err)
	}
	if err := control.postJSON("/jobs/run-due", map[string]any{"include_maintenance": true}); err != nil {
		return atStage("prepare", err)
	}
	if err := runSuitePhase(ctx, session, result, "timed-digest-observe", defaultSuite.timedObservePaths(repoRoot), byPath); err != nil {
		return err
	}
	if err := runSuitePhase(ctx, session, result, "timed-digest-close", defaultSuite.timedClosePaths(repoRoot), byPath); err != nil {
		return err
	}
	if err := control.post("/digests/reconcile"); err != nil {
		return atStage("prepare", err)
	}
	return runSuitePhase(ctx, session, result, "timed-digest-cleanup", defaultSuite.timedCleanupPaths(repoRoot), byPath)
}

func runSuitePhase(ctx context.Context, session *mtproto.Session, result *runResult, phase string, paths []string, byPath map[string]scenarioSource) error {
	sources := make([]scenarioSource, 0, len(paths))
	for _, path := range paths {
		source, ok := byPath[path]
		if !ok {
			return atStage("read", fmt.Errorf("scenario was not verified: %s", path))
		}
		fmt.Fprintf(os.Stdout, "==> [%s] %s\n", phase, source.ScenarioPath)
		sources = append(sources, source)
	}
	return result.execute(ctx, session, sources)
}

func nextDigestTriggerTime() (time.Time, error) {
	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now().In(location)
	trigger := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, location)
	if !trigger.After(now) {
		trigger = trigger.Add(24 * time.Hour)
	}
	return trigger, nil
}

func builtInRepoPaths(repoRoot string, relPaths []string) []string {
	paths := make([]string, 0, len(relPaths))
	for _, relPath := range relPaths {
		paths = append(paths, builtInRepoPath(repoRoot, relPath))
	}
	return paths
}

func defaultInt(raw string, fallback int) int {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	var value int
	if _, err := fmt.Sscanf(raw, "%d", &value); err != nil {
		return fallback
	}
	return value
}

func defaultString(raw, fallback string) string {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	return raw
}
