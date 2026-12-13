package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	defaultTestRoot = "tests/e2e-chainsaw/v1beta2"
	manifestName    = "chainsaw-test.yaml"
	scopeLabel      = "e2e.redis.opstreelabs.in/scope"
	sentinelLabel   = "e2e.redis.opstreelabs.in/sentinel"
)

var (
	ignoredPaths = []string{
		"LICENSE", "CODEOWNERS", "ct.yaml", ".yamllint.yml", ".golangci.yml", ".gitignore", ".travis.yml", "commitlint.config.mjs",
		"docs/", "charts/", "tests/helm/", "example/", "dashboards/", "static/", "scripts/", "upgrade/", "mocks/",
		"internal/testutil/", "internal/controller/testutil/", ".github/",
	}
	scopePaths = map[string][]string{
		"standalone": {
			"api/redis/", "internal/controller/redis/", "internal/k8sutils/redis-standalone.go",
			"config/crd/bases/redis.redis.opstreelabs.in_redis.yaml",
		},
		"cluster": {
			"api/rediscluster/", "internal/controller/rediscluster/", "internal/k8sutils/redis-cluster.go",
			"internal/k8sutils/cluster-scaling.go", "internal/monitoring/rediscluster.go",
			"config/crd/bases/redis.redis.opstreelabs.in_redisclusters.yaml",
		},
		"replication": {
			"api/redisreplication/", "internal/controller/redisreplication/", "internal/k8sutils/redis-replication.go",
			"internal/k8sutils/redis-replication-topology.go", "internal/monitoring/redisreplication.go",
			"config/crd/bases/redis.redis.opstreelabs.in_redisreplications.yaml",
		},
		"sentinel": {
			"api/redissentinel/", "internal/controller/redissentinel/", "internal/k8sutils/redis-sentinel.go",
			"internal/agent/bootstrap/sentinel/", "config/crd/bases/redis.redis.opstreelabs.in_redissentinels.yaml",
		},
		"backup": {
			"api/redisbackup/", "internal/backuputil/", "internal/controller/redisbackup/", "internal/controller/redisrestore/",
			"config/crd/bases/redis.redis.opstreelabs.in_redisbackups.yaml",
			"config/crd/bases/redis.redis.opstreelabs.in_redisrestores.yaml",
			// The tests share fixtures in this directory, outside any one test.
			defaultTestRoot + "/backup-restore/",
		},
	}
)

type testMetadata struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

type selection struct {
	Mode     string   `json:"mode"`
	TestDirs []string `json:"testDirs"`
	Reason   string   `json:"reason"`
}

func parseTestManifest(tree fs.FS, file string) (testMetadata, error) {
	data, err := fs.ReadFile(tree, file)
	if err != nil {
		return testMetadata{}, err
	}
	var manifest struct {
		Metadata testMetadata `json:"metadata"`
	}
	data, err = yaml.ToJSON(data)
	if err != nil {
		return testMetadata{}, fmt.Errorf("%s: %w", file, err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return testMetadata{}, fmt.Errorf("%s: %w", file, err)
	}
	meta := manifest.Metadata
	if _, ok := scopePaths[meta.Labels[scopeLabel]]; !ok || meta.Name == "" {
		return testMetadata{}, fmt.Errorf("%s: missing name or invalid scope", file)
	}
	if v, ok := meta.Labels[sentinelLabel]; ok && v != "true" && v != "false" {
		return testMetadata{}, fmt.Errorf("%s: invalid sentinel label %q", file, v)
	}
	return meta, nil
}

func discoverTests(root string) (map[string]testMetadata, error) {
	tests := make(map[string]testMetadata)
	tree := os.DirFS(root)
	err := fs.WalkDir(tree, ".", func(file string, entry fs.DirEntry, err error) error {
		if file == "." && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() || entry.Name() != manifestName {
			return err
		}
		meta, err := parseTestManifest(tree, file)
		if err != nil {
			return err
		}
		tests[path.Dir(file)] = meta
		return nil
	})
	return tests, err
}

func fullSuite(root, reason string) selection {
	return selection{Mode: "all", TestDirs: []string{root}, Reason: reason}
}

func matchesPath(file string, rules []string) bool {
	for _, rule := range rules {
		if file == rule || (strings.HasSuffix(rule, "/") && strings.HasPrefix(file, rule)) {
			return true
		}
	}
	return false
}

func affectedScope(file string) string {
	for scope, rules := range scopePaths {
		if matchesPath(file, rules) {
			return scope
		}
	}
	return ""
}

func testRelativePath(root, file string) (string, bool) {
	rel, err := filepath.Rel(root, file)
	rel = filepath.ToSlash(rel)
	if err == nil && fs.ValidPath(rel) {
		return rel, true
	}
	return strings.CutPrefix(file, defaultTestRoot+"/")
}

func isIgnoredPath(file string) bool {
	if strings.HasSuffix(file, ".md") || strings.HasSuffix(file, "_test.go") {
		return true
	}
	return file != ".github/workflows/ci.yaml" && matchesPath(file, ignoredPaths)
}

func classifyChangedFiles(root string, files []string) (map[string]bool, map[string]bool, *selection) {
	scopes := make(map[string]bool)
	testFiles := make(map[string]bool)
	for _, file := range files {
		if file == "" {
			continue
		}
		file = path.Clean(file)
		if isIgnoredPath(file) {
			continue
		}
		if scope := affectedScope(file); scope != "" {
			scopes[scope] = true
			continue
		}
		rel, ok := testRelativePath(root, file)
		if !ok {
			fb := fullSuite(root, fmt.Sprintf("Unclassified path: %q", file))
			return nil, nil, &fb
		}
		testFiles[rel] = true
	}
	return scopes, testFiles, nil
}

func findOwningTestDir(root, file string, testFiles map[string]bool, tests map[string]testMetadata) (string, bool, error) {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if _, ok := tests[dir]; ok {
			return path.Join(root, dir), true, nil
		}
		if testFiles[path.Join(dir, manifestName)] {
			if _, err := os.Stat(path.Join(root, dir)); errors.Is(err, fs.ErrNotExist) {
				return "", false, nil
			}
		}
		if dir == "." {
			return "", false, fmt.Errorf("no owning Chainsaw test for %q", path.Join(root, file))
		}
	}
}

func resolveDirectTestDirs(root string, testFiles map[string]bool, tests map[string]testMetadata) (map[string]bool, *selection) {
	selected := make(map[string]bool)
	for _, file := range slices.Sorted(maps.Keys(testFiles)) {
		dir, ok, err := findOwningTestDir(root, file, testFiles, tests)
		if err != nil {
			fb := fullSuite(root, fmt.Sprintf("No owning Chainsaw test for %q", path.Join(root, file)))
			return nil, &fb
		}
		if ok {
			selected[dir] = true
		}
	}
	return selected, nil
}

func addScopedTestDirs(root string, scopes map[string]bool, tests map[string]testMetadata, selected map[string]bool) {
	for dir, test := range tests {
		scope := test.Labels[scopeLabel]
		if scopes[scope] || (scopes["replication"] && scope == "sentinel") ||
			(scopes["sentinel"] && test.Labels[sentinelLabel] == "true") {
			selected[path.Join(root, dir)] = true
		}
	}
}

func selectFiles(root string, files []string) selection {
	scopes, testFiles, fallback := classifyChangedFiles(root, files)
	if fallback != nil {
		return *fallback
	}

	skip := selection{Mode: "skip", TestDirs: []string{}, Reason: "No changed paths require E2E tests"}
	if len(scopes) == 0 && len(testFiles) == 0 {
		return skip
	}
	tests, err := discoverTests(root)
	if err != nil {
		return fullSuite(root, fmt.Sprintf("Test discovery failed: %q", err))
	}
	selected, fallback := resolveDirectTestDirs(root, testFiles, tests)
	if fallback != nil {
		return *fallback
	}
	addScopedTestDirs(root, scopes, tests, selected)

	switch len(selected) {
	case 0:
		if len(scopes) != 0 {
			return fullSuite(root, "No tests discovered for the affected scopes")
		}
		return skip
	case len(tests):
		return fullSuite(root, "Changed paths cover all discovered tests")
	default:
		return selection{
			Mode:     "selected",
			TestDirs: slices.Sorted(maps.Keys(selected)),
			Reason:   fmt.Sprintf("Changed paths match %d of %d tests", len(selected), len(tests)),
		}
	}
}
