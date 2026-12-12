package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const goModelPrefix = "opencode-go/"

func localGoModels() modelCatalog {
	return modelCatalog{
		{ID: "deepseek-v4.1-flash", Efforts: []string{"low", "high", "max"}, Tools: true},
		{ID: "glm-5.3", Efforts: []string{"low", "high", "max"}, Tools: true},
		{ID: "kimi-k3.1-pro", Efforts: []string{"low", "high", "max"}, Tools: true},
		{ID: "subq-savant-1.4-free", Efforts: []string{"low", "high", "max"}, Tools: true},
		{ID: "step-5", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, Tools: true},
		{ID: "hy4-flash", Efforts: []string{"none", "high"}, Tools: true},
	}
}

func discoverGo(ctx context.Context, bin string) (modelCatalog, error) {
	dir, err := os.MkdirTemp("", "ai-models-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, bin, "models", "--standalone")
	cmd.Dir, cmd.Env = dir, goEnv(dir, call{})
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list installed models: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://opencode.ai/inference/go/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model list: %s", resp.Status)
	}
	return matchGoModels(string(out), io.LimitReader(resp.Body, 8<<20))
}

func matchGoModels(installed string, r io.Reader) (modelCatalog, error) {
	var response struct {
		Data []struct {
			ID, Name, Type string
			Capabilities   struct {
				Tools     struct{ Supported bool }
				Reasoning struct{ Effort []string }
			}
		}
	}
	if err := json.NewDecoder(r).Decode(&response); err != nil {
		return nil, err
	}
	available := map[string]bool{}
	for _, id := range strings.Fields(installed) {
		available[id] = true
	}
	var models modelCatalog
	for _, item := range response.Data {
		if item.Type != "chat" || !goModelID.MatchString(item.ID) || !available[goModelPrefix+item.ID] {
			continue
		}
		models = append(models, modelInfo{ID: item.ID, Name: item.Name, Tools: item.Capabilities.Tools.Supported, Efforts: item.Capabilities.Reasoning.Effort})
	}
	slices.SortFunc(models, func(a, b modelInfo) int { return strings.Compare(a.ID, b.ID) })
	return models, nil
}

var goSpec = providerSpec{
	name:         "opencode",
	alias:        "opencode-go",
	fallback:     localGoModels,
	defaultModel: "deepseek-v4.1-flash",
	discover:     discoverGo,
	modelPrefix:  goModelPrefix,
	installPaths: []string{filepath.Join(homeDir(), ".opencode", "bin", "opencode")},
	complete:     completeGo,
}

var goModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*(#[a-zA-Z0-9_.-]+)?$`)

func (models modelCatalog) goModel(model, effort string) (string, error) {
	id := strings.TrimPrefix(model, goModelPrefix)
	if !goModelID.MatchString(id) {
		return "", fmt.Errorf("invalid OpenCode Go model %q", model)
	}
	// An explicit variant wins. Leave unknown models at their own default.
	if info, ok := models.lookup(id); ok && slices.Contains(info.Efforts, effort) {
		id += "#" + effort
	}
	return goModelPrefix + id, nil
}

func goConfig(c call) string {
	permissions := []map[string]string{{"action": "*", "resource": "*", "effect": "deny"}}
	if c.tools {
		for _, action := range []string{"read", "glob", "grep", "websearch", "webfetch"} {
			permissions = append(permissions, map[string]string{"action": action, "resource": "*", "effect": "allow"})
		}
	}
	cfg, _ := json.Marshal(map[string]any{
		"snapshots": false,
		"agents": map[string]any{"ask": map[string]any{
			"mode": "primary", "system": c.system, "permissions": permissions,
		}},
	})
	return string(cfg)
}

// A private server reads this run's config instead of a running server's.
func goEnv(dir string, c call) []string {
	return append(os.Environ(), "XDG_CONFIG_HOME="+dir, "OPENCODE_CONFIG_DIR="+dir,
		"OPENCODE_CONFIG=", "OPENCODE_DISABLE_PROJECT_CONFIG=1", "OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_CONFIG_CONTENT="+goConfig(c))
}

func completeGo(ctx context.Context, p provider, c call) (string, error) {
	model, err := p.models.goModel(p.model, p.effort)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "ai-go-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := goEnv(dir, c)
	id := "ses_" + rand.Text()
	// A fixed title avoids a second model request to name the session.
	cmd := exec.CommandContext(ctx, p.bin, "run", "--standalone", "--format", "json", "--archived", "--title", "ai", "--session", id,
		"--agent", "ask", "--model", model)
	cmd.Dir, cmd.Env, cmd.Stdin = c.workDir(), env, strings.NewReader(c.prompt)
	proc, err := startAgent(cmd)
	if err != nil {
		return "", fmt.Errorf("opencode: %w", err)
	}
	turn := goTurn{c: c}
	for line := range proc.lines() {
		turn.handle(line)
	}
	answer, err := turn.answer(proc.wait(ctx))

	// Login and history share a database. Remove only our own session, even on Ctrl+C.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	remove := exec.CommandContext(cleanup, p.bin, "session", "delete", "--standalone", id)
	remove.Dir, remove.Env = cmd.Dir, env
	if cleanupErr := remove.Run(); cleanupErr != nil && err == nil {
		return "", fmt.Errorf("opencode: could not remove session %s: %w", id, cleanupErr)
	}
	return answer, err
}

type goTurn struct {
	c        call
	text     strings.Builder
	finished bool
	err      error
}

func (t *goTurn) handle(line []byte) {
	var ev struct {
		Type string
		Part struct {
			Text, Tool, Reason string
			State              struct {
				Input struct{ FilePath, Pattern, Query, URL string }
			}
		}
		Error struct{ Type, Message string }
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "text":
		t.text.WriteString(ev.Part.Text)
		t.c.sendDelta(ev.Part.Text)
	case "tool_use":
		in := ev.Part.State.Input
		t.c.sendTool(ev.Part.Tool + " " + cmp.Or(in.Pattern, in.Query, in.URL, relativePath(in.FilePath, t.c.workDir())))
		t.text.Reset()
	case "step_start":
		t.finished = false
	case "step_finish":
		t.finished = ev.Part.Reason == "stop"
	case "error":
		t.err = errors.New("opencode: " + cmp.Or(ev.Error.Message, ev.Error.Type, "request failed"))
	}
}

func (t *goTurn) answer(runErr error) (string, error) {
	switch {
	case t.err != nil:
		return "", t.err
	case runErr != nil:
		return "", fmt.Errorf("opencode: %w", runErr)
	case !t.finished || strings.TrimSpace(t.text.String()) == "":
		return "", errors.New("opencode: the run ended without a complete answer")
	}
	return t.text.String(), nil
}
