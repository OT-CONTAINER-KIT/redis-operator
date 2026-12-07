package manager

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
)

type goRedisLogger struct {
	base logr.Logger
}

func newGoRedisLogger(base logr.Logger) *goRedisLogger {
	return &goRedisLogger{base: base}
}

func (l *goRedisLogger) Printf(ctx context.Context, format string, v ...interface{}) {
	logger := l.base
	if ctx != nil {
		if ctxLogger, err := logr.FromContext(ctx); err == nil {
			logger = ctxLogger.WithName("go-redis")
		}
	}
	if !logger.Enabled() {
		return
	}
	msg := strings.TrimRight(fmt.Sprintf(format, v...), "\r\n")
	logger.WithCallDepth(1).Info(msg)
}
