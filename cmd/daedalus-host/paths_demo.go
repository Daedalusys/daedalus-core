//go:build demo

// paths_demo.go: compiled only with `-tags demo`, taking over the same path
// variables as paths.go. It reads dev path config from the absolute-path file
// pointed to by $DAEDALUS_DEV_PATHS, or from daedalus-dev.toml found by walking up
// from the current working directory (Prefix required, Deno optional and falling
// back to deno on PATH). If init() fails to read it, exit 2 refuses to start:
// a demo build never silently degrades to prod behavior (refuse-or-die).
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
)

// devPathsConfig matches the daedalus-dev.toml schema:
// Prefix is the dev install root (e.g. /home/user/.local); Deno is optional and defaults to deno on PATH.
type devPathsConfig struct {
	Prefix string
	Deno   string `toml:"deno,omitempty"`
}

// devPathsFileName is the dev config file name searched upwards.
const devPathsFileName = "daedalus-dev.toml"

// devPathsEnv is the environment variable pointing at an explicit absolute dev config file (highest priority).
const devPathsEnv = "DAEDALUS_DEV_PATHS"

// denoBinary/devPrefix default to prod image paths (main_test.go's prod
// assertions compile and run under -tags demo too); init() then overrides them
// from the dev config. devMode is always true, so the image-path rewrite branch
// in buildStartTokens is not folded away.
var (
	denoBinary = "/usr/local/bin/deno"
	devPrefix  = ""
)

const devMode = true

// loadDevPaths resolves dev path config: prefer $DAEDALUS_DEV_PATHS (must be
// absolute); otherwise search upwards from cwd for daedalus-dev.toml to the root;
// error if neither exists.
func loadDevPaths() (devPathsConfig, error) {
	if env := os.Getenv(devPathsEnv); env != "" {
		if !filepath.IsAbs(env) {
			return devPathsConfig{}, fmt.Errorf("%s 必须是绝对路径,得到 %q", devPathsEnv, env)
		}
		return readDevPathsConfig(env)
	}
	dir, err := os.Getwd()
	if err != nil {
		return devPathsConfig{}, fmt.Errorf("无法获取工作目录: %w", err)
	}
	for {
		candidate := filepath.Join(dir, devPathsFileName)
		cfg, err := readDevPathsConfig(candidate)
		if err == nil {
			return cfg, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return devPathsConfig{}, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return devPathsConfig{}, fmt.Errorf("未找到 %s(可设 %s 指定绝对路径)", devPathsFileName, devPathsEnv)
		}
		dir = parent
	}
}

// readDevPathsConfig decodes dev config at path with BurntSushi/toml;
// missing file, corrupt TOML, or empty Prefix all return an error (fail-closed).
func readDevPathsConfig(path string) (devPathsConfig, error) {
	var cfg devPathsConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return devPathsConfig{}, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	if cfg.Prefix == "" {
		return devPathsConfig{}, fmt.Errorf("%s 缺少必填字段 Prefix", path)
	}
	return cfg, nil
}

// init forces loading dev path config at startup of a demo build; failure exits 2
// (same value as exitUsage in main.go), and the error message includes "demo build"
// for diagnosis. Under go test it skips hard validation so tests can inject path variables.
func init() {
	if testing.Testing() {
		return
	}
	cfg, err := loadDevPaths()
	if err != nil {
		fmt.Fprintf(os.Stderr, "daedalus-host: demo build requires dev paths config: %v\n", err)
		os.Exit(2)
	}
	devPrefix = cfg.Prefix
	denoBinary = cfg.Deno
	if denoBinary == "" {
		path, err := exec.LookPath("deno")
		if err != nil {
			fmt.Fprintf(os.Stderr, "daedalus-host: demo build requires deno on PATH (or set [dev_paths] deno in %s): %v\n", devPathsFileName, err)
			os.Exit(2)
		}
		denoBinary = path
	}
}
