package threadtools

import (
	"slices"
	"strings"
)

// ToolList is everything a session's tool list depends on besides the wait
// its provider allows and the server's wake floor. Two shapes with one
// ToolList have the same schemas, whatever computers, providers or profiles
// they name.
type ToolList struct {
	// Leaf is a session at the sub-thread limit, without thread_spawn.
	Leaf bool
	// Paired has the computer parameters.
	Paired bool
	// Assistants has the tools and parameters about assistants.
	Assistants bool
}

// ToolList is the tool list this shape has.
func (s Shape) ToolList() ToolList {
	return ToolList{Leaf: !s.Spawn.CanSpawn(), Paired: s.Paired(), Assistants: !s.AssistantsOff}
}

// toolListVariants names each difference from the standard list (a session
// that can spawn, on an unpaired computer, with assistants off, as a new
// install has them), in the order Variant writes them.
var toolListVariants = []struct {
	letter string
	field  func(*ToolList) *bool
}{
	{"l", func(c *ToolList) *bool { return &c.Leaf }},
	{"p", func(c *ToolList) *bool { return &c.Paired }},
	{"a", func(c *ToolList) *bool { return &c.Assistants }},
}

// Variant is the list's short name, "" for the standard list. Different
// lists have different names.
func (c ToolList) Variant() string {
	var name strings.Builder
	for _, v := range toolListVariants {
		if *v.field(&c) {
			name.WriteString(v.letter)
		}
	}
	return name.String()
}

// ParseVariant reads a name Variant wrote.
func ParseVariant(variant string) (ToolList, bool) {
	var c ToolList
	for _, v := range toolListVariants {
		*v.field(&c) = strings.Contains(variant, v.letter)
	}
	return c, c.Variant() == variant
}

// ListTools returns the schemas of one list. maxWait is
// Shape.MaxWaitSeconds.
func (s *Server) ListTools(c ToolList, maxWait int) []map[string]any {
	shape := Shape{AssistantsOff: !c.Assistants, MaxWaitSeconds: maxWait}
	if c.Paired {
		shape.Computers = []Computer{{}}
	}
	if c.Leaf {
		shape.Spawn = SpawnShape{Level: 1, Limit: 1}
	}
	return s.Tools(shape)
}

// VariantHasTool reports whether the list named variant lists tool; it
// is false for a name Variant does not write.
func VariantHasTool(variant, tool string) bool {
	c, ok := ParseVariant(variant)
	return ok && slices.ContainsFunc((&Server{}).ListTools(c, 0), func(schema map[string]any) bool { return schema["name"] == tool })
}
