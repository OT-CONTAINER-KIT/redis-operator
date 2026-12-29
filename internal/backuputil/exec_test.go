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
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tarWithFile(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(body))}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// receiveWithin fails the test instead of hanging it when receiveTar deadlocks.
func receiveWithin(t *testing.T, dir string, produce func(io.Writer) error) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- receiveTar(dir, produce) }()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("receiveTar deadlocked")
		return nil
	}
}

// tar pads an archive to its record size (10 KiB by default) after the
// end-of-archive blocks, and tar.Reader stops before that padding.
func TestReceiveTarDrainsRecordPadding(t *testing.T) {
	dir := t.TempDir()
	archive := tarWithFile(t, "dump.rdb", "REDIS0011")
	err := receiveWithin(t, dir, func(w io.Writer) error {
		if _, err := w.Write(archive); err != nil {
			return err
		}
		_, err := w.Write(make([]byte, 10240))
		return err
	})
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, "dump.rdb"))
	require.NoError(t, err)
	assert.Equal(t, "REDIS0011", string(got))
}

func TestReceiveTarUnblocksProducerAfterExtractionFailure(t *testing.T) {
	err := receiveWithin(t, t.TempDir(), func(w io.Writer) error {
		chunk := bytes.Repeat([]byte("not a tar header "), 64)
		for {
			if _, err := w.Write(chunk); err != nil {
				return nil // the reader was closed: stop, as a real exec stream would
			}
		}
	})
	require.Error(t, err)
}

func TestReceiveTarPrefersProducerError(t *testing.T) {
	streamErr := errors.New("tar create failed")
	err := receiveWithin(t, t.TempDir(), func(w io.Writer) error {
		_, _ = w.Write(tarWithFile(t, "dump.rdb", "x"))
		return streamErr
	})
	require.ErrorIs(t, err, streamErr)
}
