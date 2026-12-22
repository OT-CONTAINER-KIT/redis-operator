package redis

import (
	"errors"
	"testing"

	"github.com/go-redis/redismock/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type clusterHealthTestCase struct {
	name          string
	info          string
	err           error
	wantErr       bool
	wantUnhealthy bool
}

func checkClusterHealthCases() []clusterHealthTestCase {
	return []clusterHealthTestCase{
		{name: "healthy cluster", info: "cluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_slots_fail:0\r\n"},
		{name: "cluster_state fail", info: "cluster_state:fail\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_slots_fail:0\r\n", wantErr: true, wantUnhealthy: true},
		{name: "partial slot assignment", info: "cluster_state:ok\r\ncluster_slots_assigned:10923\r\ncluster_slots_ok:10923\r\ncluster_slots_fail:0\r\n", wantErr: true, wantUnhealthy: true},
		{name: "slots ok below total", info: "cluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:10922\r\ncluster_slots_fail:0\r\n", wantErr: true, wantUnhealthy: true},
		{name: "failing slots", info: "cluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_slots_fail:5462\r\n", wantErr: true, wantUnhealthy: true},
		{name: "transport error is not unhealthy", err: errors.New("connection refused"), wantErr: true},
		{name: "missing cluster_state", info: "cluster_slots_assigned:16384\r\n", wantErr: true},
		{name: "invalid integer field", info: "cluster_state:ok\r\ncluster_slots_assigned:abc\r\ncluster_slots_ok:16384\r\ncluster_slots_fail:0\r\n", wantErr: true},
	}
}

func TestCheckClusterHealth(t *testing.T) {
	for _, tt := range checkClusterHealthCases() {
		t.Run(tt.name, func(t *testing.T) {
			client, mock := redismock.NewClientMock()
			expect := mock.ExpectClusterInfo()
			if tt.err != nil {
				expect.SetErr(tt.err)
			} else {
				expect.SetVal(tt.info)
			}

			err := CheckClusterHealth(t.Context(), client)
			require.NoError(t, mock.ExpectationsWereMet())
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantUnhealthy, errors.Is(err, ErrClusterUnhealthy))
		})
	}
}
