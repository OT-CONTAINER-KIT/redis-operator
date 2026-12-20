package redis

import (
	"context"
	"fmt"
)

// SentinelSetChanged sends SENTINEL SET only for the values that differ from
// what the Sentinel reports for the group. Each SENTINEL SET makes Sentinel
// rewrite and fsync sentinel.conf, and a slow save puts it in TILT mode, where
// it does not fail over for 30 s. Empty values are skipped. When the current
// values cannot be read, every value is sent.
func SentinelSetChanged(ctx context.Context, sentinel Service, group string, values map[string]string) error {
	current, err := sentinel.SentinelMaster(ctx, group)
	if err != nil {
		current = nil
	}
	for key, value := range values {
		if value == "" || current[key] == value {
			continue
		}
		if err := sentinel.SentinelSet(ctx, group, key, value); err != nil {
			return fmt.Errorf("sentinel set %s: %w", key, err)
		}
	}
	return nil
}
