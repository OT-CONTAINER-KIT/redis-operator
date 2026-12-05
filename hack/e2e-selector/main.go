package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("e2e-selector", flag.ContinueOnError)
	root := flags.String("test-root", defaultTestRoot, "Chainsaw suite directory")
	base := flags.String("base-ref", "", "Git revision to compare with HEAD")
	var files *string
	flags.Func("files", "Comma-separated changed paths, or - for one path per stdin line (overrides --base-ref)", func(value string) error {
		files = &value
		return nil
	})
	force := flags.Bool("force-full", false, "Run the full suite regardless of changed paths")
	format := flags.String("format", "human", "Output format: human or json")
	output := flags.String("github-output", "", "Append step outputs to this file")
	summary := flags.String("github-step-summary", "", "Append a Markdown summary to this file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %q", flags.Args())
	}
	result := selectChanges(ctx, path.Clean(*root), *base, files, *force, stdin)
	var err error
	switch *format {
	case "human":
		_, err = fmt.Fprintf(stdout, "Mode: %s\nReason: %s\nTest directories: %s\n", result.Mode, result.Reason, strings.Join(result.TestDirs, "\n  "))
	case "json":
		err = json.NewEncoder(stdout).Encode(result)
	default:
		return fmt.Errorf("unknown format %q (expected human or json)", *format)
	}
	if err != nil {
		return err
	}
	if *output != "" {
		if err := appendFile(*output, result.githubOutput()); err != nil {
			return err
		}
	}
	if *summary != "" {
		return appendFile(*summary, result.stepSummary())
	}
	return nil
}

func selectChanges(ctx context.Context, root, base string, files *string, force bool, stdin io.Reader) selection {
	switch {
	case force:
		return fullSuite(root, "Full suite requested by --force-full")
	case files != nil && *files == "-":
		data, err := io.ReadAll(stdin)
		if err != nil {
			return fullSuite(root, "Could not read changed paths from stdin")
		}
		return selectFiles(root, strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"))
	case files != nil:
		return selectFiles(root, strings.Split(*files, ","))
	case base == "":
		return fullSuite(root, "No changed paths or base ref supplied")
	default:
		// #nosec G204 -- base ref is isolated after --end-of-options and --
		data, err := exec.CommandContext(ctx, "git", "diff", "--name-only", "--no-renames", "-z", "--end-of-options", base+"...HEAD", "--").Output()
		if err != nil {
			return fullSuite(root, fmt.Sprintf("git diff failed for base ref %q", base))
		}
		return selectFiles(root, strings.Split(string(data), "\x00"))
	}
}

func (s selection) githubOutput() string {
	delimiter := "E2E_" + rand.Text()
	lines := []string{"mode=" + s.Mode, "reason=" + s.Reason, "test_dirs<<" + delimiter}
	lines = append(lines, s.TestDirs...)
	lines = append(lines, delimiter)
	return strings.Join(lines, "\n") + "\n"
}

func (s selection) stepSummary() string {
	cell := func(value string) string {
		return strings.ReplaceAll(html.EscapeString(value), "|", "&#124;")
	}
	dirs := make([]string, 0, len(s.TestDirs))
	for _, dir := range s.TestDirs {
		dirs = append(dirs, "<code>"+cell(dir)+"</code>")
	}
	if len(dirs) == 0 {
		dirs = append(dirs, "None")
	}
	return fmt.Sprintf("### E2E test selection\n\n| Mode | Reason | Test directories |\n| --- | --- | --- |\n| %s | %s | %s |\n",
		s.Mode, cell(s.Reason), strings.Join(dirs, "<br>"))
}

func appendFile(name, content string) error {
	// #nosec G304 -- path is explicitly supplied via CLI flags ($GITHUB_OUTPUT / $GITHUB_STEP_SUMMARY)
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}
