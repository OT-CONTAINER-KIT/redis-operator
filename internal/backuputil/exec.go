/*
Copyright 2020 Opstree Solutions.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backuputil

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/utils/exec"
)

// ErrPollTimeout is returned by Poll when the condition never held.
var ErrPollTimeout = errors.New("timed out")

// Poll calls cond every interval until it reports done or fails, the timeout
// elapses (ErrPollTimeout) or ctx ends.
func Poll(ctx context.Context, interval, timeout time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		done, err := cond()
		if err != nil || done {
			return err
		}
		if time.Now().After(deadline) {
			return ErrPollTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Executor runs commands in a Target's container and streams files in and
// out of it. Transfers are never buffered whole, so archive size is
// independent of the operator's memory limit.
type Executor struct {
	K8sClient  kubernetes.Interface
	RESTConfig *rest.Config
}

func (x *Executor) stream(ctx context.Context, t Target, cmd []string, opts remotecommand.StreamOptions) error {
	req := x.K8sClient.CoreV1().RESTClient().Post().
		Resource("pods").Name(t.Pod).Namespace(t.Namespace).SubResource("exec")
	req.VersionedParams(&corev1.PodExecOptions{
		Container: t.Container,
		Command:   cmd,
		Stdin:     opts.Stdin != nil,
		Stdout:    opts.Stdout != nil,
		Stderr:    opts.Stderr != nil,
	}, k8sscheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(x.RESTConfig, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("failed to create SPDY executor for %s/%s: %w", t.Namespace, t.Pod, err)
	}
	return exec.StreamWithContext(ctx, opts)
}

// Exec runs an argv command (never a shell string) and returns its stdout.
func (x *Executor) Exec(ctx context.Context, t Target, cmd ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := x.stream(ctx, t, cmd, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return "", fmt.Errorf("exec %v in %s failed (stderr: %s): %w", cmd, t.Pod, strings.TrimSpace(stderr.String()), err)
	}
	return stdout.String(), nil
}

// RedisCLI runs redis-cli in the container and returns trimmed stdout.
//
// It goes through a constant shim mirroring the operator's own probes: the
// password comes from the container's REDISCLI_AUTH (CR/LF stripped, as the
// server does), and TLS flags are added when TLS_MODE=true. Arguments are
// passed as "$@", never spliced into the script. -e makes error replies exit
// non-zero, so a refused command is not mistaken for success.
func (x *Executor) RedisCLI(ctx context.Context, t Target, args ...string) (string, error) {
	out, err := x.Exec(ctx, t, append([]string{"sh", "-c", redisCLIShim, "sh"}, args...)...)
	return strings.TrimSpace(out), err
}

const redisCLIShim = `if [ -n "${REDISCLI_AUTH:-}" ]; then REDISCLI_AUTH="$(printf %s "$REDISCLI_AUTH" | tr -d '\r\n')"; export REDISCLI_AUTH; fi
TLS=""
if [ "${TLS_MODE:-}" = "true" ]; then
  TLS="--tls --insecure --cert ${REDIS_TLS_CERT} --key ${REDIS_TLS_CERT_KEY}"
  if [ -n "${REDIS_TLS_CA_CERT:-}" ]; then TLS="$TLS --cacert ${REDIS_TLS_CA_CERT}"; fi
fi
exec redis-cli -e -h "$(hostname)" -p "${REDIS_PORT:-6379}" $TLS "$@"`

// ConfigGet reads one config parameter; "" when the server does not know it.
func (x *Executor) ConfigGet(ctx context.Context, t Target, param string) (string, error) {
	out, err := x.RedisCLI(ctx, t, "CONFIG", "GET", param)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return "", nil
	}
	return strings.TrimSpace(lines[1]), nil
}

// FileExists reports whether a path exists inside the container.
func (x *Executor) FileExists(ctx context.Context, t Target, path string) bool {
	_, err := x.Exec(ctx, t, "test", "-e", path)
	return err == nil
}

// copyFromAttempts bounds retries of a tar stream truncated mid-transfer,
// which surfaces as an unexpected EOF without the command failing.
const copyFromAttempts = 3

// CopyFrom streams entries of remoteDir in the container into localDir.
func (x *Executor) CopyFrom(ctx context.Context, t Target, remoteDir string, entries []string, localDir string) error {
	if len(entries) == 0 {
		return nil
	}
	var lastErr error
	for attempt := 1; attempt <= copyFromAttempts; attempt++ {
		if attempt > 1 {
			if err := resetDir(ctx, localDir, time.Duration(attempt)*time.Second); err != nil {
				return err
			}
		}
		if lastErr = x.copyFromOnce(ctx, t, remoteDir, entries, localDir); lastErr == nil {
			return nil
		}
	}
	return fmt.Errorf("copying %v from %s failed after %d attempts: %w", entries, t.Pod, copyFromAttempts, lastErr)
}

// resetDir discards a failed attempt's partial files, then backs off.
func resetDir(ctx context.Context, dir string, backoff time.Duration) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to clear %s before retry: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("failed to recreate %s before retry: %w", dir, err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(backoff):
		return nil
	}
}

func (x *Executor) copyFromOnce(ctx context.Context, t Target, remoteDir string, entries []string, localDir string) error {
	cmd := append([]string{"tar", "cf", "-", "-C", remoteDir}, entries...)
	return receiveTar(localDir, func(w io.Writer) error {
		var stderr bytes.Buffer
		err := x.stream(ctx, t, cmd, remotecommand.StreamOptions{Stdout: w, Stderr: &stderr})
		if err == nil || tarFileChangedOnly(err, stderr.String()) {
			return nil
		}
		return fmt.Errorf("tar create in %s failed (stderr: %s): %w", t.Pod, strings.TrimSpace(stderr.String()), err)
	})
}

func receiveTar(localDir string, produce func(w io.Writer) error) error {
	pr, pw := io.Pipe()
	var produceErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		produceErr = produce(pw)
		_ = pw.CloseWithError(produceErr)
	}()

	extractErr := extractTar(pr, localDir)
	if extractErr == nil {
		_, _ = io.Copy(io.Discard, pr)
	}
	_ = pr.CloseWithError(extractErr)
	<-done
	if produceErr != nil {
		return produceErr
	}
	return extractErr
}

// CopyTo streams localDir's contents into remoteDir inside the container.
func (x *Executor) CopyTo(ctx context.Context, t Target, localDir, remoteDir string) error {
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := filepath.Walk(localDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			return addToTar(tw, localDir, path, info)
		})
		if closeErr := tw.Close(); err == nil {
			err = closeErr
		}
		_ = pw.CloseWithError(err)
	}()

	var stderr bytes.Buffer
	err := x.stream(ctx, t, []string{"tar", "xf", "-", "-C", remoteDir},
		remotecommand.StreamOptions{Stdin: pr, Stdout: io.Discard, Stderr: &stderr})
	// If the remote tar stopped reading early, the writer is blocked on the pipe.
	_ = pr.Close()
	if err != nil {
		return fmt.Errorf("tar extract in %s failed (stderr: %s): %w", t.Pod, strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func addToTar(tw *tar.Writer, root, path string, info os.FileInfo) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return err
	}
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = filepath.ToSlash(rel)
	if info.IsDir() {
		hdr.Name += "/"
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	// #nosec G304,G122 -- path comes from walking a directory this process created.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	return err
}

// tarFileChangedOnly reports whether a tar failure is exit 1 with nothing
// worse than "file changed as we read it" on stderr.
func tarFileChangedOnly(err error, stderr string) bool {
	var codeErr utilexec.CodeExitError
	if !errors.As(err, &codeErr) || codeErr.ExitStatus() != 1 {
		return false
	}
	for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.Contains(line, "file changed as we read it") &&
			!strings.Contains(line, "Exiting with failure status due to previous errors") {
			return false
		}
	}
	return true
}

// extractTar writes a tar stream into destDir. Entry names are untrusted, so
// every write goes through an *os.Root, which refuses paths resolving outside
// destDir; symlinks and devices are skipped.
func extractTar(r io.Reader, destDir string) error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("failed to open %s as a root: %w", destDir, err)
	}
	defer root.Close()

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read tar stream: %w", err)
		}
		name, err := sanitizeEntryName(hdr.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		if err := extractEntry(root, tr, hdr, name); err != nil {
			return err
		}
	}
}

func extractEntry(root *os.Root, r io.Reader, hdr *tar.Header, name string) error {
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(name, 0o750); err != nil {
			return fmt.Errorf("failed to create dir %s: %w", name, err)
		}
		return nil
	case tar.TypeReg:
		return writeRootFile(root, name, io.LimitReader(r, hdr.Size))
	default:
		return nil
	}
}

func writeRootFile(root *os.Root, name string, r io.Reader) error {
	if parent := filepath.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o750); err != nil {
			return fmt.Errorf("failed to create parent of %s: %w", name, err)
		}
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", name, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return fmt.Errorf("failed to write file %s: %w", name, err)
	}
	return out.Close()
}

// sanitizeEntryName turns an archive entry name into a relative path,
// rejecting any that would escape the destination.
func sanitizeEntryName(name string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(name))
	if cleaned == "." || cleaned == string(os.PathSeparator) {
		return "", nil
	}
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes the destination directory", name)
	}
	return cleaned, nil
}
