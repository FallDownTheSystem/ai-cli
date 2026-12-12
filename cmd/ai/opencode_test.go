package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestGoProvider(t *testing.T) {
	t.Setenv("AI_PROVIDER", "opencode-go")
	t.Setenv("AI_MODEL", "step-5")
	t.Setenv("AI_OPENCODE_PATH", "/opt/bin/opencode")
	cfg := config{}
	p, err := newProvider(resolve(options{}, cfg))
	if err != nil || p.spec.name != "opencode" || p.model != "step-5" || p.bin != "/opt/bin/opencode" {
		t.Fatalf("provider = %+v, err = %v", p, err)
	}
	if err := applyAssignments(cfg, defaultProvider, []string{"model=glm-5.3", "provider=opencode-go"}); err != nil {
		t.Fatal(err)
	}
	if cfg["opencode.model"] != "glm-5.3" || cfg["provider"] != "opencode" {
		t.Fatalf("settings = %v", cfg)
	}
	t.Setenv("AI_PROVIDER", defaultProvider)
	opts, err := parseArgs([]string{"-p", "opencode-go", "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if s := resolve(opts, config{}); s.model != "deepseek-v4.1-flash" || s.provider != "opencode" {
		t.Fatalf("defaults = %+v", s)
	}
}

func TestGoModel(t *testing.T) {
	for _, tt := range []struct{ id, effort, want string }{
		{"deepseek-v4.1-flash", "low", "opencode-go/deepseek-v4.1-flash#low"},
		{"opencode-go/glm-5.3", "medium", "opencode-go/glm-5.3"},
		{"step-5#high", "low", "opencode-go/step-5#high"},
		{"other-model", "max", "opencode-go/other-model"},
		{"other/model", "high", ""},
		{"opencode-go/", "low", ""},
	} {
		if got, err := localGoModels().goModel(tt.id, tt.effort); got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("goModel(%q, %q) = %q, %v; want %q", tt.id, tt.effort, got, err, tt.want)
		}
	}
}

func TestGoPermissions(t *testing.T) {
	for _, tools := range []bool{false, true} {
		c := call{system: "answer in \"quotes\"\n", tools: tools}
		var cfg struct {
			Agents struct {
				Ask struct {
					System      string
					Permissions []struct{ Action, Resource, Effect string }
				}
			}
		}
		if err := json.Unmarshal([]byte(goConfig(c)), &cfg); err != nil {
			t.Fatal(err)
		}
		rules := cfg.Agents.Ask.Permissions
		if cfg.Agents.Ask.System != c.system || len(rules) == 0 || rules[0].Action != "*" || rules[0].Resource != "*" || rules[0].Effect != "deny" {
			t.Fatalf("config = %+v", cfg)
		}
		var allowed []string
		for _, rule := range rules[1:] {
			if rule.Effect == "allow" {
				allowed = append(allowed, rule.Action)
			}
		}
		if !tools && len(allowed) != 0 || tools && !slices.Equal(allowed, []string{"read", "glob", "grep", "websearch", "webfetch"}) {
			t.Errorf("tools=%v allowed %v", tools, allowed)
		}
	}
}

func TestGoTurn(t *testing.T) {
	var streamed, tool string
	turn := goTurn{c: call{onDelta: func(s string) { streamed += s }, onTool: func(s string) { tool = s }}}
	for _, line := range []string{
		`{"type":"text","part":{"text":"Checking."}}`,
		`{"type":"tool_use","part":{"tool":"read","state":{"input":{"filePath":"go.mod"}}}}`,
		`{"type":"step_finish","part":{"reason":"tool-calls"}}`,
		`{"type":"step_start"}`,
		`{"type":"reasoning","part":{"text":"private"}}`,
		`{"type":"text","part":{"text":"go "}}`,
		`{"type":"text","part":{"text":"test"}}`,
		`{"type":"step_finish","part":{"reason":"stop"}}`,
	} {
		turn.handle([]byte(line))
	}
	if got, err := turn.answer(nil); err != nil || got != "go test" || streamed != "Checking.go test" || tool != "read go.mod" {
		t.Fatalf("answer=%q, err=%v, stream=%q, tool=%q", got, err, streamed, tool)
	}
}

func TestGoTurnFailure(t *testing.T) {
	var turn goTurn
	turn.handle([]byte(`{"type":"text","part":{"text":"partial"}}`))
	if got, err := turn.answer(nil); err == nil || got != "" {
		t.Fatalf("accepted incomplete result %q", got)
	}
	if _, err := turn.answer(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	turn.handle([]byte(`{"type":"error","error":{"type":"provider.no-route","message":"Model unavailable"}}`))
	if _, err := turn.answer(errors.New("exit status 1")); err == nil || !strings.Contains(err.Error(), "Model unavailable") {
		t.Fatalf("provider error: %v", err)
	}
}
