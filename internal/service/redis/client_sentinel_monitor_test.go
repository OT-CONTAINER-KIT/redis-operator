package redis

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	rediscli "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var monitoredMaster = &ConnectionInfo{Host: "10.0.0.10", Port: "6379", Password: "secret"}

const (
	resp2MatchingMaster = "*10\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n$4\r\nport\r\n$4\r\n6379\r\n$5\r\nflags\r\n$6\r\nmaster\r\n$6\r\nquorum\r\n$1\r\n2\r\n"
	resp3MatchingMaster = "%5\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n$4\r\nport\r\n$4\r\n6379\r\n$5\r\nflags\r\n$6\r\nmaster\r\n$6\r\nquorum\r\n$1\r\n2\r\n"
	resp2OtherMaster    = "*8\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$7\r\n0.0.0.0\r\n$4\r\nport\r\n$4\r\n6379\r\n$5\r\nflags\r\n$6\r\nmaster\r\n"
)

type fakeSentinelServer struct {
	addr     string
	mu       sync.Mutex
	commands [][]string
	replies  []string
}

func startFakeSentinelServer(t *testing.T, replies ...string) *fakeSentinelServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &fakeSentinelServer{
		addr:    ln.Addr().String(),
		replies: replies,
	}

	var connsMu sync.Mutex
	var conns []net.Conn
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, conn)
			connsMu.Unlock()

			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				srv.serveConn(c)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	})

	return srv
}

func (s *fakeSentinelServer) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		args, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		reply, ok := s.replyFor(args)
		if !ok {
			return
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func (s *fakeSentinelServer) replyFor(args []string) (string, bool) {
	if len(args) == 0 {
		return "-ERR empty command\r\n", true
	}
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		return "%1\r\n$5\r\nproto\r\n:3\r\n", true
	case "CLIENT":
		return "+OK\r\n", true
	default:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commands = append(s.commands, args)
		if len(s.replies) == 0 {
			return "", false
		}
		reply := s.replies[0]
		s.replies = s.replies[1:]
		if reply == "" {
			return "", false
		}
		return reply, true
	}
}

func (s *fakeSentinelServer) recordedCommands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.commands))
	copy(out, s.commands)
	return out
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP prefix %q", line)
	}
	argc, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, argc)
	for range argc {
		arg, err := readRESPBulkString(r)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
	}
	return args, nil
}

func readRESPBulkString(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "$") {
		return "", fmt.Errorf("unexpected bulk prefix %q", line)
	}
	size, err := strconv.Atoi(line[1:])
	if err != nil {
		return "", err
	}
	buf := make([]byte, size+2)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf[:size]), nil
}

func newTestSentinelClient(t *testing.T, addr string, protocol int) *rediscli.Client {
	t.Helper()
	client := rediscli.NewClient(&rediscli.Options{
		Addr:            addr,
		MaxRetries:      -1,
		Protocol:        protocol,
		DisableIdentity: true,
	})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSentinelMonitorLeavesAMatchingMasterAlone(t *testing.T) {
	srv := startFakeSentinelServer(t, resp2MatchingMaster)
	client := newTestSentinelClient(t, srv.addr, 2)

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
}

// go-redis v9 negotiates RESP3, where SENTINEL MASTER replies with a map.
func TestSentinelMonitorReadsARESP3Reply(t *testing.T) {
	srv := startFakeSentinelServer(t, resp3MatchingMaster, resp3MatchingMaster)
	client := newTestSentinelClient(t, srv.addr, 3)

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))

	host, port, err := net.SplitHostPort(srv.addr)
	require.NoError(t, err)
	fields, err := (ReplicationProbe{}).SentinelMaster(context.Background(), ConnectionInfo{Host: host, Port: port}, "mymaster")
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.10", fields["ip"])
	assert.Equal(t, "6379", fields["port"])
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "MASTER", "mymaster"},
	}, srv.recordedCommands())
}

func TestSentinelMonitorRepointsASentinelMonitoringAnotherAddress(t *testing.T) {
	srv := startFakeSentinelServer(t, resp2OtherMaster, "+OK\r\n", "+OK\r\n", "+OK\r\n")
	client := newTestSentinelClient(t, srv.addr, 2)

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "REMOVE", "mymaster"},
		{"SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2"},
		{"SENTINEL", "SET", "mymaster", "auth-pass", "secret"},
	}, srv.recordedCommands())
}

// When Sentinel monitors a hostname that no longer resolves, SENTINEL MASTER
// returns a present-but-empty ip field; repointing must still proceed.
func TestSentinelMonitorRepointsASentinelWithUnresolvedMasterHost(t *testing.T) {
	unresolvedHostMaster := "%4\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$0\r\n\r\n$4\r\nport\r\n$4\r\n6379\r\n$5\r\nflags\r\n$6\r\nmaster\r\n"
	srv := startFakeSentinelServer(t, unresolvedHostMaster, "+OK\r\n", "+OK\r\n", "+OK\r\n")
	client := newTestSentinelClient(t, srv.addr, 3)

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "REMOVE", "mymaster"},
		{"SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2"},
		{"SENTINEL", "SET", "mymaster", "auth-pass", "secret"},
	}, srv.recordedCommands())
}

func TestSentinelMonitorAddsAnUnknownMaster(t *testing.T) {
	srv := startFakeSentinelServer(t, "-ERR No such master with that name\r\n", "+OK\r\n", "+OK\r\n")
	client := newTestSentinelClient(t, srv.addr, 3)

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2"},
		{"SENTINEL", "SET", "mymaster", "auth-pass", "secret"},
	}, srv.recordedCommands())
}

func TestSentinelMonitorWithoutPasswordSkipsAuthPass(t *testing.T) {
	srv := startFakeSentinelServer(t, "-ERR No such master with that name\r\n", "+OK\r\n")
	client := newTestSentinelClient(t, srv.addr, 3)

	require.NoError(t, sentinelMonitor(context.Background(), client, &ConnectionInfo{Host: "10.0.0.10", Port: "6379"}, "mymaster", "2"))
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2"},
	}, srv.recordedCommands())
}

// A Sentinel that cannot be asked may already monitor the group: sending
// SENTINEL MONITOR anyway fails with "Duplicate master name" on every retry.
func TestSentinelMonitorDoesNotMonitorWhenTheCheckFails(t *testing.T) {
	t.Run("redis error", func(t *testing.T) {
		srv := startFakeSentinelServer(t, "-LOADING Redis is loading the dataset in memory\r\n")
		client := newTestSentinelClient(t, srv.addr, 3)

		err := sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2")

		require.ErrorContains(t, err, "LOADING")
		assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
	})

	t.Run("connection dropped", func(t *testing.T) {
		srv := startFakeSentinelServer(t, "")
		client := newTestSentinelClient(t, srv.addr, 3)

		err := sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2")

		require.Error(t, err)
		assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
	})
}

func TestSentinelMonitorRejectsIncompleteOrUnreadableMasterReplies(t *testing.T) {
	tests := []struct {
		name     string
		protocol int
		reply    string
	}{
		{
			name:     "resp3 map missing port",
			protocol: 3,
			reply:    "%2\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n",
		},
		{
			name:     "resp2 array missing ip",
			protocol: 2,
			reply:    "*4\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$4\r\nport\r\n$4\r\n6379\r\n",
		},
		{
			name:     "non-map reply",
			protocol: 3,
			reply:    "+OK\r\n",
		},
		{
			name:     "odd-length resp2 array",
			protocol: 2,
			reply:    "*3\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := startFakeSentinelServer(t, tt.reply)
			client := newTestSentinelClient(t, srv.addr, tt.protocol)

			err := sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2")

			require.Error(t, err)
			assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
		})
	}
}

func TestSentinelMonitorReturnsMonitorErrors(t *testing.T) {
	srv := startFakeSentinelServer(t, "-ERR No such master with that name\r\n", "-ERR Invalid quorum\r\n")
	client := newTestSentinelClient(t, srv.addr, 3)

	require.ErrorContains(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"), "Invalid quorum")
	assert.Equal(t, [][]string{
		{"SENTINEL", "MASTER", "mymaster"},
		{"SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2"},
	}, srv.recordedCommands())
}

func TestSentinelMonitorWithoutConnectionDoesNothing(t *testing.T) {
	assert.NoError(t, NewClient().Connect(nil).SentinelMonitor(context.Background(), monitoredMaster, "mymaster", "2"))
}

func TestSentinelMonitorPreservesEquivalentMasterAndActiveFailover(t *testing.T) {
	const hostname = "redis-0.redis-headless.default.svc.cluster.local"
	master := &ConnectionInfo{Host: hostname, Port: "6379", Aliases: []string{"10.0.0.10", "fd00::10"}}
	for _, tc := range []struct{ name, host, flags string }{
		{"resolved pod IP", "10.0.0.10", "master"},
		{"IPv4 mapped IPv6", "::ffff:10.0.0.10", "master"},
		{"expanded IPv6", "fd00:0000:0000:0000:0000:0000:0000:0010", "master"},
		{"absolute DNS name", strings.ToUpper(hostname) + ".", "master"},
		{"different master during failover", "10.0.0.99", "master,failover_in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := fmt.Sprintf("%%3\r\n+ip\r\n+%s\r\n+port\r\n+6379\r\n+flags\r\n+%s\r\n", tc.host, tc.flags)
			srv := startFakeSentinelServer(t, reply)
			require.NoError(t, sentinelMonitor(context.Background(), newTestSentinelClient(t, srv.addr, 3), master, "mymaster", "2"))
			assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
		})
	}
}
