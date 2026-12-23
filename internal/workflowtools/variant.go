package workflowtools

import (
	"strconv"
	"strings"
)

// A variant names the subset of the tools a caller has: "" for every tool,
// else variantPrefix and the subset's positions in toolTable as a base-36
// number. Callers with one subset share a variant whatever grants gave it to
// them, and different subsets never do.

const variantPrefix = "t"

func fullToolSet() uint64 { return 1<<len(toolTable) - 1 }

// Variant names the tools the caller has.
func (c Caller) Variant() string {
	var set uint64
	for i, spec := range toolTable {
		if c.refusal(spec) == nil {
			set |= 1 << i
		}
	}
	return variantName(set)
}

func variantName(set uint64) string {
	if set == fullToolSet() {
		return ""
	}
	return variantPrefix + strconv.FormatUint(set, 36)
}

// parseVariant reads a name variantName wrote for a set with a tool in it.
func parseVariant(variant string) (uint64, bool) {
	if variant == "" {
		return fullToolSet(), true
	}
	digits, ok := strings.CutPrefix(variant, variantPrefix)
	if !ok {
		return 0, false
	}
	set, err := strconv.ParseUint(digits, 36, 64)
	if err != nil || set == 0 || set > fullToolSet() || variantName(set) != variant {
		return 0, false
	}
	return set, true
}

// IsVariant reports whether variant names a set with a tool in it.
func IsVariant(variant string) bool {
	_, ok := parseVariant(variant)
	return ok
}

// VariantHasTool reports whether the set variant names has tool.
func VariantHasTool(variant, tool string) bool {
	set, ok := parseVariant(variant)
	if !ok {
		return false
	}
	for i, spec := range toolTable {
		if spec.name == tool {
			return set&(1<<i) != 0
		}
	}
	return false
}

// VariantTools returns the schemas of the set variant names, in table
// order; maxWait is Caller.MaxWaitSeconds. It is nil for a name that is not
// a variant.
func (s *Server) VariantTools(variant string, maxWait int) []map[string]any {
	set, ok := parseVariant(variant)
	if !ok {
		return nil
	}
	maxWait = Caller{MaxWaitSeconds: maxWait}.maxWaitSeconds()
	var tools []map[string]any
	for i, spec := range toolTable {
		if set&(1<<i) != 0 {
			tools = append(tools, spec.schema(maxWait))
		}
	}
	return tools
}
