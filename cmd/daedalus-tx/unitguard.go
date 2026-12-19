package main

// unitguard.go -- user-scope path guard and unit name/directory resolution for service.set.
//
// The guard is UNCONDITIONAL (v1 has no tx systemd unit; user-scope limits rely
// only on this): Propose and Apply/Rollback each call guardUnitPath
// **independently**, since the log can be hand-edited to feed args/before_state
// -- defense in depth, re-resolving and re-guarding every time.
//
// Permitted roots (the resolved target must lie under one, compared at segment
// boundaries so /home does not match /home2):
//   - $HOME/.config/systemd/user (v1 default resolution dir)
//   - /etc/systemd/user (read-only system-side user unit location)
//   - the literal root of the --unit-dir flag (integration-test escape hatch)
//
// Absolute forbidden zone (checked before permitted roots, verbatim error):
// anything under /etc/systemd/system/ or /usr/lib/systemd/system/ ->
// "v1 supports user-scope units only: <path>". Traversal/glob/injection
// characters are already rejected whole-word by the unit name regex before path
// assembly.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// unitNamePattern matches the whole unit name charset: alphanumerics, underscore, dot, @, hyphen.
// The class naturally excludes `/` `\` space ; | $ ( ) quotes NUL etc., so path
// separation and shell injection surfaces do not exist at the source.
// The first-character class deliberately excludes `-`: unit names have no
// leading hyphen syntactically, and a leading `-` would be parsed as an option
// flag by `systemctl --user show <unit> ...` (argv injection), rejected at source.
var unitNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.@][A-Za-z0-9_.@-]*$`)

// systemScopeRejectDirs is the v1 absolute forbidden zone: system-scope unit directories (system scope belongs to a future privileged helper design).
var systemScopeRejectDirs = []string{"/etc/systemd/system", "/usr/lib/systemd/system"}

// unitDirCtxKey is the context carrier key for --unit-dir (written by commands.go,
// read by adapters; leaves the Adapter interface unchanged, the flag only affects
// the resolution directory).
type unitDirCtxKey struct{}

// withUnitDir attaches a non-empty override directory to ctx; empty (flag absent) returns ctx unchanged.
func withUnitDir(ctx context.Context, dir string) context.Context {
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, unitDirCtxKey{}, dir)
}

// unitDirFrom reads the --unit-dir override from ctx; unset -> "".
func unitDirFrom(ctx context.Context) string {
	s, _ := ctx.Value(unitDirCtxKey{}).(string)
	return s
}

// defaultUserUnitDir is the v1 default resolution directory $HOME/.config/systemd/user.
func defaultUserUnitDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法解析 $HOME 以确定用户单元目录: %w", err)
	}
	return filepath.Join(home, ".config", "systemd", "user"), nil
}

// normalizeUnitName is the name gate (whole-word regex) plus the implicit .service suffix (not doubled when present).
func normalizeUnitName(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid unit name: %q (仅允许单元名字符集)", name)
	}
	if strings.HasSuffix(name, ".service") {
		return name, nil
	}
	return name + ".service", nil
}

// resolveUnitFile resolves the directory: --unit-dir override (made absolute and
// cleaned) or the $HOME default; returns the cleaned absolute path
// `<dir>/<unit>` (symlink resolution is the guard's job).
func resolveUnitFile(ctx context.Context, unit string) (string, error) {
	dir := unitDirFrom(ctx)
	if dir == "" {
		var err error
		if dir, err = defaultUserUnitDir(); err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return "", fmt.Errorf("解析单元目录失败: %w", err)
	}
	return filepath.Join(abs, unit), nil
}

// guardUnitPath is the UNCONDITIONAL guard:
//  1. resolve symlinks on the target (when missing, resolve to the nearest
//     existing ancestor and reattach the rest -- covers new units and directory-
//     level symlink relocation alike);
//  2. reject if the resolved result lies in a system-scope forbidden directory;
//  3. require the resolved result to lie within a permitted root (also resolved
//     first), else reject.
//
// All rejections share the verbatim message "v1 supports user-scope units only:
// <path>": escaping user scope is the same semantic, and <path> is the unresolved
// target path for human diagnosis.
func guardUnitPath(ctx context.Context, path string) error {
	resolved := resolveSymlinks(path)
	if isSystemScopePath(resolved) {
		return fmt.Errorf("v1 supports user-scope units only: %s", path)
	}
	for _, root := range permittedRoots(ctx) {
		if pathWithin(resolved, resolveSymlinks(root)) {
			return nil
		}
	}
	return fmt.Errorf("v1 supports user-scope units only: %s", path)
}

// isSystemScopePath reports whether a cleaned absolute path lies under a system-scope unit directory (including the directory itself).
func isSystemScopePath(p string) bool {
	for _, d := range systemScopeRejectDirs {
		if pathWithin(p, d) {
			return true
		}
	}
	return false
}

// permittedRoots is the full permitted-root set: the HOME user root (skipped if
// unresolvable, which only makes the guard stricter), /etc/systemd/user, and the
// explicit --unit-dir literal root.
func permittedRoots(ctx context.Context) []string {
	roots := make([]string, 0, 3)
	if def, err := defaultUserUnitDir(); err == nil {
		roots = append(roots, def)
	}
	roots = append(roots, "/etc/systemd/user")
	if ov := unitDirFrom(ctx); ov != "" {
		if abs, err := filepath.Abs(filepath.Clean(ov)); err == nil && abs != "/" && abs != "" {
			roots = append(roots, abs)
		}
	}
	return roots
}

// pathWithin compares at segment boundaries: p equals root or lies under root/ (prevents /home matching /home2).
func pathWithin(p, root string) bool {
	if root == "" || root == "/" {
		return false
	}
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// resolveSymlinks resolves symlinks best-effort: if the target exists, full
// EvalSymlinks; otherwise walk up to the nearest existing ancestor, resolve it,
// and reattach the remainder (catching directory-level relocation even for new
// unit files). If even "/" fails to resolve (theoretically impossible), fall
// back to the cleaned original -- conservative rejection lives in the guard, not here.
func resolveSymlinks(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	parent := filepath.Dir(p)
	if parent == p {
		return filepath.Clean(p)
	}
	return filepath.Join(resolveSymlinks(parent), filepath.Base(p))
}
