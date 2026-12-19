//go:build !demo

// paths.go: path constants for prod builds (default, no build tag).
// All paths are baked to the in-image installation locations at compile time;
// demo builds (-tags demo) let paths_demo.go take over the same variables and
// resolve paths from the local dev config.
package main

// denoBinary is the fixed in-image path of the Deno runtime (installed by 65-ai-safety.sh).
var denoBinary = "/usr/local/bin/deno"

// devPrefix is the dev root prefix in demo mode; in prod it is always empty (no path rewriting).
var devPrefix = ""

// devMode is a compile-time constant: always false in prod, so the rewrite branch
// in buildStartTokens is constant-folded away and prod behavior is identical to
// historical releases.
const devMode = false
