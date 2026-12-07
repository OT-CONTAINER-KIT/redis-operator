package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepositoryManifests(t *testing.T) {
	t.Parallel()
	tests, err := discoverTests(path.Join("../..", defaultTestRoot))
	require.NoError(t, err)
	counts := make(map[string]int)
	for dir, test := range tests {
		require.NotEmpty(t, test.Name, dir)
		scope := test.Labels[scopeLabel]
		require.Contains(t, []string{"standalone", "cluster", "replication", "sentinel", "backup"}, scope, dir)
		if sentinel, ok := test.Labels[sentinelLabel]; ok {
			require.Contains(t, []string{"true", "false"}, sentinel, dir)
		}
		counts[scope]++
	}
	for _, scope := range []string{"standalone", "cluster", "replication", "sentinel", "backup"} {
		require.Positive(t, counts[scope], scope)
	}
	require.Equal(t, "true", tests["sentinel-tls/redis-replication"].Labels[sentinelLabel])
}

func fixtureSuite(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"standalone", "cluster", "replication", "embedded", "sentinel", "backup"} {
		scope := dir
		extra := ""
		if dir == "embedded" {
			scope = "replication"
			extra = fmt.Sprintf("    %s: \"true\"\n", sentinelLabel)
		}
		data := fmt.Sprintf("metadata:\n  name: %s\n  labels:\n    %s: %s\n%s", dir, scopeLabel, scope, extra)
		require.NoError(t, os.Mkdir(path.Join(root, dir), 0o700))
		require.NoError(t, os.WriteFile(path.Join(root, dir, manifestName), []byte(data), 0o600))
	}
	return root
}

func TestSelectFiles(t *testing.T) {
	t.Parallel()
	root := fixtureSuite(t)
	const suite = defaultTestRoot + "/"
	for _, tc := range []struct {
		name  string
		files []string
		mode  string
		dirs  []string
	}{
		{"ignored", []string{"docs/guide.yaml", "charts/values.yaml", "nested/readme.md", "api/redis/types_test.go", ".github/workflows/release.yaml", "LICENSE"}, "skip", nil},
		{"standalone", []string{"./internal/controller/redis/sub/../controller.go"}, "selected", []string{"standalone"}},
		{"cluster", []string{"internal/k8sutils/cluster-scaling.go"}, "selected", []string{"cluster"}},
		{"replication", []string{"api/redisreplication/v1beta2/types.go"}, "selected", []string{"embedded", "replication", "sentinel"}},
		{"sentinel", []string{"internal/agent/bootstrap/sentinel/config.go"}, "selected", []string{"embedded", "sentinel"}},
		{"direct", []string{suite + "embedded/fixtures/input.yaml"}, "selected", []string{"embedded"}},
		{"custom test root", []string{path.Join(root, "cluster", manifestName)}, "selected", []string{"cluster"}},
		{"deleted", []string{suite + "removed/input.yaml", suite + "removed/" + manifestName}, "skip", nil},
		{"union", []string{suite + "standalone/input.yaml", suite + "cluster/" + manifestName, "api/rediscluster/types.go"}, "selected", []string{"cluster", "standalone"}},
		{"backup", []string{"internal/controller/redisrestore/restore.go"}, "selected", []string{"backup"}},
		{"backup shared fixture", []string{suite + "backup-restore/minio.yaml"}, "selected", []string{"backup"}},
		{"all scopes covered", []string{"api/redis/types.go", "api/rediscluster/types.go", "api/redisreplication/types.go", "api/redisbackup/v1alpha1/types.go"}, "all", []string{"."}},
		{"outside test", []string{suite + "helper.yaml"}, "all", []string{"."}},
		{"unknown test subtree", []string{suite + "missing/helper.yaml"}, "all", []string{"."}},
		{"other suite", []string{"tests/e2e-chainsaw/v1/cluster/" + manifestName}, "all", []string{"."}},
		{"statefulset", []string{"internal/k8sutils/statefulset.go"}, "all", []string{"."}},
		{"shared redis", []string{"internal/k8sutils/redis.go"}, "all", []string{"."}},
		{"module", []string{"go.mod"}, "all", []string{"."}},
		{"CI", []string{".github/workflows/ci.yaml"}, "all", []string{"."}},
		{"selector", []string{"hack/e2e-selector/selector.go"}, "all", []string{"."}},
		{"unknown overrides scoped", []string{"api/redis/types.go", "new/source.go"}, "all", []string{"."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := selectFiles(root, tc.files)
			want := make([]string, 0, len(tc.dirs))
			for _, dir := range tc.dirs {
				want = append(want, path.Join(root, dir))
			}
			require.Equal(t, tc.mode, got.Mode)
			require.Equal(t, want, got.TestDirs)
			require.NotEmpty(t, got.Reason)
		})
	}
}

func TestCLI(t *testing.T) {
	t.Parallel()
	root := fixtureSuite(t)
	for _, tc := range []struct {
		name, mode string
		args       []string
	}{
		{"no inputs", "all", nil},
		{"failed git diff", "all", []string{"--base-ref", "refs/invalid/missing-base"}},
		{"explicit empty files", "skip", []string{"--base-ref", "refs/invalid/missing-base", "--files="}},
		{"stdin overrides base", "selected", []string{"--base-ref", "refs/invalid/missing-base", "--files=-"}},
		{"force full overrides files", "all", []string{"--force-full", "--files=README.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			args := append([]string{"--test-root", root, "--format=json"}, tc.args...)
			err := run(t.Context(), args, strings.NewReader("README.md\r\napi/redis/types.go\r\n"), &buf)
			require.NoError(t, err)
			var got selection
			require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
			require.Equal(t, tc.mode, got.Mode)
			if tc.mode == "all" {
				require.Equal(t, []string{root}, got.TestDirs)
			}
		})
	}
}

func TestDeletedSuite(t *testing.T) {
	t.Parallel()
	root := path.Join(t.TempDir(), "removed-suite")
	got := selectFiles(root, []string{defaultTestRoot + "/removed/" + manifestName})
	require.Equal(t, "skip", got.Mode)
	require.Empty(t, got.TestDirs)
}

func TestGitHubOutputs(t *testing.T) {
	t.Parallel()
	root := fixtureSuite(t)
	output, summary := path.Join(t.TempDir(), "output"), path.Join(t.TempDir(), "summary")
	args := []string{"--test-root", root, "--github-output", output, "--github-step-summary", summary}
	var log bytes.Buffer
	for _, files := range []string{"api/redissentinel/types.go,docs/guide.yaml", "LICENSE"} {
		require.NoError(t, run(t.Context(), append(slices.Clone(args), "--files", files), nil, &log))
	}
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	lines := strings.Split(string(data), "\n")
	require.Len(t, lines, 11)
	first, ok := strings.CutPrefix(lines[2], "test_dirs<<")
	require.True(t, ok)
	require.NotEmpty(t, first)
	second, ok := strings.CutPrefix(lines[8], "test_dirs<<")
	require.True(t, ok)
	require.NotEqual(t, first, second)
	require.Equal(t, []string{
		"mode=selected", "reason=Changed paths match 2 of 6 tests", "test_dirs<<" + first,
		path.Join(root, "embedded"), path.Join(root, "sentinel"), first,
		"mode=skip", "reason=No changed paths require E2E tests", "test_dirs<<" + second, second, "",
	}, lines)
	data, err = os.ReadFile(summary)
	require.NoError(t, err)
	require.Contains(t, string(data), "| selected | Changed paths match 2 of 6 tests |")
	require.Contains(t, string(data), path.Join(root, "sentinel"))
	require.Contains(t, string(data), "| skip | No changed paths require E2E tests | None |")
	require.Contains(t, log.String(), "Mode: selected")
}
