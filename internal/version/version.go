// Package version declares core's own module identity.
//
// ModulePath describes the core repo only: the SDK and plugins each define their
// module path in their own go.mod and no longer borrow this constant. See
// daedalus-sdk#43 for the earlier mismatch.
package version

// ModulePath is core's module import path and the fixed prefix of all core
// internal package import paths.
const ModulePath = "github.com/Daedalusys/daedalus-core"
