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
	"fmt"
	"os"
	"strings"
)

// Layout is where a live server keeps its data, read from the server itself,
// plus what the shard held when it was backed up.
type Layout struct {
	Dir            string `json:"dir"`
	DBFilename     string `json:"dbFilename"`
	AppendOnly     bool   `json:"appendOnly"`
	AppendDirname  string `json:"appendDirname,omitempty"`  // Redis 7 multi-part AOF directory
	AppendFilename string `json:"appendFilename,omitempty"` // Redis 6 single AOF file / Redis 7 prefix
	SavePolicy     string `json:"savePolicy,omitempty"`
	ClusterEnabled bool   `json:"clusterEnabled"`
	NodeConfigFile string `json:"nodeConfigFile,omitempty"`

	SourcePod   string `json:"sourcePod,omitempty"`
	DBSize      int64  `json:"dbSize"` // keys across all databases
	DBSizeExact bool   `json:"dbSizeExact,omitempty"`

	// A restore rebuilds slot ownership from these instead of shipping
	// nodes.conf, whose node IDs and peer IPs belong to the old pods.
	NodeID string   `json:"nodeId,omitempty"`
	Slots  []string `json:"slots,omitempty"`
}

// DiscoverLayout asks the running server where it keeps its files.
func (x *Executor) DiscoverLayout(ctx context.Context, t Target) (Layout, error) {
	l := Layout{}
	dir, err := x.ConfigGet(ctx, t, "dir")
	if err != nil {
		return l, fmt.Errorf("failed to read Redis 'dir': %w", err)
	}
	if dir == "" {
		return l, fmt.Errorf("redis reported an empty 'dir'; cannot locate the data directory")
	}
	l.Dir = strings.TrimRight(dir, "/")

	params := []struct {
		name string
		dst  *string
	}{{"dbfilename", &l.DBFilename}, {"save", &l.SavePolicy}}
	for _, p := range params {
		if *p.dst, err = x.ConfigGet(ctx, t, p.name); err != nil {
			return l, err
		}
	}
	if l.DBFilename == "" {
		l.DBFilename = "dump.rdb"
	}
	if err := x.discoverAOF(ctx, t, &l); err != nil {
		return l, err
	}
	if l.ClusterEnabled, err = x.configBool(ctx, t, "cluster-enabled"); err != nil || !l.ClusterEnabled {
		return l, err
	}
	l.NodeConfigFile, err = x.ConfigGet(ctx, t, "cluster-config-file")
	return l, err
}

// discoverAOF tells Redis 7 (multi-part directory) from Redis 6 (single
// file): appenddirname does not exist on 6.
func (x *Executor) discoverAOF(ctx context.Context, t Target, l *Layout) error {
	var err error
	if l.AppendOnly, err = x.configBool(ctx, t, "appendonly"); err != nil || !l.AppendOnly {
		return err
	}
	if l.AppendDirname, err = x.ConfigGet(ctx, t, "appenddirname"); err != nil {
		return err
	}
	if l.AppendFilename, err = x.ConfigGet(ctx, t, "appendfilename"); err != nil {
		return err
	}
	if l.AppendDirname == "" && l.AppendFilename == "" {
		l.AppendFilename = "appendonly.aof"
	}
	return nil
}

func (x *Executor) configBool(ctx context.Context, t Target, param string) (bool, error) {
	v, err := x.ConfigGet(ctx, t, param)
	return strings.EqualFold(v, "yes"), err
}

// AOFEntry names whatever holds the append-only log: the Redis 7 directory,
// the Redis 6 file, or "" when AOF is off.
func (l Layout) AOFEntry() string {
	if !l.AppendOnly {
		return ""
	}
	if l.AppendDirname != "" {
		return l.AppendDirname
	}
	return l.AppendFilename
}

// DataEntries lists the names in the data directory that make up the dataset.
func (l Layout) DataEntries() []string {
	entries := []string{l.DBFilename}
	if name := l.AOFEntry(); name != "" {
		entries = append(entries, name)
	}
	return entries
}

// DataPaths is DataEntries resolved against the data directory.
func (l Layout) DataPaths() []string {
	entries := l.DataEntries()
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, l.Dir+"/"+e)
	}
	return paths
}

// AlignNames renames restored files from the source server's names to the
// ones the target is configured to load; a file under the wrong name is never
// read and the server starts empty. A Redis 6 AOF file placed in a Redis 7
// data directory is converted by Redis on load.
func (x *Executor) AlignNames(ctx context.Context, t Target, src, dst Layout) error {
	if err := x.rename(ctx, t, dst.Dir, src.DBFilename, dst.DBFilename); err != nil {
		return err
	}
	if !dst.AppendOnly || src.AOFEntry() == "" {
		return nil
	}
	switch {
	case src.AppendDirname == "":
		return x.rename(ctx, t, dst.Dir, src.AppendFilename, dst.AppendFilename)
	case dst.AppendDirname == "":
		return fmt.Errorf("cannot place a multi-part AOF (%s) into a server that only reads a single %s",
			src.AppendDirname, dst.AppendFilename)
	}
	if err := x.rename(ctx, t, dst.Dir, src.AppendDirname, dst.AppendDirname); err != nil {
		return err
	}
	// Files in a Redis 7 AOF directory carry the appendfilename prefix, and
	// its manifest lists them by name.
	return x.alignAOFPrefix(ctx, t, dst.Dir+"/"+dst.AppendDirname, src.AppendFilename, dst.AppendFilename)
}

func (x *Executor) rename(ctx context.Context, t Target, dir, from, to string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	if _, err := x.Exec(ctx, t, "mv", "-f", dir+"/"+from, dir+"/"+to); err != nil {
		return fmt.Errorf("failed to rename %s to %s in %s: %w", from, to, dir, err)
	}
	return nil
}

// alignAOFPrefix renames the multi-part AOF files in dir from one
// appendfilename prefix to another and rewrites the AOF manifest to match.
func (x *Executor) alignAOFPrefix(ctx context.Context, t Target, dir, from, to string) error {
	if to == "" {
		return nil
	}
	listing, err := x.Exec(ctx, t, "ls", "-1", dir)
	if err != nil {
		return fmt.Errorf("failed to list %s: %w", dir, err)
	}
	names := strings.Fields(listing)
	if from == "" {
		from = detectAOFPrefix(names, to)
	}
	if from == "" || from == to {
		return nil
	}
	renamed := 0
	for _, name := range names {
		if rest, ok := strings.CutPrefix(name, from+"."); ok {
			if err := x.rename(ctx, t, dir, name, to+"."+rest); err != nil {
				return err
			}
			renamed++
		}
	}
	if renamed == 0 {
		return nil
	}
	return x.rewriteAOFManifest(ctx, t, dir, from, to)
}

// detectAOFPrefix recovers the source prefix from the archive's own
// <prefix>.manifest, for archives that did not record appendfilename.
func detectAOFPrefix(names []string, to string) string {
	for _, name := range names {
		if strings.HasSuffix(name, ".manifest") && name != to+".manifest" {
			return strings.TrimSuffix(name, ".manifest")
		}
	}
	return ""
}

// rewriteAOFManifest edits the manifest in Go and streams it back, so the
// prefixes are never spliced into a shell string.
func (x *Executor) rewriteAOFManifest(ctx context.Context, t Target, dir, from, to string) error {
	path := dir + "/" + to + ".manifest"
	content, err := x.Exec(ctx, t, "cat", path)
	if err != nil {
		return fmt.Errorf("failed to read AOF manifest %s: %w", path, err)
	}
	tmp, err := os.MkdirTemp("", "aof-manifest-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(tmp+"/"+to+".manifest", []byte(renameAOFManifest(content, from, to)), 0o600); err != nil {
		return err
	}
	if err := x.CopyTo(ctx, t, tmp, dir); err != nil {
		return fmt.Errorf("failed to write AOF manifest %s: %w", path, err)
	}
	return nil
}

// renameAOFManifest rewrites "file <from>.N.base.rdb seq 1 type b" lines.
func renameAOFManifest(content, from, to string) string {
	var out []string
	for line := range strings.SplitSeq(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "file" {
			if rest, ok := strings.CutPrefix(fields[1], from+"."); ok {
				fields[1] = to + "." + rest
				line = strings.Join(fields, " ")
			}
		}
		out = append(out, line)
	}
	s := strings.Join(out, "\n")
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s
}
