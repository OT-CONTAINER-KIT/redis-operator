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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRejectedDeletes(t *testing.T) {
	require.NoError(t, rejectedDeletes(nil))
	require.NoError(t, rejectedDeletes(&s3.DeleteObjectsOutput{}))

	err := rejectedDeletes(&s3.DeleteObjectsOutput{Errors: []types.Error{
		{Key: aws.String("backups/x/manifest.json"), Code: aws.String("AccessDenied"), Message: aws.String("Access Denied")},
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 object(s) were not deleted")
	assert.Contains(t, err.Error(), "backups/x/manifest.json (AccessDenied: Access Denied)")
}
