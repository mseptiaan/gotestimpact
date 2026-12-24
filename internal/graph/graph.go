// Package graph loads a Go module's packages and the dependencies of each
// package's test binary using `go list -test`.
package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Package is a package of the module being analysed.
type Package struct {
	ImportPath string
	// Dir is the absolute, symlink-resolved package directory.
	Dir string
	// Files holds the absolute paths of every file the go tool attributes to
	// the package: sources, tests, embedded files and files excluded by
	// build constraints.
	Files []string
	// Embeds holds the absolute paths of files embedded by non-test code.
	Embeds map[string]bool
}

// Graph is the package graph of a module.
type Graph struct {
	// Packages is keyed by import path.
	Packages map[string]*Package
	// TestDeps maps each package that has tests and matches the requested
	// patterns to the set of module
	// packages its test binary depends on, including dependencies that are
	// imported only by its _test.go files.
	TestDeps map[string]map[string]bool
}

// TestPackages returns the sorted import paths of all packages with tests.
func (g *Graph) TestPackages() []string {
	out := make([]string, 0, len(g.TestDeps))
	for p := range g.TestDeps {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// LoadOptions configures Load.
type LoadOptions struct {
	// Dir is where Patterns are resolved.
	Dir string
	// ModuleRoot is the module directory. All of its packages are loaded.
	ModuleRoot string
	// Tags is passed as -tags.
	Tags string
	// Patterns select the packages whose tests may run, e.g. ./...
	Patterns []string
}

type listEntry struct {
	ImportPath        string
	Name              string
	Dir               string
	ForTest           string
	Deps              []string
	GoFiles           []string
	CgoFiles          []string
	CFiles            []string
	CXXFiles          []string
	MFiles            []string
	HFiles            []string
	FFiles            []string
	SFiles            []string
	SwigFiles         []string
	SwigCXXFiles      []string
	SysoFiles         []string
	OtherFiles        []string
	EmbedFiles        []string
	TestEmbedFiles    []string
	XTestEmbedFiles   []string
	TestGoFiles       []string
	XTestGoFiles      []string
	IgnoredGoFiles    []string
	IgnoredOtherFiles []string
}

func (e *listEntry) fileLists() [][]string {
	return [][]string{
		e.GoFiles, e.CgoFiles, e.CFiles, e.CXXFiles, e.MFiles, e.HFiles, e.FFiles,
		e.SFiles, e.SwigFiles, e.SwigCXXFiles, e.SysoFiles, e.OtherFiles,
		e.EmbedFiles, e.TestEmbedFiles, e.XTestEmbedFiles,
		e.TestGoFiles, e.XTestGoFiles, e.IgnoredGoFiles, e.IgnoredOtherFiles,
	}
}

var listFields = []string{
	"ImportPath", "Name", "Dir", "ForTest", "Deps",
	"GoFiles", "CgoFiles", "CFiles", "CXXFiles", "MFiles", "HFiles", "FFiles",
	"SFiles", "SwigFiles", "SwigCXXFiles", "SysoFiles", "OtherFiles",
	"EmbedFiles", "TestEmbedFiles", "XTestEmbedFiles",
	"TestGoFiles", "XTestGoFiles", "IgnoredGoFiles", "IgnoredOtherFiles",
}

// Load runs `go list -e -test` and builds the graph. Packages covers the
// whole module, so a change outside Patterns still reaches the tests that
// depend on it; TestDeps covers only the packages matching Patterns.
func Load(ctx context.Context, opt LoadOptions) (*Graph, error) {
	patterns := opt.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	matched, err := list(ctx, opt.Dir, opt.Tags, patterns)
	if err != nil {
		return nil, err
	}
	if canonical(opt.Dir) == canonical(opt.ModuleRoot) && slices.Contains(patterns, "./...") {
		return build(matched, nil), nil
	}
	module, err := list(ctx, opt.ModuleRoot, opt.Tags, []string{"./..."})
	if err != nil {
		return nil, err
	}
	return build(matched, module), nil
}

// list runs `go list -e -test -json` in dir.
func list(ctx context.Context, dir, tags string, patterns []string) ([]*listEntry, error) {
	args := []string{"list", "-e", "-test", "-json=" + strings.Join(listFields, ",")}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	args = append(args, patterns...)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	entries, parseErr := parse(stdout)
	// Drain so the go command never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parsing go list output: %w", parseErr)
	}
	return entries, nil
}

// parse reads the JSON stream printed by `go list -test -json`.
func parse(r io.Reader) ([]*listEntry, error) {
	var entries []*listEntry
	dec := json.NewDecoder(r)
	for {
		e := new(listEntry)
		if err := dec.Decode(e); errors.Is(err, io.EOF) {
			return entries, nil
		} else if err != nil {
			return nil, err
		}
		switch {
		case e.Dir == "":
			// Unresolvable import; nothing on disk to map files to.
		case e.ForTest != "":
			// "p [p.test]" and "p_test [p.test]" variants. Their
			// dependencies are already included in the p.test entry.
		default:
			entries = append(entries, e)
		}
	}
}

// build makes the graph from the entries matching the patterns, whose tests
// may run, and the other entries of the module, which only add packages.
func build(matched, module []*listEntry) *Graph {
	g := &Graph{Packages: map[string]*Package{}, TestDeps: map[string]map[string]bool{}}
	isTestMain := func(e *listEntry) bool {
		return e.Name == "main" && strings.HasSuffix(e.ImportPath, ".test")
	}
	all := slices.Concat(module, matched)
	for _, e := range all {
		if !isTestMain(e) {
			g.Packages[e.ImportPath] = newPackage(e)
		}
	}
	// testedBy returns the package whose test binary e is, or "" for a real
	// package whose path happens to end in ".test".
	testedBy := func(e *listEntry) string {
		pkg := strings.TrimSuffix(e.ImportPath, ".test")
		if p, ok := g.Packages[pkg]; ok && p.Dir == canonical(e.Dir) {
			return pkg
		}
		return ""
	}
	for _, e := range all {
		if isTestMain(e) && testedBy(e) == "" {
			g.Packages[e.ImportPath] = newPackage(e)
		}
	}
	for _, e := range matched {
		if !isTestMain(e) {
			continue
		}
		pkg := testedBy(e)
		if pkg == "" {
			continue
		}
		deps := map[string]bool{pkg: true}
		for _, d := range e.Deps {
			d, _, _ = strings.Cut(d, " [")
			if _, ok := g.Packages[d]; ok {
				deps[d] = true
			}
		}
		g.TestDeps[pkg] = deps
	}
	return g
}

func newPackage(e *listEntry) *Package {
	dir := canonical(e.Dir)
	p := &Package{ImportPath: e.ImportPath, Dir: dir}
	for _, list := range e.fileLists() {
		for _, f := range list {
			if !filepath.IsAbs(f) {
				f = filepath.Join(dir, filepath.FromSlash(f))
			}
			p.Files = append(p.Files, f)
		}
	}
	for _, f := range e.EmbedFiles {
		if p.Embeds == nil {
			p.Embeds = map[string]bool{}
		}
		p.Embeds[filepath.Join(dir, filepath.FromSlash(f))] = true
	}
	return p
}

func canonical(dir string) string {
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		return d
	}
	return filepath.Clean(dir)
}
