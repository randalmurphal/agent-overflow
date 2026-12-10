package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestListChatBarFavoritesReadsTheLegacyStarsNewestFirst(t *testing.T) {
	s := newTestStore(t)
	for _, fav := range []ChatBarFavorite{
		{Kind: "model", Provider: "claude", Value: "claude-opus-4-7", Label: "Opus", CreatedAt: 100},
		{Kind: "model", Provider: "codex", Value: "gpt-5.4", Label: "GPT-5.4", CreatedAt: 200},
	} {
		if _, err := s.db.Exec(
			`INSERT INTO chat_bar_favorites (kind, provider, value, label, created_at) VALUES (?, ?, ?, ?, ?)`,
			fav.Kind, fav.Provider, fav.Value, fav.Label, fav.CreatedAt,
		); err != nil {
			t.Fatalf("seed %s: %v", fav.Value, err)
		}
	}

	favorites, err := s.ListChatBarFavorites()
	if err != nil {
		t.Fatalf("ListChatBarFavorites: %v", err)
	}
	if len(favorites) != 2 || favorites[0].Value != "gpt-5.4" || favorites[1].Label != "Opus" || favorites[1].CreatedAt != 100 {
		t.Fatalf("favorites = %#v, want the codex star first, then Opus", favorites)
	}
}

func TestChatModelProfileLatestAndProviderLookup(t *testing.T) {
	s := newTestStore(t)

	profiles := []ChatModelProfile{
		{
			Provider:        "claude",
			Model:           "claude-sonnet-4-6",
			ReasoningEffort: "medium",
			FastMode:        true,
			ContextWindow:   200000,
			RuntimeMode:     "approval-required",
			UpdatedAt:       100,
		},
		{
			Provider:        "codex",
			Model:           "gpt-5.5",
			ReasoningEffort: "xhigh",
			FastMode:        false,
			ContextWindow:   1000000,
			RuntimeMode:     "full-access",
			UpdatedAt:       200,
		},
	}
	for _, profile := range profiles {
		if err := s.UpsertChatModelProfile(profile); err != nil {
			t.Fatalf("UpsertChatModelProfile(%s/%s): %v", profile.Provider, profile.Model, err)
		}
	}

	latest, err := s.LatestChatModelProfile()
	if err != nil {
		t.Fatalf("LatestChatModelProfile: %v", err)
	}
	if latest.Provider != "codex" || latest.Model != "gpt-5.5" {
		t.Fatalf("latest = %#v, want codex/gpt-5.5", latest)
	}

	claude, err := s.LatestChatModelProfileForProviderContext(context.Background(), "claude")
	if err != nil {
		t.Fatalf("LatestChatModelProfileForProviderContext: %v", err)
	}
	if claude.Model != "claude-sonnet-4-6" || !claude.FastMode || claude.RuntimeMode != "approval-required" {
		t.Fatalf("claude profile = %#v", claude)
	}

	loaded, err := s.GetChatModelProfile("claude", "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("GetChatModelProfile: %v", err)
	}
	if loaded.ContextWindow != 200000 || loaded.ReasoningEffort != "medium" {
		t.Fatalf("loaded profile = %#v", loaded)
	}
}

func TestClearChatModelProfiles(t *testing.T) {
	s := newTestStore(t)

	for _, profile := range []ChatModelProfile{
		{Provider: "claude", Model: "claude-sonnet-4-6", ReasoningEffort: "medium", ContextWindow: 200000, RuntimeMode: "approval-required", UpdatedAt: 100},
		{Provider: "codex", Model: "gpt-5.5", ReasoningEffort: "xhigh", ContextWindow: 1000000, RuntimeMode: "full-access", UpdatedAt: 200},
	} {
		if err := s.UpsertChatModelProfile(profile); err != nil {
			t.Fatalf("UpsertChatModelProfile(%s/%s): %v", profile.Provider, profile.Model, err)
		}
	}

	if err := s.ClearChatModelProfiles(); err != nil {
		t.Fatalf("ClearChatModelProfiles: %v", err)
	}

	// With every row gone, the app-wide seed lookup reports no rows — which is
	// what sends a fresh "+ New" draft to the registry fallback default instead
	// of a previous session's remembered provider.
	if _, err := s.LatestChatModelProfile(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("LatestChatModelProfile after clear: err = %v, want sql.ErrNoRows", err)
	}

	// Idempotent: clearing an already-empty table is not an error.
	if err := s.ClearChatModelProfiles(); err != nil {
		t.Fatalf("ClearChatModelProfiles (empty): %v", err)
	}
}

func TestChatModelProfileValidation(t *testing.T) {
	s := newTestStore(t)

	err := s.UpsertChatModelProfile(ChatModelProfile{
		Provider:      "claude",
		Model:         "opus",
		ContextWindow: -1,
	})
	if !errors.Is(err, ErrInvalidContextWindow) {
		t.Fatalf("invalid context error = %v, want ErrInvalidContextWindow", err)
	}

	err = s.UpsertChatModelProfile(ChatModelProfile{
		Provider:                   "claude",
		Model:                      "opus",
		ContextWindow:              1000000,
		AutoCompactExtendedPercent: 91,
	})
	if !errors.Is(err, ErrInvalidAutoCompactPercent) {
		t.Fatalf("invalid auto-compact error = %v, want ErrInvalidAutoCompactPercent", err)
	}

	_, err = s.LatestChatModelProfile()
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("LatestChatModelProfile empty error = %v, want sql.ErrNoRows", err)
	}
}
