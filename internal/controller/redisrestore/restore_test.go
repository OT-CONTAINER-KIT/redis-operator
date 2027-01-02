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

package redisrestore

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// After a destructive failure nothing that was stopped may come back:
// followers would return with their old volumes and sentinels would fail over
// onto them. Before it, and on success, the rollback runs.
func TestUndoSkipsRollbackAfterDestructiveFailure(t *testing.T) {
	restoreFailed := errors.New("leader rebuild failed")
	for _, tc := range []struct {
		name          string
		err           error
		keepSuspended bool
		wantRun       bool
	}{
		{"success", nil, true, true},
		{"failure before the point of no return", restoreFailed, false, true},
		{"failure after the point of no return", restoreFailed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &restoreRun{keepSuspended: tc.keepSuspended}
			err := tc.err
			ran := false
			run.undo(context.Background(), &err, "followers stay at zero", func(context.Context) error {
				ran = true
				return nil
			})
			assert.Equal(t, tc.wantRun, ran)
			assert.Equal(t, tc.err, err, "undo must not mask the restore error")
			if tc.wantRun {
				assert.Empty(t, run.kept)
			} else {
				assert.Equal(t, []string{"followers stay at zero"}, run.kept)
			}
		})
	}
}
