// Command daedalus-audit is the Go CLI for the hash-chained audit log. It
// preserves the command-line contract of audit-log.py (flag names, defaults,
// stdout shape, exit-code semantics) and adds `verify` for full-chain
// recomputation plus `rotate` for archive rotation and retention cleanup.
//
// Usage:
//
//	daedalus-audit --tool <name> [--identity cli] [--args JSON or raw text]
//	               [--outcome success|denied|error] [--policy-version 1.0]
//	               [--log-path path]
//	daedalus-audit verify [--log-path path] [--archive-dir path]
//	daedalus-audit rotate [--log-path path] [--archive-dir path] [--force]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/policy"
	"github.com/Daedalusys/daedalus-sdk/version"
)

// Exit codes match the Python side: argparse usage error = 2, runtime failure = 1, success = 0.
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

// outcomeChoices mirrors argparse's choices=["success", "denied", "error"].
var outcomeChoices = []string{"success", "denied", "error"}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the test-drivable dispatch: recognize `verify` / `rotate` first and fall back to logging.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "verify":
			return runVerify(args[1:], stdout, stderr)
		case "rotate":
			return runRotate(args[1:], stdout, stderr)
		}
	}
	return runLog(args, stdout, stderr)
}

// runLog reproduces the write path of audit-log.py main().
func runLog(argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daedalus-audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: daedalus-audit [--identity ID] --tool TOOL [--args JSON]\n"+
			"                    [--outcome {success,denied|error}] [--policy-version VER]\n"+
			"                    [--log-path PATH]\n\n"+
			"Daedalus OS Audit Logging CLI (core %s)\n\nFlags:\n", version.Version)
		fs.PrintDefaults()
	}
	identity := fs.String("identity", "cli", "Caller identity (default: cli)")
	tool := fs.String("tool", "", "Tool name called (required)")
	argsRaw := fs.String("args", "{}", "Arguments as JSON string or raw text")
	outcome := fs.String("outcome", "success", "Call outcome (default: success)")
	policyVersion := fs.String("policy-version", audit.DefaultPolicyVersion, "Policy version")
	logPath := fs.String("log-path", audit.DefaultLogPath(), "Path to audit log file")

	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	seenTool := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tool" {
			seenTool = true
		}
	})
	if !seenTool {
		fmt.Fprintln(stderr, "usage: daedalus-audit ... (见 --help)")
		fmt.Fprintln(stderr, "daedalus-audit: error: the following arguments are required: --tool")
		return exitUsage
	}
	if !containsChoice(outcomeChoices, *outcome) {
		fmt.Fprintln(stderr, "daedalus-audit: error: argument --outcome: invalid choice: '"+*outcome+
			"' (choose from "+quoteChoices(outcomeChoices)+")")
		return exitUsage
	}
	var argsVal *audit.Value
	if v, err := audit.ParseValue(*argsRaw); err == nil {
		argsVal = v
	} else {
		argsVal = audit.NewString(*argsRaw)
	}
	record, err := audit.LogAudit(audit.Entry{
		Identity:      *identity,
		Tool:          *tool,
		Args:          argsVal,
		Outcome:       *outcome,
		PolicyVersion: *policyVersion,
		LogPath:       *logPath,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitRuntime
	}
	fmt.Fprintln(stdout, record.IndentJSON())
	return exitOK
}

// runVerify verifies the whole chain across the active log, archive dir and
// prune ledger. The archive dir defaults to <dir(log_path)>/archive; if it is
// absent or empty, fall back to single-file Verify for legacy logs.
func runVerify(argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daedalus-audit verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logPath := fs.String("log-path", audit.DefaultLogPath(), "Path to audit log file")
	archiveDir := fs.String("archive-dir", "", "Archive directory (default: <logPath dir>/archive)")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	ad := *archiveDir
	if ad == "" {
		ad = filepath.Join(filepath.Dir(*logPath), "archive")
	}
	// Use VerifyChain only when the archive dir exists and holds at least a prune ledger or one segment.
	useChain := false
	if fi, err := os.Stat(ad); err == nil && fi.IsDir() {
		entries, _ := os.ReadDir(ad)
		for _, e := range entries {
			name := e.Name()
			if name == "pruned.jsonl" || strings.Contains(name, ".jsonl.") {
				useChain = true
				break
			}
		}
	}
	var (
		n   int
		err error
	)
	if useChain {
		n, err = audit.VerifyChain(*logPath, ad)
	} else {
		n, err = audit.Verify(*logPath)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitRuntime
	}
	fmt.Fprintf(stdout, "verified %d entries; hash chain intact\n", n)
	return exitOK
}

// runRotate reads thresholds from policy and runs Rotate (archive) plus Prune (retention cleanup).
func runRotate(argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daedalus-audit rotate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	logPath := fs.String("log-path", audit.DefaultLogPath(), "Path to active audit log file")
	archiveDir := fs.String("archive-dir", "", "Archive directory (default: <logPath dir>/archive)")
	force := fs.Bool("force", false, "Rotate even if size below threshold")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	// Thresholds must come from policy (fail-closed): a missing policy refuses to start.
	pol, err := policy.Load("")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitRuntime
	}
	ad := *archiveDir
	if ad == "" {
		ad = filepath.Join(filepath.Dir(*logPath), "archive")
	}
	rotated, err := audit.Rotate(audit.RotateOptions{
		LogPath:    *logPath,
		ArchiveDir: ad,
		MaxSizeMB:  pol.Audit.MaxSizeMB,
		Force:      *force,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitRuntime
	}
	if _, err := audit.Prune(audit.PruneOptions{
		ArchiveDir: ad,
		RetainDays: pol.Audit.RetainDays,
	}); err != nil {
		fmt.Fprintln(stderr, err)
		return exitRuntime
	}
	fmt.Fprintf(stdout, "rotated=%v\n", rotated)
	return exitOK
}

func containsChoice(choices []string, v string) bool {
	for _, c := range choices {
		if c == v {
			return true
		}
	}
	return false
}

// quoteChoices formats argparse-style "'success', 'denied', 'error'".
func quoteChoices(choices []string) string {
	out := ""
	for i, c := range choices {
		if i > 0 {
			out += ", "
		}
		out += "'" + c + "'"
	}
	return out
}
