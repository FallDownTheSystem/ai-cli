package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
)

// Only model metadata belongs in the cache. Initialization responses may also
// contain account details, instructions and local paths.
type modelInfo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
	Efforts []string `json:"efforts"`
	Tools   bool     `json:"tools"`
}

// A missing list means unknown support. An explicit empty list means no levels.
func (m modelInfo) acceptsEffort(level string) bool {
	return m.Efforts == nil || slices.Contains(m.Efforts, level)
}

type modelCatalog []modelInfo

func (p providerSpec) lookupModel(models modelCatalog, name string) (modelInfo, bool) {
	return models.lookup(strings.TrimPrefix(name, p.modelPrefix))
}

// Prefer explicit aliases from the provider, then its first matching model.
func (models modelCatalog) addAlias(alias string, match func(string) bool) {
	if _, ok := models.lookup(alias); ok {
		return
	}
	for i, m := range models {
		if match(m.ID) {
			models[i].Aliases = append(m.Aliases, alias)
			return
		}
	}
}

func (models modelCatalog) lookup(name string) (modelInfo, bool) {
	for _, m := range models {
		if m.ID == name {
			return m, true
		}
	}
	for _, m := range models {
		if slices.Contains(m.Aliases, name) {
			return m, true
		}
	}
	return modelInfo{}, false
}

func (models modelCatalog) choices() []string {
	var names []string
	for _, m := range models {
		names = append(names, m.Aliases...)
	}
	for _, m := range models {
		names = append(names, m.ID)
	}
	return names
}

func (models modelCatalog) valid() bool {
	if len(models) == 0 {
		return false
	}
	seen := make(map[string]bool)
	for _, name := range models.choices() {
		if seen[name] || name == "" || strings.HasPrefix(name, "-") || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsGraphic(r) || unicode.IsSpace(r) }) >= 0 {
			return false
		}
		seen[name] = true
	}
	for _, m := range models {
		for _, level := range m.Efforts {
			if !bareKey.MatchString(level) {
				return false
			}
		}
	}
	return true
}

// A change of executable invalidates freshness without spawning it for --version.
type modelCache struct {
	Updated time.Time    `json:"updated"`
	Binary  string       `json:"binary"`
	Models  modelCatalog `json:"models"`
}

func modelCachePath(name string) string {
	root := os.Getenv("XDG_CACHE_HOME")
	if root == "" {
		root = filepath.Join(homeDir(), ".cache")
	}
	return filepath.Join(root, "ai", "models", name+".json")
}

func readModelCache(name string) modelCache {
	var c modelCache
	data, err := os.ReadFile(modelCachePath(name))
	if err != nil || json.Unmarshal(data, &c) != nil || !c.Models.valid() {
		return modelCache{}
	}
	return c
}

func (c modelCache) save(name string) error {
	path := modelCachePath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// A picker and a listing command may be open at the same time. Readers
	// must see either the entire previous catalog or the entire new one.
	f, err := os.CreateTemp(filepath.Dir(path), ".models-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func binaryStamp(bin string) string {
	if info, err := os.Stat(bin); err == nil {
		return fmt.Sprintf("%s:%d:%d", bin, info.Size(), info.ModTime().UnixNano())
	}
	return bin
}

func (p providerSpec) localModels() modelCatalog {
	return p.bestLocal(readModelCache(p.name))
}

func (p providerSpec) bestLocal(c modelCache) modelCatalog {
	if len(c.Models) == 0 {
		return p.fallback()
	}
	// The provider can update its own catalog between visits to the picker.
	if p.nativeCache != nil {
		if info, err := os.Stat(p.nativeCache()); err == nil && info.ModTime().After(c.Updated) {
			return p.fallback()
		}
	}
	return c.Models
}

// Only the picker and --models may start discovery. Ordinary questions never
// have to wait for the network or for another CLI process.
func (p providerSpec) refresh(ctx context.Context, path string, force bool) (modelCatalog, error) {
	cache := readModelCache(p.name)
	bin, err := findBinary(path, p.name, p.installPaths...)
	stamp := binaryStamp(bin)
	age := time.Since(cache.Updated)
	if !force && cache.Binary == stamp && age >= 0 && age < 24*time.Hour {
		return p.bestLocal(cache), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var models modelCatalog
	if err == nil {
		models, err = p.discover(ctx, bin)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err == nil && !models.valid() {
			err = errors.New("empty or invalid model list")
		}
	}
	if err != nil {
		if len(cache.Models) > 0 {
			return p.bestLocal(cache), fmt.Errorf("%w; using cached models", err)
		}
		return p.fallback(), fmt.Errorf("%w; using fallback models", err)
	}
	cache = modelCache{Updated: time.Now(), Binary: stamp, Models: models}
	if err := cache.save(p.name); err != nil {
		return models, fmt.Errorf("cannot save model list: %w", err)
	}
	return models, nil
}

func printModels(w io.Writer, name string, models modelCatalog) {
	fmt.Fprintln(w, name)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "MODEL\tALIAS\tEFFORT")
	for _, m := range models {
		fmt.Fprintf(table, "%s\t%s\t%s\n", m.ID, strings.Join(m.Aliases, ", "), strings.Join(m.Efforts, ", "))
	}
	table.Flush()
}

func runModels(ctx context.Context, opts options, c config) int {
	list := providers
	if !opts.all {
		p, err := lookupProvider(resolve(opts, c).provider)
		if err != nil {
			return fail(err)
		}
		list = []providerSpec{p}
	}
	// Refresh independently but print in picker order.
	type result struct {
		models modelCatalog
		err    error
	}
	results := make([]chan result, len(list))
	for i, p := range list {
		results[i] = make(chan result, 1)
		go func() {
			models, err := p.refresh(ctx, c.value(providerKey(p.name, "path")), opts.refresh)
			results[i] <- result{models, err}
		}()
	}
	status := 0
	for i, p := range list {
		r := <-results[i]
		models, err := r.models, r.err
		if ctx.Err() != nil {
			return exitCancelled
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "ai: %s: %v\n", p.name, err)
			if opts.refresh {
				status = 1
			}
		}
		if i > 0 {
			fmt.Println()
		}
		printModels(os.Stdout, p.name, models)
	}
	return status
}
