package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// claudeConfigDirFiles are the production files that may name
// provider.ClaudeConfigDirEnv: its declaration, the clear every Claude launch
// applies, and the command line that sets it for a launch in a home that
// names its configuration directory (claude.HomeRetention). A launch sets
// the variable only through that command line, so whether a launch names a
// configuration directory is decided by its provider.Home alone.
var claudeConfigDirFiles = map[string]bool{
	"internal/provider/envtable.go":           true,
	"internal/provider/claude/retention.go":   true,
	"internal/provider/claude/commandline.go": true,
}

// claudeConfigDirNameFiles are the production files that may spell the
// variable's name as a string literal: the table's declaration, the test
// isolation that scrubs it from the test process, and the fake CLI, which
// reads it as the real one does. None of them sets it on a launch.
var claudeConfigDirNameFiles = map[string]bool{
	"internal/provider/envtable.go":  true,
	"internal/kerneltest/isolate.go": true,
	"cmd/ao-mockprovider/login.go":   true,
	"cmd/ao-mockprovider/claude.go":  true,
}

const claudeConfigDirName = "CLAUDE_CONFIG_DIR"

// claudeConfigDirCheck fails on a reference to ClaudeConfigDirEnv in a
// production Go file outside claudeConfigDirFiles, and on a string literal
// that is the variable's name or starts an environment entry for it
// ("CLAUDE_CONFIG_DIR=") outside claudeConfigDirNameFiles. A name built at
// run time is not seen.
func claudeConfigDirCheck() goFileCheck {
	var offenders []string
	return goFileCheck{
		name: "ClaudeConfigDirIsSetOnlyByTheCommandLine",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") {
				return
			}
			ast.Inspect(file, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.Ident:
					if n.Name == "ClaudeConfigDirEnv" && !claudeConfigDirFiles[path] {
						offenders = append(offenders, fmt.Sprintf(
							"%s: names ClaudeConfigDirEnv; launch in a provider.Home through claude.HomeRetention instead",
							fset.Position(n.Pos())))
					}
				case *ast.BasicLit:
					if n.Kind != token.STRING || claudeConfigDirNameFiles[path] {
						return true
					}
					value, err := strconv.Unquote(n.Value)
					if err == nil && (value == claudeConfigDirName || strings.HasPrefix(value, claudeConfigDirName+"=")) {
						offenders = append(offenders, fmt.Sprintf(
							"%s: spells %s; launch in a provider.Home through claude.HomeRetention instead",
							fset.Position(n.Pos()), claudeConfigDirName))
					}
				}
				return true
			})
		},
		report: func(t *testing.T) {
			for _, offender := range offenders {
				t.Error(offender)
			}
		},
	}
}
