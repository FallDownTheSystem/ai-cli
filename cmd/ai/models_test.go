package main

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestModelFlags(t *testing.T) {
	opts, err := parseArgs([]string{"--models", "--all", "--refresh"})
	if err != nil || !opts.models || !opts.all || !opts.refresh {
		t.Fatalf("options = %+v, %v", opts, err)
	}
	opts, err = parseArgs([]string{"--models", "-p", goSpec.name})
	if err != nil || !opts.models || opts.provider != goSpec.name {
		t.Fatalf("options = %+v, %v", opts, err)
	}
	for _, arg := range []string{"--all", "--refresh", "--models --config", "--models -p x --all", "--models hello", "--models -e", "--models=all"} {
		if _, err := parseArgs(strings.Fields(arg)); err == nil {
			t.Errorf("accepted %q", arg)
		}
	}
}

func TestCatalogRefresh(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(bin, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p := providerSpec{name: "test", fallback: func() modelCatalog { return modelCatalog{{ID: "builtin"}} }}
	p.discover = func(context.Context, string) (modelCatalog, error) {
		calls++
		return modelCatalog{{ID: "current", Aliases: []string{"fast"}, Efforts: []string{"high"}}}, nil
	}
	if got := p.localModels(); got[0].ID != "builtin" || calls != 0 {
		t.Fatalf("first use: %v", got)
	}
	check := func(force bool, wantCalls int) {
		t.Helper()
		models, err := p.refresh(t.Context(), bin, force)
		m, ok := models.lookup("fast")
		if err != nil || calls != wantCalls || !ok || m.ID != "current" {
			t.Fatalf("got %v, %v (%d calls, want %d)", models, err, calls, wantCalls)
		}
	}
	check(false, 1)
	check(false, 1)
	check(true, 2)
	if err := os.WriteFile(bin, []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false, 3)
	old := readModelCache(p.name)
	old.Updated = time.Now().Add(-25 * time.Hour)
	if err := old.save(p.name); err != nil {
		t.Fatal(err)
	}
	check(false, 4)
	for _, bad := range []modelCatalog{nil, {{ID: "bad\nname"}}, {{ID: "dup"}, {ID: "dup"}}} {
		p.discover = func(context.Context, string) (modelCatalog, error) { return bad, nil }
		if models, err := p.refresh(t.Context(), bin, true); err == nil || models[0].ID != "current" {
			t.Fatalf("bad response: %v %v", models, err)
		}
	}
	p.discover = func(context.Context, string) (modelCatalog, error) { return nil, errors.New("offline") }
	if models, err := p.refresh(t.Context(), bin, true); err == nil || models[0].ID != "current" || p.localModels()[0].ID != "current" {
		t.Fatalf("lost cache: %v %v", models, err)
	}
	if err := os.WriteFile(modelCachePath(p.name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if models, err := p.refresh(t.Context(), bin, false); err == nil || models[0].ID != "builtin" {
		t.Fatalf("corrupt cache: %v %v", models, err)
	}
}

func TestPagedModels(t *testing.T) {
	var sent strings.Builder
	data := `{"id":1,"result":{}}
{"id":2,"result":{"data":[{"model":"m-2-astra","supportedReasoningEfforts":[{"reasoningEffort":"ultra"}]},{"model":"private","hidden":true}],"nextCursor":"next"}}
{"id":3,"result":{"data":[{"id":"m-1-astra"},{"model":"new-family"}]}}
`
	s := &codexSession{in: &sent, out: &agentProcess{out: bufio.NewReader(strings.NewReader(data))}}
	models, err := s.listModels()
	m, ok := models.lookup("astra")
	if err != nil || !ok || m.ID != "m-2-astra" || !slices.Equal(m.Efforts, []string{"ultra"}) || len(models) != 3 || !strings.Contains(sent.String(), `"cursor":"next"`) || strings.Contains(sent.String(), `thread/start`) {
		t.Fatalf("models %v, err %v, sent %s", models, err, sent.String())
	}
	if pinned, _ := models.lookup("m-1-astra"); pinned.ID != "m-1-astra" {
		t.Fatal("pinned model changed")
	}
}

func TestStreamModels(t *testing.T) {
	models := streamModels([]byte(`{"type":"control_response","response":{"request_id":"models","response":{"models":[{"value":"default","resolvedModel":"v2","supportedEffortLevels":["high"]},{"value":"fast","resolvedModel":"v2"},{"value":"v1","supportsEffort":false}]}}}`))
	if !models.valid() || len(models) != 2 || !slices.Equal(models[0].Aliases, []string{"default", "fast"}) || !slices.Equal(models[0].Efforts, []string{"high"}) || models[1].Efforts == nil {
		t.Fatalf("models = %+v", models)
	}
}

func TestSubscriptionModels(t *testing.T) {
	data := `{"data":[{"id":"next","type":"chat","capabilities":{"tools":{"supported":true},"reasoning":{"effort":["ultra"]}}},{"id":"missing","type":"chat"},{"id":"embed","type":"embedding"}]}`
	models, err := matchGoModels(goModelPrefix+"next\r\n"+goModelPrefix+"embed\nother/missing", strings.NewReader(data))
	if err != nil || len(models) != 1 || !models[0].Tools {
		t.Fatalf("models %v, err %v", models, err)
	}
	if got, err := models.goModel("next", "ultra"); err != nil || got != goModelPrefix+"next#ultra" {
		t.Fatalf("got %s, %v", got, err)
	}
}

func TestProviderUsesLocalEffortLevels(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := settings{provider: goSpec.name, binPath: "not-an-executable", model: goModelPrefix + "future", effort: "low"}
	cache := modelCache{Models: modelCatalog{{ID: "future", Efforts: []string{"high"}}}}
	if err := cache.save(s.provider); err != nil {
		t.Fatal(err)
	}
	p, err := newProvider(s)
	if err != nil || p.effort != "" {
		t.Fatalf("unsupported effort = %q, err = %v", p.effort, err)
	}
	s.effort = "high"
	p, err = newProvider(s)
	if err != nil || p.effort != "high" {
		t.Fatalf("supported effort = %q, err = %v", p.effort, err)
	}
}

func TestPickerCatalogUpdate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg := config{"provider": goSpec.name, providerKey(goSpec.name, "model"): "custom"}
	m := newConfigModel(cfg)
	defer m.cancelRefresh()
	k, _ := lookupKeySpec(providerKey(goSpec.name, "model"))
	m.Update(catalogMsg{defaultProvider, modelCatalog{{ID: "other"}}})
	if slices.Contains(m.choices(k), "other") {
		t.Fatal("late response crossed providers")
	}
	m.Update(catalogMsg{goSpec.name, modelCatalog{{ID: "new", Aliases: []string{"quick"}, Efforts: []string{"high"}}}})
	if !slices.Equal(m.choices(k), []string{"", "quick", "new", "custom"}) || m.model() != "custom" {
		t.Fatalf("choices=%v cfg=%v", m.choices(k), cfg)
	}
	m.set(k, "quick")
	if m.display(k) != "quick (new)" || !slices.Contains(m.choices(keySpec{key: "effort"}), "high") {
		t.Fatal("missing resolved model or effort")
	}
}
