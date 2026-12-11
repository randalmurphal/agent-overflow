package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// Retired pre-0.1.0 compatibility imports, identifiers, and wire capability
// flags must not return to Go code after the v0.1.0 clean reset
// (docs/specs/remote-access.md §9).

var retiredGoCompatImports = map[string]bool{
	"agent-overflow/internal/olderrelease": true,
}

var retiredGoCompatIdents = map[string]bool{
	"AO_HARNESS_OLDER_COMPUTER":        true,
	"AO_HARNESS_PAGE_PROTOCOL_VERSION": true,
	"OlderComputer":                    true,
	"OlderComputerTarget":              true,
	"ReleasedMethods":                  true,
	"ReconcileBySendID":                true,
	"settingsAfterV0019":               true,
	"SettingsOlderComputer":            true,
}

var retiredGoCompatStrings = map[string]bool{
	"AO_HARNESS_OLDER_COMPUTER":        true,
	"AO_HARNESS_PAGE_PROTOCOL_VERSION": true,
	"settingsAfterV0019":               true,
}

// liveDeploymentCapabilities is the complete set of transport hello capability
// constants allowed in internal/transport. Version-skew negotiation belongs to
// ProtocolVersion and the inert protocol gate, never new capability flags
// (docs/specs/remote-access.md §9).
var liveDeploymentCapabilities = map[string]string{
	"CapabilityBrowser":                "browser",
	"CapabilityConversationTransfer":   "conversation.transfer.v1",
	"CapabilityDraftProjectTransferV2": "draft.project-transfer.v2",
	"CapabilityFilePreview":            "preview.files.v1",
}

// frozenPre010ServerCapabilities is the exact 18-flag literal retained in
// internal/transport/frame.go for stale v0.0.19..v0.0.22 browser tabs until
// its //ao:compat-expire deadline removes it. No new flags may be added to it,
// and no other Go file may reference these strings.
var frozenPre010ServerCapabilities = map[string]bool{
	"commands.remote.v1":                true,
	"pairing.networks.v1":               true,
	"pairing.nearby.v1":                 true,
	"own-devices.v1":                    true,
	"device-name.v1":                    true,
	"computer-routes.v1":                true,
	"transport.heartbeat.v1":            true,
	"timeline.scopes.v1":                true,
	"timeline.digests.v1":               true,
	"sends-pending.v1":                  true,
	"flush-settlement.v1":               true,
	"thread-find.v1":                    true,
	"pr-review-drafts.v1":               true,
	"pr-comment-actions.v1":             true,
	"pr-suggestions-reactions.v1":       true,
	"git-tags.v1":                       true,
	"activity-runs.members-on-sight.v1": true,
	"gap-omits-data.v1":                 true,
}

func retiredCompatCheck() goFileCheck {
	var findings []string
	return goFileCheck{
		name: "NoRetiredPre010CompatInGo",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if path == "internal/treecheck/compat_guardrails_test.go" {
				return
			}
			for _, imp := range file.Imports {
				unquoted, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if retiredGoCompatImports[unquoted] {
					findings = append(findings, fmt.Sprintf("%s:%d imports retired pre-0.1.0 package %q", path, fset.Position(imp.Pos()).Line, unquoted))
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.Ident:
					if retiredGoCompatIdents[node.Name] {
						findings = append(findings, fmt.Sprintf("%s:%d references retired pre-0.1.0 identifier %q", path, fset.Position(node.Pos()).Line, node.Name))
					}
				case *ast.BasicLit:
					if node.Kind != token.STRING {
						return true
					}
					val, err := strconv.Unquote(node.Value)
					if err != nil {
						return true
					}
					if retiredGoCompatStrings[val] {
						findings = append(findings, fmt.Sprintf("%s:%d contains retired pre-0.1.0 literal %q", path, fset.Position(node.Pos()).Line, val))
					}
					if frozenPre010ServerCapabilities[val] &&
						path != "internal/transport/frame.go" &&
						path != "internal/transport/hello_test.go" {
						findings = append(findings, fmt.Sprintf("%s:%d references retired pre-0.1.0 capability %q (only internal/transport/frame.go's expiring literal may hold it)", path, fset.Position(node.Pos()).Line, val))
					}
				}
				return true
			})
		},
		report: func(t *testing.T) {
			for _, f := range findings {
				t.Error(f)
			}
		},
	}
}

func wireCapabilityFlagsCheck() goFileCheck {
	var findings []string
	return goFileCheck{
		name: "OnlyDeploymentCapabilitiesInTransport",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			if !strings.HasPrefix(path, "internal/transport/") || strings.HasSuffix(path, "_test.go") {
				return
			}
			for _, decl := range file.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if strings.HasPrefix(name.Name, "Capability") {
							wantVal, allowed := liveDeploymentCapabilities[name.Name]
							if !allowed {
								findings = append(findings, fmt.Sprintf(
									"%s:%d declares transport capability %s; do not add version-skew capability flags (use ProtocolVersion per docs/specs/remote-access.md §9)",
									path, fset.Position(name.Pos()).Line, name.Name,
								))
								continue
							}
							if i < len(vs.Values) {
								if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
									if got, err := strconv.Unquote(lit.Value); err == nil && got != wantVal {
										findings = append(findings, fmt.Sprintf(
											"%s:%d: %s = %q, want %q",
											path, fset.Position(name.Pos()).Line, name.Name, got, wantVal,
										))
									}
								}
							}
						}
						if path == "internal/transport/frame.go" && name.Name == "serverCapabilities" && i < len(vs.Values) {
							findings = append(findings, checkFrozenServerCapabilities(fset, path, gd, vs.Values[i])...)
						}
					}
				}
			}
		},
		report: func(t *testing.T) {
			for _, f := range findings {
				t.Error(f)
			}
		},
	}
}

func checkFrozenServerCapabilities(fset *token.FileSet, path string, gd *ast.GenDecl, expr ast.Expr) []string {
	var problems []string
	hasExpire := false
	if gd.Doc != nil {
		for _, c := range gd.Doc.List {
			if len(compatExpireArgs(c.Text)) > 0 {
				hasExpire = true
				break
			}
		}
	}
	if !hasExpire {
		problems = append(problems, fmt.Sprintf("%s:%d: serverCapabilities must carry an //ao:compat-expire directive until deleted", path, fset.Position(gd.Pos()).Line))
	}
	cl, ok := expr.(*ast.CompositeLit)
	if !ok {
		problems = append(problems, fmt.Sprintf("%s:%d: serverCapabilities must be initialized as a frozen string-slice literal", path, fset.Position(expr.Pos()).Line))
		return problems
	}
	for _, elt := range cl.Elts {
		lit, ok := elt.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			problems = append(problems, fmt.Sprintf("%s:%d: serverCapabilities must contain only frozen string literals", path, fset.Position(elt.Pos()).Line))
			continue
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			continue
		}
		if !frozenPre010ServerCapabilities[val] {
			problems = append(problems, fmt.Sprintf("%s:%d: unexpected capability %q in frozen serverCapabilities; never add new capability flags here", path, fset.Position(elt.Pos()).Line, val))
		}
	}
	return problems
}
