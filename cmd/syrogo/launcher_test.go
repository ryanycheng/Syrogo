package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ryanycheng/Syrogo/internal/config"
)

func TestParseLauncherOptionsInfersBaseURLFromConfig(t *testing.T) {
	configPath := writeLauncherConfig(t, `
listeners:
  - name: "admin"
    listen: ":23234"
    inbounds: ["admin-entry"]
  - name: "debug"
    listen: ":23235"
    inbounds: ["responses-entry"]
clients:
  - name: "responses-key"
    token: "token"
inbounds:
  - name: "admin-entry"
    protocol: "openai_chat"
    path: "/v1/chat/completions"
    clients:
      - ref: "responses-key"
        tag: "responses"
  - name: "responses-entry"
    protocol: "openai_responses"
    path: "/v1/responses"
    clients:
      - ref: "responses-key"
        tag: "responses"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["responses"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	var opts launcherOptions
	err := parseLauncherOptions([]string{"codex", "--config", configPath, "exec", "hello"}, &opts)
	if err != nil {
		t.Fatalf("parseLauncherOptions() error = %v", err)
	}
	if opts.BaseURL != "http://127.0.0.1:23235" {
		t.Fatalf("opts.BaseURL = %q, want inferred debug port", opts.BaseURL)
	}
}

func TestParseLauncherOptionsRejectsInboundOnMultipleListeners(t *testing.T) {
	configPath := writeLauncherConfig(t, `
listeners:
  - name: "public"
    listen: ":23234"
    inbounds: ["responses-entry"]
  - name: "private"
    listen: ":23235"
    inbounds: ["responses-entry"]
clients:
  - name: "responses-key"
    token: "token"
inbounds:
  - name: "responses-entry"
    protocol: "openai_responses"
    path: "/v1/responses"
    clients:
      - ref: "responses-key"
        tag: "responses"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["responses"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	var opts launcherOptions
	err := parseLauncherOptions([]string{"codex", "--config", configPath, "exec", "hello"}, &opts)
	if err == nil || !strings.Contains(err.Error(), `inbound "responses-entry" is bound to multiple listeners`) || !strings.Contains(err.Error(), "pass --base-url") {
		t.Fatalf("parseLauncherOptions() error = %v, want ambiguous listener error", err)
	}
}

func TestParseLauncherOptionsKeepsExplicitBaseURL(t *testing.T) {
	configPath := writeLauncherConfig(t, `
server:
  listen: ":23235"
clients:
  - name: "responses-key"
    token: "token"
inbounds:
  - name: "responses-entry"
    protocol: "openai_responses"
    path: "/v1/responses"
    clients:
      - ref: "responses-key"
        tag: "responses"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["responses"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	var opts launcherOptions
	err := parseLauncherOptions([]string{"codex", "--config", configPath, "--base-url", "http://gateway.local", "exec", "hello"}, &opts)
	if err != nil {
		t.Fatalf("parseLauncherOptions() error = %v", err)
	}
	if opts.BaseURL != "http://gateway.local" {
		t.Fatalf("opts.BaseURL = %q, want explicit base URL", opts.BaseURL)
	}
}

func TestParseLauncherOptionsPassesAgentFlagsWithoutSeparator(t *testing.T) {
	configPath := writeLauncherConfig(t, `
server:
  listen: ":23234"
clients:
  - name: "claude-key"
    token: "token"
inbounds:
  - name: "anthropic-entry"
    protocol: "anthropic_messages"
    path: "/v1/messages"
    clients:
      - ref: "claude-key"
        tag: "claude"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["claude"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	var opts launcherOptions
	err := parseLauncherOptions([]string{"claude", "--config", configPath, "--client", "claude-key", "--dangerously-skip-permissions", "--model", "claude-sonnet-4-6"}, &opts)
	if err != nil {
		t.Fatalf("parseLauncherOptions() error = %v", err)
	}
	if opts.Client != "claude-key" {
		t.Fatalf("opts.Client = %q, want claude-key", opts.Client)
	}
	want := []string{"claude", "--dangerously-skip-permissions", "--model", "claude-sonnet-4-6"}
	if !reflect.DeepEqual(opts.Args, want) {
		t.Fatalf("opts.Args = %#v, want %#v", opts.Args, want)
	}
}

func TestParseLauncherOptionsPassesAgentCommandArguments(t *testing.T) {
	configPath := writeLauncherConfig(t, `
server:
  listen: ":23235"
clients:
  - name: "responses-key"
    token: "token"
inbounds:
  - name: "responses-entry"
    protocol: "openai_responses"
    path: "/v1/responses"
    clients:
      - ref: "responses-key"
        tag: "responses"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["responses"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	var opts launcherOptions
	err := parseLauncherOptions([]string{"codex", "--config", configPath, "exec", "hello"}, &opts)
	if err != nil {
		t.Fatalf("parseLauncherOptions() error = %v", err)
	}
	want := []string{"codex", "exec", "hello"}
	if !reflect.DeepEqual(opts.Args, want) {
		t.Fatalf("opts.Args = %#v, want %#v", opts.Args, want)
	}
}

func TestBuildLaunchPlanForClaude(t *testing.T) {
	configPath := writeLauncherConfig(t, `
server:
  listen: ":23234"
clients:
  - name: "claude-key"
    token: "claude-token"
inbounds:
  - name: "anthropic-entry"
    protocol: "anthropic_messages"
    path: "/v1/messages"
    clients:
      - ref: "claude-key"
        tag: "claude"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["claude"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	plan, err := buildLaunchPlan(launcherOptions{ConfigPath: configPath, BaseURL: "http://127.0.0.1:23234", Args: []string{"claude", "--model", "claude-sonnet-4-6"}})
	if err != nil {
		t.Fatalf("buildLaunchPlan() error = %v", err)
	}
	if plan.Command != "claude" || !reflect.DeepEqual(plan.Args, []string{"--model", "claude-sonnet-4-6"}) {
		t.Fatalf("plan command/args = %#v, want claude model args", plan)
	}
	if plan.Env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:23234" || plan.Env["ANTHROPIC_AUTH_TOKEN"] != "claude-token" {
		t.Fatalf("plan env = %#v, want anthropic Syrogo env", plan.Env)
	}
}

func TestBuildLaunchPlanForCodexWithTokenOverride(t *testing.T) {
	plan, err := buildLaunchPlan(launcherOptions{BaseURL: "http://gateway.local", Token: "manual-token", Args: []string{"codex", "exec", "hello"}})
	if err != nil {
		t.Fatalf("buildLaunchPlan() error = %v", err)
	}
	if plan.Command != "codex" || !reflect.DeepEqual(plan.Args, []string{"exec", "hello"}) {
		t.Fatalf("plan command/args = %#v, want codex exec args", plan)
	}
	if plan.Env["OPENAI_BASE_URL"] != "http://gateway.local" || plan.Env["OPENAI_API_KEY"] != "manual-token" {
		t.Fatalf("plan env = %#v, want OpenAI Syrogo env", plan.Env)
	}
}

func TestBuildLaunchPlanRequiresDisambiguatedClient(t *testing.T) {
	configPath := writeLauncherConfig(t, `
server:
  listen: ":23234"
clients:
  - name: "claude-a"
    token: "token-a"
  - name: "claude-b"
    token: "token-b"
inbounds:
  - name: "anthropic-entry"
    protocol: "anthropic_messages"
    path: "/v1/messages"
    clients:
      - ref: "claude-a"
        tag: "a"
      - ref: "claude-b"
        tag: "b"
outbounds:
  - name: "mock"
    protocol: "mock"
    tag: "mock"
routing:
  rules:
    - from_tags: ["a"]
      to_tags: ["mock"]
      strategy: "failover"
`)

	_, err := buildLaunchPlan(launcherOptions{ConfigPath: configPath, BaseURL: "http://127.0.0.1:23234", Args: []string{"claude"}})
	if err == nil || !strings.Contains(err.Error(), "multiple clients matched") {
		t.Fatalf("buildLaunchPlan() error = %v, want multiple clients error", err)
	}
	plan, err := buildLaunchPlan(launcherOptions{ConfigPath: configPath, BaseURL: "http://127.0.0.1:23234", Client: "claude-b", Args: []string{"claude"}})
	if err != nil {
		t.Fatalf("buildLaunchPlan() with client error = %v", err)
	}
	if plan.Env["ANTHROPIC_AUTH_TOKEN"] != "token-b" {
		t.Fatalf("plan env = %#v, want selected client token", plan.Env)
	}
}

func TestSelectLauncherClientResolvesBindingMetadata(t *testing.T) {
	cfg := config.Config{
		Clients: []config.ClientSpec{{Name: "shared", Token: "shared-token"}},
		Inbounds: []config.InboundSpec{
			{Name: "claude-first", Protocol: "anthropic_messages", Clients: []config.ClientBindingSpec{{Ref: "shared", Tag: "first-tag"}}},
			{Name: "claude-second", Protocol: "anthropic_messages", Clients: []config.ClientBindingSpec{{Ref: "shared", Tag: "second-tag"}}},
		},
	}

	if _, err := selectLauncherClient(cfg, "", "shared", "claude"); err == nil || !strings.Contains(err.Error(), "multiple clients matched") {
		t.Fatalf("selectLauncherClient() error = %v, want ambiguous binding error", err)
	}
	selected, err := selectLauncherClient(cfg, "claude-second", "shared", "claude")
	if err != nil {
		t.Fatalf("selectLauncherClient() error = %v", err)
	}
	want := launcherClient{InboundName: "claude-second", ClientName: "shared", Token: "shared-token", Tag: "second-tag"}
	if selected != want {
		t.Fatalf("selected = %#v, want %#v", selected, want)
	}
}

func TestParseLauncherOptionsRejectsUnsupportedAgent(t *testing.T) {
	var opts launcherOptions
	err := parseLauncherOptions([]string{"unknown"}, &opts)
	if err == nil || !strings.Contains(err.Error(), "unsupported agent") {
		t.Fatalf("parseLauncherOptions() error = %v, want unsupported agent error", err)
	}
}

func TestDefaultLauncherConfigPathPrefersInstalledConfig(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() error = %v", err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatalf("os.Mkdir() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "configs", "config.yaml"), []byte("server:\n  listen: ':23234'\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	installedPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(installedPath, []byte("server:\n  listen: ':23235'\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	oldInstalledConfigPath := installedConfigPath
	installedConfigPath = installedPath
	defer func() {
		installedConfigPath = oldInstalledConfigPath
	}()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("os.Chdir() error = %v", err)
	}
	defer func() {
		if err := os.Chdir(cwd); err != nil {
			t.Fatalf("restore cwd error = %v", err)
		}
	}()

	if got := defaultLauncherConfigPath(); got != installedPath {
		t.Fatalf("defaultLauncherConfigPath() = %q, want installed config", got)
	}
}

func TestDefaultLauncherConfigPathFallsBackToLocalConfigForDevelopment(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() error = %v", err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatalf("os.Mkdir() error = %v", err)
	}
	localPath := filepath.Join(".", "configs", "config.yaml")
	if err := os.WriteFile(filepath.Join(dir, "configs", "config.yaml"), []byte("server:\n  listen: ':23234'\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	oldInstalledConfigPath := installedConfigPath
	installedConfigPath = filepath.Join(t.TempDir(), "missing.yaml")
	defer func() {
		installedConfigPath = oldInstalledConfigPath
	}()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("os.Chdir() error = %v", err)
	}
	defer func() {
		if err := os.Chdir(cwd); err != nil {
			t.Fatalf("restore cwd error = %v", err)
		}
	}()

	if got := defaultLauncherConfigPath(); got != localPath {
		t.Fatalf("defaultLauncherConfigPath() = %q, want local config", got)
	}
}

func TestLaunchAgentRegistersExitedClaudeAfterInitialFailure(t *testing.T) {
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	registerCalls := 0
	var sessionID, startedAt string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		switch r.URL.Path {
		case "/session/register":
			registerCalls++
			if registerCalls == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			sessionID, _ = body["session_id"].(string)
			startedAt, _ = body["started_at"].(string)
		case "/session/stopped":
			if body["session_id"] != sessionID {
				t.Fatalf("stopped session_id = %#v, want %q", body["session_id"], sessionID)
			}
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	stderr := &bytes.Buffer{}
	if err := launchAgent(launcherOptions{BaseURL: server.URL, Inbound: "anthropic-entry", Token: "client-token", Args: []string{"claude"}, Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: stderr}); err != nil {
		t.Fatal(err)
	}
	if registerCalls != 2 || sessionID == "" || startedAt == "" {
		t.Fatalf("registerCalls=%d sessionID=%q startedAt=%q", registerCalls, sessionID, startedAt)
	}
	if output := stderr.String(); !strings.Contains(output, "initial register") || !strings.Contains(output, "session_id=") || !strings.Contains(output, "base_url="+server.URL) || strings.Contains(output, "client-token") {
		t.Fatalf("stderr = %q", output)
	}
}

func TestLaunchAgentInjectsClaudeHooksWithSettingsOverlay(t *testing.T) {
	binDir := t.TempDir()
	capturePath := filepath.Join(t.TempDir(), "capture.txt")
	settingsSeenPath := filepath.Join(t.TempDir(), "settings-path.txt")
	fakeClaude := filepath.Join(binDir, "claude")
	script := "#!/bin/sh\n" +
		"printf 'args=%s\\n' \"$*\" > \"$CAPTURE_PATH\"\n" +
		"printf 'claude_config_dir=%s\\n' \"$CLAUDE_CONFIG_DIR\" >> \"$CAPTURE_PATH\"\n" +
		"printf 'session_id=%s\\n' \"$SYROGO_SESSION_ID\" >> \"$CAPTURE_PATH\"\n" +
		"if [ \"$1\" = \"--settings\" ]; then printf '%s' \"$2\" > \"$SETTINGS_SEEN_PATH\"; fi\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	var registerSeen, stoppedSeen bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode %s body: %v", r.URL.Path, err)
		}
		if body["inbound_name"] != "anthropic-entry" {
			t.Errorf("%s inbound_name = %#v, want anthropic-entry", r.URL.Path, body["inbound_name"])
		}
		switch r.URL.Path {
		case "/session/register":
			registerSeen = true
		case "/session/stopped":
			stoppedSeen = true
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+oldPath)
	t.Setenv("CLAUDE_CONFIG_DIR", "/persist/claude")
	t.Setenv("CAPTURE_PATH", capturePath)
	t.Setenv("SETTINGS_SEEN_PATH", settingsSeenPath)

	err := launchAgent(launcherOptions{
		BaseURL: server.URL,
		Inbound: "anthropic-entry",
		Token:   "client-token",
		Args:    []string{"claude", "--model", "claude-sonnet-4-6"},
		Stdin:   strings.NewReader(""),
		Stdout:  &bytes.Buffer{},
		Stderr:  &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("launchAgent() error = %v", err)
	}
	if !registerSeen || !stoppedSeen {
		t.Fatalf("registerSeen=%v stoppedSeen=%v, want both true", registerSeen, stoppedSeen)
	}

	capture, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("os.ReadFile(capture) error = %v", err)
	}
	content := string(capture)
	if !strings.Contains(content, "args=--settings ") || !strings.Contains(content, " --model claude-sonnet-4-6") {
		t.Fatalf("capture = %s, want --settings before user args", content)
	}
	if !strings.Contains(content, "claude_config_dir=/persist/claude") {
		t.Fatalf("capture = %s, want original CLAUDE_CONFIG_DIR preserved", content)
	}

	settingsPathBytes, err := os.ReadFile(settingsSeenPath)
	if err != nil {
		t.Fatalf("os.ReadFile(settings path) error = %v", err)
	}
	settingsPath := string(settingsPathBytes)
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatalf("settings path %q still exists or stat error = %v, want removed", settingsPath, err)
	}
}
func TestClaudeSessionReporterRetriesAndReregistersAfterNotFound(t *testing.T) {
	var paths []string
	registerCalls := 0
	requestDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { requestDone <- struct{}{} }()
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/session/register":
			registerCalls++
			if registerCalls == 1 || registerCalls == 3 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode register body: %v", err)
			}
			if body["heartbeat_capability"] != "heartbeat_v1" {
				t.Errorf("heartbeat_capability = %#v, want heartbeat_v1", body["heartbeat_capability"])
			}
			if body["started_at"] != "2026-07-28T12:00:00Z" {
				t.Errorf("started_at = %#v, want stable launch time", body["started_at"])
			}
		case "/session/heartbeat":
			if registerCalls == 2 {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	stderr := &bytes.Buffer{}
	opts := launcherOptions{BaseURL: server.URL, Stderr: stderr}
	plan := launchPlan{Command: "claude", Client: launcherClient{InboundName: "anthropic-entry", ClientName: "claude", Token: "token"}}
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := make(chan struct{})
	startedAt := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	reporter := &claudeSessionReporter{registered: false}
	go func() {
		defer close(done)
		runClaudeSessionReporter(ctx, opts, plan, "session-1", 42, startedAt, reporter, ticks)
	}()

	ticks <- time.Now()
	<-requestDone
	ticks <- time.Now()
	<-requestDone
	ticks <- time.Now()
	<-requestDone
	<-requestDone
	ticks <- time.Now()
	<-requestDone
	ticks <- time.Now()
	<-requestDone
	cancel()
	<-done

	want := []string{"/session/register", "/session/register", "/session/heartbeat", "/session/register", "/session/register", "/session/heartbeat"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %#v, want %#v", paths, want)
	}
	if output := stderr.String(); output != "" {
		t.Fatalf("stderr = %q, want empty", output)
	}
}

func TestClaudeSessionReporterSilentlyRecoversAfterHeartbeatTimeout(t *testing.T) {
	firstHeartbeatStarted := make(chan struct{})
	releaseFirstHeartbeat := make(chan struct{})
	secondHeartbeatDone := make(chan struct{})
	var heartbeatCalls int
	var heartbeatMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session/heartbeat" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		heartbeatMu.Lock()
		heartbeatCalls++
		call := heartbeatCalls
		heartbeatMu.Unlock()
		if call == 1 {
			close(firstHeartbeatStarted)
			<-releaseFirstHeartbeat
			return
		}
		w.WriteHeader(http.StatusOK)
		close(secondHeartbeatDone)
	}))
	defer server.Close()

	stderr := &bytes.Buffer{}
	opts := launcherOptions{BaseURL: server.URL, Stderr: stderr}
	plan := launchPlan{Client: launcherClient{InboundName: "anthropic-entry", ClientName: "claude", Token: "token"}}
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := make(chan struct{})
	reporter := &claudeSessionReporter{registered: true}
	go func() {
		defer close(done)
		runClaudeSessionReporter(ctx, opts, plan, "session-1", 42, time.Now(), reporter, ticks)
	}()

	ticks <- time.Now()
	<-firstHeartbeatStarted
	time.Sleep(sessionRequestTimeout + 100*time.Millisecond)
	close(releaseFirstHeartbeat)
	ticks <- time.Now()
	<-secondHeartbeatDone
	cancel()
	<-done

	if output := stderr.String(); output != "" {
		t.Fatalf("stderr = %q, want empty", output)
	}
}

func TestPostSessionJSONContextReturnsTypedStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	}))
	defer server.Close()

	err := postSessionJSONContext(context.Background(), server.URL, "/session/heartbeat", "token", map[string]any{})
	var httpErr *sessionHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %v, want typed 404", err)
	}
}

func TestMergeEnvOverridesExistingValues(t *testing.T) {
	got := mergeEnv([]string{"OPENAI_API_KEY=old", "PATH=/bin"}, map[string]string{"OPENAI_API_KEY": "new", "OPENAI_BASE_URL": "http://gateway"})
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "OPENAI_API_KEY=new") || !strings.Contains(joined, "OPENAI_BASE_URL=http://gateway") || !strings.Contains(joined, "PATH=/bin") || strings.Contains(joined, "OPENAI_API_KEY=old") {
		t.Fatalf("mergeEnv() = %#v, want overridden env", got)
	}
}

func TestPrintLaunchPlanSortsEnvironment(t *testing.T) {
	var buf bytes.Buffer
	err := printLaunchPlan(&buf, launchPlan{
		Command: "codex",
		Args:    []string{"exec", "hello"},
		Env: map[string]string{
			"OPENAI_API_KEY":  "token",
			"OPENAI_BASE_URL": "http://gateway",
		},
	})
	if err != nil {
		t.Fatalf("printLaunchPlan() error = %v", err)
	}
	want := "OPENAI_API_KEY=<redacted>\nOPENAI_BASE_URL=http://gateway\ncommand=codex exec hello\n"
	if buf.String() != want {
		t.Fatalf("printLaunchPlan() = %q, want %q", buf.String(), want)
	}
}

func TestRedactLaunchEnvValue(t *testing.T) {
	cases := map[string]string{
		"ANTHROPIC_AUTH_TOKEN": "<redacted>",
		"OPENAI_API_KEY":       "<redacted>",
		"OPENAI_BASE_URL":      "http://gateway",
	}
	for key, want := range cases {
		if got := redactLaunchEnvValue(key, "http://gateway"); got != want {
			t.Fatalf("redactLaunchEnvValue(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestParseActivateOptionsRejectsAgentArgs(t *testing.T) {
	var opts launcherOptions
	err := parseActivateOptions([]string{"claude", "--", "--model", "claude-sonnet-4-6"}, &opts)
	if err == nil || err.Error() != "activate does not accept agent command arguments" {
		t.Fatalf("parseActivateOptions() error = %v, want extra args error", err)
	}
}

func TestPrintShellExportsUsesRealValues(t *testing.T) {
	var buf bytes.Buffer
	err := printShellExports(&buf, map[string]string{
		"OPENAI_API_KEY":  "token'with-quote",
		"OPENAI_BASE_URL": "http://gateway",
	})
	if err != nil {
		t.Fatalf("printShellExports() error = %v", err)
	}
	want := "export OPENAI_API_KEY='token'\\''with-quote'\nexport OPENAI_BASE_URL='http://gateway'\n"
	if buf.String() != want {
		t.Fatalf("printShellExports() = %q, want %q", buf.String(), want)
	}
}

func writeLauncherConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	return path
}
