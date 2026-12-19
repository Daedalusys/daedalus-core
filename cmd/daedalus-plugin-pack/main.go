// Command daedalus-plugin-pack is the pack/verify CLI for daedalus-plugin bundles.
//
// Usage:
//
//	daedalus-plugin-pack -in <plugin dir> -out <out.zip>           # pack
//	daedalus-plugin-pack -verify <plugin.zip> [--keep <dir>]       # verify
//
// Pack: read daedalus.plugin.json from the directory, validate it, write all
// files into a zip, and inject per-entry sha256 checksums automatically (the
// manifest itself is hashed as canonical JSON).
// Verify: extract to a temp dir (or the --keep dir) with zip-slip protection,
// check manifest fields, checksums against actual bytes, and the executable bit
// entry by entry, then print the manifest summary. Exit codes: 0 success,
// 1 runtime failure, 2 usage error.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/Daedalusys/daedalus-sdk/plugin"
	"github.com/Daedalusys/daedalus-sdk/version"
)

const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

// run parses flags, dispatches to the pack/verify path, and returns the process exit code.
func run(argv []string, stdout *os.File) int {
	fs := flag.NewFlagSet("daedalus-plugin-pack", flag.ContinueOnError)
	fs.SetOutput(stdout) // Usage/error output goes to stdout so callers can observe it, matching flag's default.
	fs.Usage = func() {
		fmt.Fprintf(stdout, "usage: daedalus-plugin-pack -in <dir> -out <zip>\n"+
			"       daedalus-plugin-pack -verify <zip> [--keep <dir>]\n\n"+
			"Daedalus plugin packer/verifier (core %s)\n\nFlags:\n", version.Version)
		fs.PrintDefaults()
	}
	inDir := fs.String("in", "", "插件源目录(含 daedalus.plugin.json),打包模式")
	outZip := fs.String("out", "", "输出 zip 路径,须与 -in 同时给出")
	verifyZip := fs.String("verify", "", "待校验的插件包路径(校验模式)")
	keepDir := fs.String("keep", "", "校验模式:解压到指定空目录而非临时目录(调试用)")

	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}

	packMode := *inDir != "" || *outZip != ""
	if packMode && *verifyZip != "" {
		fmt.Fprintln(stdout, "daedalus-plugin-pack: error: -in/-out 与 -verify 互斥,只能选一种模式")
		return exitUsage
	}
	switch {
	case packMode:
		if *inDir == "" || *outZip == "" {
			fmt.Fprintln(stdout, "daedalus-plugin-pack: error: 打包模式必须同时给出 -in 与 -out")
			return exitUsage
		}
		return doPack(stdout, *inDir, *outZip)
	case *verifyZip != "":
		return doVerify(stdout, *verifyZip, *keepDir)
	default:
		fs.Usage()
		return exitUsage
	}
}

// doPack packs the plugin and prints the result summary.
func doPack(stdout *os.File, inDir, outZip string) int {
	m, err := plugin.Pack(inDir, outZip)
	if err != nil {
		fmt.Fprintf(stdout, "打包失败: %v\n", err)
		return exitRuntime
	}
	fmt.Fprintf(stdout, "已打包 %d 个 checksum 条目 → %s\n", len(m.Checksums), outZip)
	printSummary(stdout, m)
	return exitOK
}

// doVerify verifies the bundle: without --keep it extracts to a temp dir and cleans up afterwards.
func doVerify(stdout *os.File, zipPath, keepDir string) int {
	dest := keepDir
	cleanup := false
	if dest == "" {
		tmp, err := os.MkdirTemp("", "daedalus-plugin-verify-")
		if err != nil {
			fmt.Fprintf(stdout, "校验失败:无法创建临时解压目录: %v\n", err)
			return exitRuntime
		}
		dest = tmp
		cleanup = true
	} else if err := os.MkdirAll(dest, 0o755); err != nil {
		fmt.Fprintf(stdout, "校验失败:无法创建 --keep 目录 %s: %v\n", dest, err)
		return exitRuntime
	}
	if cleanup {
		defer os.RemoveAll(dest)
	}

	m, err := plugin.Verify(zipPath, dest)
	if err != nil {
		fmt.Fprintf(stdout, "校验失败: %v\n", err)
		return exitRuntime
	}
	fmt.Fprintf(stdout, "校验通过: %s (%d 字节)\n", zipPath, fileSize(zipPath))
	if cleanup {
		fmt.Fprintf(stdout, "  临时解压目录已清理: %s\n", dest)
	} else {
		fmt.Fprintf(stdout, "  解压目录保留: %s\n", dest)
	}
	printSummary(stdout, m)
	return exitOK
}

// fileSize returns the file size (summary display only; 0 on failure).
func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

// printSummary prints a human-readable manifest summary.
func printSummary(stdout *os.File, m *plugin.Manifest) {
	fmt.Fprintf(stdout, "  id:         %s\n", m.ID)
	fmt.Fprintf(stdout, "  name:       %s\n", m.Name)
	fmt.Fprintf(stdout, "  version:    %s\n", m.Version)
	fmt.Fprintf(stdout, "  type:       %s\n", m.Type)
	fmt.Fprintf(stdout, "  runtime:    %s\n", m.Runtime)
	fmt.Fprintf(stdout, "  executable: %s\n", m.Executable)
	if len(m.Entrypoint) > 0 {
		fmt.Fprintf(stdout, "  entrypoint: %v\n", m.Entrypoint)
	}
	if len(m.Tools) > 0 {
		fmt.Fprintf(stdout, "  tools:      %v\n", m.Tools)
	}
	if m.Permissions != nil {
		fmt.Fprintf(stdout, "  perms:      read=%v write=%v run=%v\n",
			m.Permissions.Read, m.Permissions.Write, m.Permissions.Run)
	}
	fmt.Fprintf(stdout, "  checksums:  %d 个条目\n", len(m.Checksums))
}
