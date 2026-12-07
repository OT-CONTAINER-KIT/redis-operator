package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"testing"

	"github.com/go-logr/logr"
	rediscli "github.com/redis/go-redis/v9"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func decodeJSONLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("failed to decode log output %q: %v", buf.String(), err)
	}
	return entry
}

func TestGoRedisLoggerPreservesContextLogger(t *testing.T) {
	var buf bytes.Buffer
	rootLogger := zap.New(zap.UseDevMode(false), zap.WriteTo(&buf))
	adapter := newGoRedisLogger(rootLogger.WithName("go-redis"))

	ctxLogger := rootLogger.WithName("controller.redisreplication").WithValues("namespace", "prod", "name", "redis")
	ctx := logr.NewContext(context.Background(), ctxLogger)

	adapter.Printf(ctx, "Conn has unread data: %d\n", 3)

	entry := decodeJSONLogLine(t, &buf)
	if entry["level"] != "info" {
		t.Fatalf("expected level info, got %v", entry["level"])
	}
	if entry["logger"] != "controller.redisreplication.go-redis" {
		t.Fatalf("expected logger controller.redisreplication.go-redis, got %v", entry["logger"])
	}
	if entry["msg"] != "Conn has unread data: 3" {
		t.Fatalf("expected formatted trimmed message, got %v", entry["msg"])
	}
	if entry["namespace"] != "prod" {
		t.Fatalf("expected namespace prod, got %v", entry["namespace"])
	}
	if entry["name"] != "redis" {
		t.Fatalf("expected name redis, got %v", entry["name"])
	}
}

func TestGoRedisLoggerFallsBackToBaseLogger(t *testing.T) {
	assertFallback := func(t *testing.T, ctx context.Context) {
		t.Helper()

		var buf bytes.Buffer
		rootLogger := zap.New(zap.UseDevMode(false), zap.WriteTo(&buf))
		adapter := newGoRedisLogger(rootLogger.WithName("go-redis"))

		adapter.Printf(ctx, "redis: failed to close connection: %s\r\n", "eof")

		entry := decodeJSONLogLine(t, &buf)
		if entry["level"] != "info" {
			t.Fatalf("expected level info, got %v", entry["level"])
		}
		if entry["logger"] != "go-redis" {
			t.Fatalf("expected logger go-redis, got %v", entry["logger"])
		}
		if entry["msg"] != "redis: failed to close connection: eof" {
			t.Fatalf("expected formatted trimmed message, got %v", entry["msg"])
		}
	}

	t.Run("background context", func(t *testing.T) {
		assertFallback(t, context.Background())
	})

	t.Run("nil context", func(t *testing.T) {
		var nilCtx context.Context
		assertFallback(t, nilCtx)
	})
}

func TestGoRedisLoggerRespectsZapLogLevel(t *testing.T) {
	var buf bytes.Buffer
	opts := zap.Options{Development: false}
	fs := flag.NewFlagSet("zap", flag.ContinueOnError)
	opts.BindFlags(fs)
	if err := fs.Parse([]string{"--zap-log-level=error"}); err != nil {
		t.Fatalf("failed to parse zap flags: %v", err)
	}

	rootLogger := zap.New(zap.UseFlagOptions(&opts), zap.WriteTo(&buf))
	adapter := newGoRedisLogger(rootLogger.WithName("go-redis"))

	adapter.Printf(context.Background(), "Conn has unread data")

	if buf.Len() != 0 {
		t.Fatalf("expected no output at error log level, got %q", buf.String())
	}
}

func TestGoRedisLoggerSetLoggerCompatibility(t *testing.T) {
	var buf bytes.Buffer
	baseLogger := zap.New(zap.UseDevMode(false), zap.WriteTo(&buf)).WithName("go-redis")
	rediscli.SetLogger(newGoRedisLogger(baseLogger))
}
