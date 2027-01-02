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
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestResolveClusterFollowerLookup(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	leaders := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rc-leader", Namespace: "ns"},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))},
	}
	ctx := context.Background()

	t.Run("no follower statefulset means leaders only", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(leaders.DeepCopy()).Build()
		got, err := Resolve(ctx, c, "ns", "rc", KindRedisCluster)
		require.NoError(t, err)
		require.Len(t, got, 3)
		require.Empty(t, Secondaries(got))
	})

	t.Run("a failed follower lookup is an error, not an empty set", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(leaders.DeepCopy()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "rc-follower" {
						return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, key.Name, nil)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		_, err := Resolve(ctx, c, "ns", "rc", KindRedisCluster)
		require.Error(t, err)
		require.True(t, apierrors.IsForbidden(err), "got %v", err)
	})
}
