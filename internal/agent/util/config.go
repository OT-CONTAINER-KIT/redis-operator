package util

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util"
)

type Config struct {
	content string
	path    string
}

func NewConfig(path string, defaultConfig ...string) *Config {
	return &Config{
		path:    path,
		content: strings.Join(defaultConfig, "\n"),
	}
}

// configValueSanitizer strips the line-breaking characters (CR/LF) that would
// let a value escape its directive line. Redis only splits config into
// directives on '\n' and only treats '#' as a comment at the start of a line,
// and these values are always written after a fixed directive token, so
// stripping CR/LF is sufficient to prevent directive injection.
var configValueSanitizer = strings.NewReplacer(
	"\r", "",
	"\n", "",
)

// SanitizeConfigValue removes characters that would let a value escape its
// directive line. Cleaning rather than erroring keeps the bootstrap path
// resilient when upstream CRD validation is bypassed (e.g. existing objects,
// partial RBAC).
func SanitizeConfigValue(s string) string {
	return configValueSanitizer.Replace(s)
}

func (c *Config) Append(config ...string) *Config {
	if len(config) == 0 {
		return c
	}
	directive := SanitizeConfigValue(config[0])
	args := make([]string, 0, len(config)-1)
	for _, a := range config[1:] {
		args = append(args, SanitizeConfigValue(a))
	}
	c.content = fmt.Sprintf("%s\n%s %s", c.content, directive, strings.Join(args, " "))
	return c
}

func (c *Config) Commit() error {
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory %s: %v", dir, err)
	}
	return os.WriteFile(c.path, []byte(c.content), 0o644)
}

// CommitRewritable writes the config like Commit, but as a new file that
// replaces the one at the path and that every user may write to.
//
// Sentinel exits at startup unless it can write to its config file, and the
// init container that renders the file does not have to run as the Sentinel
// user: without a runAsUser each image runs as its own default user. Once
// Sentinel has rewritten the file it belongs to the Sentinel user, so an init
// container that runs again in the same pod, after a node restart for
// example, could not write into it either. Replacing the file only needs
// write access to the directory.
//
// The file can hold passwords (requirepass, masterauth). The mode gives no
// user access that was not there: the directory is the pod's config emptyDir,
// which only the containers of that pod mount and which every user in them
// can already write to. The mode also does not last. Sentinel saves its
// generated ID as soon as it starts, and it does that by replacing the file
// with one of its own: mode 0644, owned by the Sentinel user.
func (c *Config) CommitRewritable() error {
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(c.path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(c.content)
	if err == nil {
		err = tmp.Chmod(0o666)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func (c *Config) AppendExternalConfig(externalConfigFile string, expand bool) *Config {
	if _, err := os.Stat(externalConfigFile); err != nil {
		return c
	}
	includeFile := externalConfigFile
	if expand {
		expandedFile, err := ExpandExternalConfig(externalConfigFile, c.path)
		if err != nil {
			log.Printf("Warning: Failed to expand external config %s, including verbatim: %v", externalConfigFile, err)
		} else {
			includeFile = expandedFile
		}
	}
	return c.Append("include", includeFile)
}

func ExpandExternalConfig(externalConfigFile, confPath string) (string, error) {
	raw, err := os.ReadFile(externalConfigFile)
	if err != nil {
		return "", err
	}
	expanded := os.Expand(string(raw), func(key string) string {
		return util.CoalesceEnv1(key, "")
	})

	base := strings.TrimSuffix(filepath.Base(externalConfigFile), ".conf")
	expandedFile := filepath.Join(filepath.Dir(confPath), base+".expanded.conf")
	if err := os.WriteFile(expandedFile, []byte(expanded), 0o644); err != nil {
		return "", fmt.Errorf("write expanded config to %s: %v", expandedFile, err)
	}
	return expandedFile, nil
}
