package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestBlockRejectsUnboundControlBeforeAnyMutation(t *testing.T) {
	tests := []struct {
		name        string
		self        int64
		target      string
		tail        string
		status      int
		skipReset   bool
		wantMessage string
	}{
		{"wrong user", 43, "@fake", "", 200, false, "MTProto user"},
		{"wrong bot", 42, "@other", "", 200, false, "control bot"},
		{"second selection", 42, "@fake", "{\"action\":\"select_chat\",\"chat\":\"@other\"}\n", 200, false, "control bot"},
		{"explicit action override", 42, "@fake", "{\"action\":\"sleep\",\"chat\":\"@other\",\"timeout_ms\":1}\n", 200, false, "control bot"},
		{"unbound Bot API note", 42, "@fake", "{\"action\":\"send_bot_note\",\"text\":\"note\"}\n", 200, false, "send_bot_note"},
		{"old or disabled server", 42, "@fake", "", 404, false, "404"},
		{"getMe unavailable", 42, "@fake", "", 502, false, "502"},
		{"cleanup only wrong user", 43, "@fake", "", 200, true, "MTProto user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := localConfig(t)
			t.Setenv("CHAT", tt.target)
			path := localScenario(t, "block.jsonl", sleepScenario+tt.tail)
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(fakeControlIdentity))
			}))
			defer server.Close()
			t.Setenv("CONTROL_URL", server.URL)
			client := &localAuthorized{identity: &testControlSession{self: tt.self, users: map[string]int64{"@fake": 900, "@other": 901}}}
			args := []string{"--clear-time"}
			if tt.skipReset {
				args = append(args, "--no-reset")
			}
			err := runBlockCommand(cfg, client, append(args, path))
			if err == nil || !strings.Contains(err.Error(), tt.wantMessage) {
				t.Fatalf("error = %v, want %q", err, tt.wantMessage)
			}
			if !slices.Equal(requests, []string{"GET /control/e2e/identity"}) {
				t.Fatalf("control requests = %v, want identity GET only", requests)
			}
		})
	}
}

func TestBlockExecutesVerifiedSnapshotAndAllowsWithoutControl(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"snapshot", nil, []string{"GET /control/e2e/identity", "POST /control/e2e/actions/reset"}},
		{"without control", []string{"--no-reset"}, nil},
		{"cleanup only", []string{"--no-reset", "--clear-time"}, []string{"GET /control/e2e/identity", "POST /control/e2e/actions/time/clear"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := localConfig(t)
			t.Setenv("CHAT", "@fake")
			path := localScenario(t, "block.jsonl", sleepScenario)
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.Method == http.MethodPost && r.Header.Get(controlBindingHeader) != fakeControlBinding {
					t.Error("POST did not carry the verified instance binding")
				}
				switch r.URL.Path {
				case "/control/e2e/identity":
					_, _ = w.Write([]byte(fakeControlIdentity))
				case "/control/e2e/actions/reset":
					if err := os.WriteFile(path, []byte(`{"action":"select_chat","chat":"@other"}`), 0600); err != nil {
						t.Error(err)
					}
				}
			}))
			defer server.Close()
			t.Setenv("CONTROL_URL", server.URL)
			if err := runBlockCommand(cfg, &localAuthorized{}, append(tt.args, path)); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(requests, tt.want) {
				t.Fatalf("control requests=%v, want %v", requests, tt.want)
			}
		})
	}
}

func TestBlockRejectsLegacyIdentityWithoutBinding(t *testing.T) {
	cfg := localConfig(t)
	t.Setenv("CHAT", "@fake")
	path := localScenario(t, "block.jsonl", sleepScenario)
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"user_id":42,"bot_id":900}`))
	}))
	defer server.Close()
	t.Setenv("CONTROL_URL", server.URL)
	err := runBlockCommand(cfg, &localAuthorized{}, []string{"--clear-time", path})
	if err == nil || !strings.Contains(err.Error(), "missing its instance binding") {
		t.Fatalf("older server error = %v, want missing binding", err)
	}
	if !slices.Equal(requests, []string{"GET /control/e2e/identity"}) {
		t.Fatalf("control requests = %v, want identity GET only", requests)
	}
}
