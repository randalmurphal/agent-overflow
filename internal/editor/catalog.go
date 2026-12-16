package editor

import "context"

// Info is the public catalog entry. Resolved executable paths stay local.
type Info struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Available   bool   `json:"available"`
	EnvFallback bool   `json:"envFallback,omitempty"`
}

func List(ctx context.Context) []Info {
	detected := DetectEditors(ctx)
	out := make([]Info, 0, len(detected))
	for _, e := range detected {
		out = append(out, Info{
			ID:          e.ID,
			Name:        e.Name,
			Available:   e.Available,
			EnvFallback: e.EnvFallback,
		})
	}
	return out
}

func Choose(ctx context.Context, id, preference string) (*Editor, error) {
	detected := DetectEditors(ctx)
	if id != "" {
		return ResolveExact(detected, id)
	}
	return Resolve(detected, preference)
}
