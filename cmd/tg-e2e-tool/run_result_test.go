package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/config"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/engine"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/mtproto"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/protocol"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/runlock"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/state"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/triage"
)

type localAuthorized struct {
	calls    int
	err      error
	identity *testControlSession
}

func (c *localAuthorized) controlIdentity(*mtproto.Session) controlSession {
	if c.identity != nil {
		return c.identity
	}
	return &testControlSession{self: 42, users: map[string]int64{"@fake": 900}}
}

type testControlSession struct {
	self  int64
	users map[string]int64
}

func (s *testControlSession) SelfID() int64 {
	return s.self
}

func (s *testControlSession) ResolveUserID(_ context.Context, chat string) (int64, error) {
	return s.users[chat], nil
}

const fakeControlBinding = "bound-test-instance"
const fakeControlIdentity = `{"user_id":42,"bot_id":900,"binding":"` + fakeControlBinding + `"}`
const fakeControlSuccess = `{"ok":true}`

func (c *localAuthorized) RunAuthorized(ctx context.Context, fn func(context.Context, *mtproto.Session) error) error {
	c.calls++
	if c.err != nil {
		return c.err
	}
	return fn(ctx, nil) // Sleep-only scenarios need no Telegram transport.
}

type localTransport struct{ engine.Transport }

func (*localTransport) SyncChat(context.Context, string, int, int) (state.ChatState, error) {
	return state.ChatState{Messages: []state.VisibleMessage{{ID: 1, Sender: "bot", Text: "ready"}}}, nil
}
func localConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	return config.Config{SessionPath: filepath.Join(root, "sessions", "user.json"), TranscriptOutputDir: filepath.Join(root, "transcripts"), SyncInterval: time.Millisecond, HistoryWindow: 10}
}
func localScenario(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

const sleepScenario = "{\"id\":\"sleep\",\"action\":\"sleep\",\"chat\":\"@fake\",\"timeout_ms\":1}\n"

func readResult(t *testing.T, cfg config.Config) (runScenarioArtifactMap, []triage.SummaryRow) {
	t.Helper()
	var manifest runScenarioArtifactMap
	var rows []triage.SummaryRow
	body, err := os.ReadFile(filepath.Join(cfg.TranscriptOutputDir, lastRunArtifactsFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(filepath.Join(cfg.TranscriptOutputDir, lastRunSummaryJSONFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatal(err)
	}
	return manifest, rows
}

func TestBlockOwnershipIncludesResetExecutionAndCleanup(t *testing.T) {
	cfg := localConfig(t)
	t.Setenv("CHAT", "@fake")
	path := localScenario(t, "ok.jsonl", sleepScenario)
	requests := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		lock, err := runlock.Acquire(cfg.RuntimeLockPath())
		if err == nil {
			lock.Release()
			t.Error("control request outside runtime lock")
		}
		if !errors.Is(err, runlock.ErrAlreadyLocked) {
			t.Errorf("lock error: %v", err)
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(fakeControlIdentity))
			return
		}
		_, _ = w.Write([]byte(fakeControlSuccess))
	}))
	defer server.Close()
	client := &localAuthorized{}
	t.Setenv("CONTROL_URL", server.URL)
	args := []string{"--clear-time", path}
	owner, err := runlock.Acquire(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := runBlockCommand(cfg, client, args); !errors.Is(err, runlock.ErrAlreadyLocked) {
		t.Fatalf("second owner: %v", err)
	}
	if len(requests) != 0 || client.calls != 0 {
		t.Fatal("second owner changed state")
	}
	if err := cleanArtifacts(cfg, t.TempDir()); !errors.Is(err, runlock.ErrAlreadyLocked) {
		t.Fatalf("clean during run: %v", err)
	}
	if _, err := os.Stat(cfg.RuntimeLockPath()); err != nil {
		t.Fatal("clean removed lock", err)
	}
	owner.Release()
	if err := runBlockCommand(cfg, client, args); err != nil {
		t.Fatal(err)
	}
	if client.calls != 1 {
		t.Fatalf("authorization calls = %d, want 1", client.calls)
	}
	if strings.Join(requests, ",") != "/control/e2e/identity,/control/e2e/actions/reset,/control/e2e/actions/time/clear" {
		t.Fatal(requests)
	}
	manifest, rows := readResult(t, cfg)
	if manifest.Status != "passed" || rows[0].ExecutionStatus != "passed" || rows[0].PropertyStatus != "not_checked" {
		t.Fatalf("%+v %+v", manifest, rows)
	}
}

func TestBlockAuthorizationFailureLeavesControlUntouched(t *testing.T) {
	cfg := localConfig(t)
	t.Setenv("CHAT", "@fake")
	path := localScenario(t, "ok.jsonl", sleepScenario)
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
	}))
	defer server.Close()
	t.Setenv("CONTROL_URL", server.URL)

	rejection := errors.New("no authorized MTProto session")
	client := &localAuthorized{err: rejection}
	if err := runBlockCommand(cfg, client, []string{"--clear-time", path}); !errors.Is(err, rejection) {
		t.Fatalf("error = %v, want %v", err, rejection)
	}
	close(requests)
	var got []string
	for request := range requests {
		got = append(got, request)
	}
	if len(got) != 0 || client.calls != 1 {
		t.Errorf("control requests = %v, authorization calls = %d, want no requests and one authorization", got, client.calls)
	}
	manifest, rows := readResult(t, cfg)
	if manifest.Status != "failed" || len(rows) != 2 || rows[0].ExecutionStatus != "not_run" || rows[1].FailureStage != "authorize" {
		t.Fatalf("unexpected failure receipt: %+v %+v", manifest, rows)
	}
}

func TestBlockReportsResetAndCleanupErrorsAndInvalidatesOldRun(t *testing.T) {
	for _, failPath := range []string{"/control/e2e/actions/reset", "/control/e2e/actions/time/clear"} {
		t.Run(failPath, func(t *testing.T) {
			cfg := localConfig(t)
			t.Setenv("CHAT", "@fake")
			client := &localAuthorized{}
			path := localScenario(t, "ok.jsonl", sleepScenario)
			if err := runScenarioCommand(cfg, client, []string{path}); err != nil {
				t.Fatal(err)
			}
			old, _ := readResult(t, cfg)
			t.Setenv("CONTROL_URL", "http://127.0.0.1:0")
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path)
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(fakeControlIdentity))
					return
				}
				if r.URL.Path == failPath {
					http.Error(w, "failed", 503)
					return
				}
				_, _ = w.Write([]byte(fakeControlSuccess))
			}))
			defer server.Close()
			err := runBlockCommand(cfg, client, []string{"--control-url", server.URL, "--clear-time", path})
			if err == nil || !strings.Contains(err.Error(), failPath) {
				t.Fatalf("expected %s: %v", failPath, err)
			}
			if !slices.Equal(requests, []string{"/control/e2e/identity", "/control/e2e/actions/reset", "/control/e2e/actions/time/clear"}) {
				t.Fatalf("control requests = %v, want identity then reset and cleanup at the CLI override", requests)
			}
			manifest, rows := readResult(t, cfg)
			if manifest.RunID == old.RunID || manifest.Status != "failed" {
				t.Fatalf("stale/green result: %+v", manifest)
			}
			want := "passed"
			if failPath == "/control/e2e/actions/reset" {
				want = "not_run"
			}
			if rows[0].Status != want {
				t.Fatalf("rows: %+v", rows)
			}
			if rows[len(rows)-1].FailureStage == "" {
				t.Fatal("no failure stage")
			}
		})
	}
}

func TestRunPreservesCompletedScenarioParseFailureAndPendingRemainder(t *testing.T) {
	cfg := localConfig(t)
	client := &localAuthorized{}
	first := localScenario(t, "first.jsonl", sleepScenario)
	bad := localScenario(t, "bad.jsonl", sleepScenario+"{invalid json}\n")
	last := localScenario(t, "last.jsonl", sleepScenario)
	err := runScenarioCommand(cfg, client, []string{first, bad, last})
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("parse error: %v", err)
	}
	manifest, rows := readResult(t, cfg)
	if len(rows) != 3 || rows[0].Status != "passed" || rows[1].Status != "failed" || rows[1].FailureStage != "read" || rows[2].Status != "not_run" {
		t.Fatalf("rows: %+v", rows)
	}
	if !rows[2].StartedAt.IsZero() || !rows[2].FinishedAt.IsZero() {
		t.Fatal("invented pending execution time")
	}
	if rows[1].RunID != manifest.RunID || rows[0].RunStatus != "failed" {
		t.Fatal("unbound result")
	}
	for _, row := range rows[:2] {
		if _, err := os.Stat(row.RawJSON); err != nil {
			t.Fatal(err)
		}
	}
	if err := runScenarioCommand(cfg, client, []string{first}); err != nil {
		t.Fatal(err)
	}
	current, _ := readResult(t, cfg)
	if current.RunID == manifest.RunID {
		t.Fatal("run id reused")
	}
	if _, err := os.Stat(rows[0].RawJSON); err != nil {
		t.Fatal("previous useful result lost", err)
	}
}

func TestRunRejectsAnEmptyFileScenarioAndPreservesEarlierEvidence(t *testing.T) {
	for _, input := range []struct{ name, content string }{
		{"zero bytes", ""},
		{"only comments and blank lines", "\n  # notes, no command\n \t\n"},
	} {
		t.Run(input.name, func(t *testing.T) {
			cfg := localConfig(t)
			client := &localAuthorized{}
			first := localScenario(t, "first.jsonl", sleepScenario)
			empty := localScenario(t, "empty.jsonl", input.content)
			last := localScenario(t, "last.jsonl", sleepScenario)
			err := runScenarioCommand(cfg, client, []string{first, empty, last})
			if err == nil || !strings.Contains(err.Error(), "scenario has no commands") {
				t.Fatalf("expected an empty scenario error, got %v", err)
			}
			manifest, rows := readResult(t, cfg)
			if manifest.Status != "failed" || len(rows) != 3 || rows[0].Status != "passed" ||
				rows[1].Status != "failed" || rows[1].FailureStage != "read" ||
				rows[1].PropertyStatus != "not_checked" || rows[2].Status != "not_run" {
				t.Fatalf("unexpected result: status=%q rows=%+v", manifest.Status, rows)
			}
			if _, err := os.Stat(rows[0].RawJSON); err != nil {
				t.Fatalf("preceding evidence lost: %v", err)
			}
		})
	}
}

func TestInteractiveStreamCanEndWithNoCommands(t *testing.T) {
	err := runCommandStream(context.Background(), nil, func(fn func(protocol.Command) error) error {
		return protocol.ReadCommands(strings.NewReader(" \n# done\n"), fn)
	})
	if err != nil {
		t.Fatalf("empty interactive stream failed: %v", err)
	}
}

func TestRunReportsMissingInputAndAuthorizationFailure(t *testing.T) {
	for _, authError := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "authorization"}[authError], func(t *testing.T) {
			cfg := localConfig(t)
			client := &localAuthorized{}
			path := filepath.Join(t.TempDir(), "missing.jsonl")
			if authError {
				path = localScenario(t, "ok.jsonl", sleepScenario)
				client.err = errors.New("authorization unavailable")
			}
			if err := runScenarioCommand(cfg, client, []string{path}); err == nil {
				t.Fatal("expected failure")
			}
			manifest, rows := readResult(t, cfg)
			if manifest.Status != "failed" || rows[0].Status != "not_run" {
				t.Fatalf("%+v %+v", manifest, rows)
			}
		})
	}
}

func TestRunReportsArtifactAndSummaryWriteFailure(t *testing.T) {
	for _, summaryFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "artifact", true: "summary"}[summaryFailure], func(t *testing.T) {
			cfg := localConfig(t)
			err := runRecorded(cfg, []string{"one", "two"}, func(result *runResult) error {
				if summaryFailure {
					path := filepath.Join(cfg.TranscriptOutputDir, lastRunSummaryTextFile)
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				} else {
					// Fail just text output, retaining the independently written raw JSON.
					if err := os.Mkdir(filepath.Join(result.cfg.TranscriptOutputDir, "001-one.txt"), 0700); err != nil {
						t.Fatal(err)
					}
				}
				return result.execute(context.Background(), &localTransport{}, []scenarioSource{
					commandScenarioSource("one", "one", []protocol.Command{{Action: "assert_visible_text", Chat: "@fake", Text: "ready", TimeoutMS: 50}}),
					commandScenarioSource("two", "two", []protocol.Command{{Action: "sleep", Chat: "@fake", TimeoutMS: 1}}),
				})
			})
			if err == nil {
				t.Fatal("write error returned success")
			}
			manifest, rows := readResult(t, cfg)
			if manifest.Status != "failed" || rows[0].RunStatus != "failed" {
				t.Fatalf("green after write failure: %+v %+v", manifest, rows)
			}
			if rows[0].ExecutionStatus != "passed" || rows[0].PropertyStatus != "assertions_passed" {
				t.Fatalf("execution evidence lost: %+v", rows[0])
			}
			if _, err := os.Stat(rows[0].RawJSON); err != nil {
				t.Fatal("partial JSON lost", err)
			}
			if !summaryFailure && (rows[0].Status != "failed" || rows[1].Status != "not_run" || rows[0].RawText != "") {
				t.Fatalf("bad partial result: %+v", rows)
			}
		})
	}
}

func TestCleanPreservesLockIdentityAndProtectsShortSessionPath(t *testing.T) {
	cfg := localConfig(t)
	root := t.TempDir()
	h, err := runlock.Acquire(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	before, err := os.Stat(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanArtifacts(cfg, root); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("lock inode changed")
	}
	for _, name := range []string{"x", "ab"} {
		cfg.SessionPath = filepath.Join(cfg.TranscriptOutputDir, name)
		if err := os.MkdirAll(cfg.TranscriptOutputDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.SessionPath, []byte("user session"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := cleanArtifacts(cfg, root); err == nil {
			t.Fatal("clean allowed session-containing output")
		}
		if _, err := os.Stat(cfg.SessionPath); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFixturesBlockedThroughCLIAndMakeBeforeAnyWrites(t *testing.T) {
	cfg := localConfig(t)
	fixtureDir := filepath.Join(t.TempDir(), "fixtures")
	t.Setenv("TG_E2E_FIXTURE_DIR", fixtureDir)
	t.Setenv("TG_E2E_SESSION_PATH", cfg.SessionPath)
	t.Setenv("TG_E2E_TRANSCRIPT_DIR", cfg.TranscriptOutputDir)
	t.Setenv("TG_E2E_APP_ID", "0")
	owner, err := runlock.Acquire(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if err := runFixturesCommand(cfg, t.TempDir()); !errors.Is(err, runlock.ErrAlreadyLocked) {
		t.Fatalf("fixtures did not honor lock: %v", err)
	}
	if code := run([]string{"fixtures"}, os.Stdin, os.Stdout, os.Stderr); code != 1 {
		t.Fatalf("CLI exit=%d", code)
	}
	cmd := exec.Command("make", "-f", filepath.Join(detectRepoRoot(), "Makefile"), "fixtures", "CLI="+os.Args[0]+" -test.run=TestFixturesCLIHelperProcess --")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "GO_WANT_FIXTURES_CLI_HELPER=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), runlock.ErrAlreadyLocked.Error()) {
		t.Fatalf("make fixtures: %v\n%s", err, output)
	}
	if _, err := os.Stat(fixtureDir); !os.IsNotExist(err) {
		t.Fatalf("fixtures touched before ownership: %v", err)
	}
}

func TestFixturesCLIHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FIXTURES_CLI_HELPER") != "1" {
		return
	}
	os.Exit(run([]string{"fixtures"}, os.Stdin, os.Stdout, os.Stderr))
}

func TestSuiteFixtureGenerationFailureIsPartOfCurrentRun(t *testing.T) {
	cfg := localConfig(t)
	root := t.TempDir()
	client := &localAuthorized{}
	t.Setenv("CHAT", "@fake")
	t.Setenv("TG_E2E_FIXTURE_DIR", "")
	t.Setenv("PATH", t.TempDir())
	err := runSuiteCommand(cfg, client, root)
	if err == nil || !strings.Contains(err.Error(), "ffmpeg is required") || client.calls != 0 {
		t.Fatalf("err=%v authorization=%d", err, client.calls)
	}
	manifest, rows := readResult(t, cfg)
	if manifest.Status != "failed" || rows[len(rows)-1].FailureStage != "prepare" {
		t.Fatalf("%+v %+v", manifest, rows)
	}
	for _, row := range rows[:len(rows)-1] {
		if row.Status != "not_run" {
			t.Fatalf("scenario ran after generation failure: %+v", row)
		}
	}
	owner, err := runlock.Acquire(cfg.RuntimeLockPath())
	if err != nil {
		t.Fatal("ownership was not released", err)
	}
	defer owner.Release()
}

func TestSuiteRunsWithLocalControlAndExistingFixtures(t *testing.T) {
	cfg := localConfig(t)
	root := t.TempDir()
	t.Setenv("CHAT", "@fake")
	t.Setenv("TG_E2E_FIXTURE_DIR", "")
	t.Setenv("PATH", t.TempDir())

	// The production suite runs all phases against temporary JSONL. Sleep has
	// no transport dependency, so localAuthorized cannot contact Telegram.
	planned := defaultSuite.plannedPaths(root)
	fixtures := defaultSuite.requiredFixturePaths(root)
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range planned {
		write(path, sleepScenario)
	}
	for _, path := range fixtures {
		write(path, "existing local fixture")
	}

	for _, failDue := range []bool{false, true} {
		t.Run(map[bool]string{false: "all phases", true: "controlled failure"}[failDue], func(t *testing.T) {
			requests := []string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(fakeControlIdentity))
					return
				}
				if r.Header.Get(controlBindingHeader) != fakeControlBinding {
					t.Error("suite POST did not carry the verified instance binding")
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				if failDue && r.URL.Path == "/control/e2e/actions/jobs/run-due" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(fakeControlSuccess))
			}))
			defer server.Close()
			t.Setenv("CONTROL_URL", server.URL)
			client := &localAuthorized{}
			err := runSuiteCommand(cfg, client, root)
			if client.calls != 1 || (err != nil) != failDue {
				t.Fatalf("run error=%v authorization calls=%d", err, client.calls)
			}
			want := []string{"GET /control/e2e/identity", "POST /control/e2e/actions/time/clear", "POST /control/e2e/actions/reset",
				"POST /control/e2e/actions/reset", "POST /control/e2e/actions/time/set", "POST /control/e2e/actions/jobs/run-due"}
			if !failDue {
				want = append(want, "POST /control/e2e/actions/digests/reconcile")
			}
			want = append(want, "POST /control/e2e/actions/time/clear")
			if !failDue {
				want = append(want, "POST /control/e2e/actions/reset", "POST /control/e2e/actions/reset")
			}
			if !slices.Equal(requests, want) {
				t.Fatalf("control requests = %v, want %v", requests, want)
			}

			manifest, rows := readResult(t, cfg)
			status, completed := "passed", len(planned)
			if failDue {
				status, completed = "failed", len(defaultSuite.scenarioPaths(root))+len(defaultSuite.timedSetupPaths(root))
				if len(rows) != len(planned)+1 || rows[len(planned)].FailureStage != "prepare" {
					t.Fatalf("missing current run failure: rows=%d", len(rows))
				}
			} else if len(rows) != len(planned) {
				t.Fatalf("published %d rows for %d scenarios", len(rows), len(planned))
			}
			if manifest.Status != status {
				t.Fatalf("manifest status = %s, want %s", manifest.Status, status)
			}
			for i, path := range planned {
				wantExecution := "not_run"
				if i < completed {
					wantExecution = "passed"
				}
				row := rows[i]
				if row.ScenarioPath != path || row.ExecutionStatus != wantExecution || row.PropertyStatus != "not_checked" {
					t.Fatalf("unexpected scenario result at %d: %+v", i, row)
				}
			}
		})
	}
	t.Run("wrong chat in final phase", func(t *testing.T) {
		write(planned[len(planned)-1], strings.ReplaceAll(sleepScenario, "@fake", "@other"))
		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			_, _ = w.Write([]byte(fakeControlIdentity))
		}))
		defer server.Close()
		t.Setenv("CONTROL_URL", server.URL)
		client := &localAuthorized{identity: &testControlSession{self: 42, users: map[string]int64{"@fake": 900, "@other": 901}}}
		if err := runSuiteCommand(cfg, client, root); err == nil || !strings.Contains(err.Error(), "control bot") {
			t.Fatalf("run error=%v, want wrong-target rejection", err)
		}
		if !slices.Equal(requests, []string{"GET /control/e2e/identity"}) {
			t.Fatalf("control requests = %v, want identity GET only", requests)
		}
	})
	for _, path := range fixtures {
		body, err := os.ReadFile(path)
		if err != nil || string(body) != "existing local fixture" {
			t.Fatalf("fixture changed: %s %v", body, err)
		}
	}
}
